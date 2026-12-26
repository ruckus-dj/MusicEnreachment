//go:build integration

package persistence

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

// PostgreSQL owns the link/evidence join, atomic River admission and the
// conditional write that fences a late traversal of the same group.
func TestMusicBrainzGroupAdmissionPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	cache, source := seedMusicBrainzMergeSource(t, ctx, db)
	exec := musicBrainzMergeTestExec(t, ctx, db)
	const group = "90000000-0000-4000-8000-000000000001"
	const bound = "10000000-0000-4000-8000-000000000001"
	const artist = "20000000-0000-4000-8000-000000000001"
	const cached = "30000000-0000-4000-8000-000000000001"
	const shared = "40000000-0000-4000-8000-000000000001"
	const missing = "50000000-0000-4000-8000-000000000001"
	pending := []string{cached, shared, missing}
	release := uuid.New()
	exec(`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'Compilation')`, release, source.ProviderID, bound)
	exec(`INSERT INTO provider_source_entity
		(provider_source_id,provider_id,entity_kind,provider_key,authority,fetch_order,content_revision,last_successful_check_at,fields,field_evidence)
		VALUES (?,?,'release',?,1,1,1,now(),?::jsonb,'{"release-group":{}}')`,
		source.ID, source.ProviderID, bound, `{"release-group":{"id":"`+group+`","secondary-types":["Compilation"]}}`)
	client := new(libraryProviderRefreshInserter)
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	cutoff := now.Add(-24 * time.Hour)
	enqueue := func() error {
		return cache.EnqueueDueGroups(ctx, client, source.ID, source.ConfigurationIdentity, now, cutoff)
	}
	if err := enqueue(); err != nil || client.jobID != 0 {
		t.Fatalf("unbound group admitted: %d, %v", client.jobID, err)
	}
	exec(testpostgres.ManualBindingSQL("release", 1), source.ProviderID, release, seedReleaseCoverRelease(t, db, ctx))
	client.failAfterInsert = true
	if err := enqueue(); err == nil {
		t.Fatal("expected admission failure")
	}
	var clean bool
	if err := db.NewRaw(`SELECT NOT EXISTS (SELECT FROM provider_release_group_list)
		AND NOT EXISTS (SELECT FROM river_job WHERE id=?)`, client.jobID).Scan(ctx, &clean); err != nil || !clean {
		t.Fatalf("admission rollback: %v, %v", clean, err)
	}
	client.failAfterInsert = false
	client.jobID = 0
	if err := enqueue(); err != nil || client.jobID == 0 {
		t.Fatalf("admission retry: %d, %v", client.jobID, err)
	}
	// A terminal failure must not cause another full walk every minute.
	failed := client.jobID
	exec(`UPDATE river_job SET state='discarded',finalized_at=? WHERE id=?`, now, failed)
	now = now.Add(musicBrainzTTLFailurePause - time.Microsecond)
	if err := enqueue(); err != nil || client.jobID != failed {
		t.Fatalf("admitted during cooldown: %d, %v", client.jobID, err)
	}
	now = now.Add(time.Microsecond)
	if err := enqueue(); err != nil || client.jobID == failed {
		t.Fatalf("retry after cooldown: %d, %v", client.jobID, err)
	}
	args := MusicBrainzGroupArgs{SourceID: source.ID, ConfigurationIdentity: source.ConfigurationIdentity, GroupMBID: group}
	previous, due, err := cache.GroupDue(ctx, args, cutoff)
	if err != nil || !due || !previous.IsZero() {
		t.Fatalf("initial list: %v, %v, %v", previous, due, err)
	}
	keys := append([]string{bound}, pending...)
	if err := cache.SaveGroupList(ctx, args, previous, now, keys); err != nil {
		t.Fatal(err)
	}
	var revision int64
	if err := db.NewRaw(`SELECT content_revision FROM provider_musicbrainz_enrichment
		WHERE provider_source_id=? AND configuration_identity=? AND predecessor_kind='release_group' AND predecessor_mbid=?`,
		source.ID, source.ConfigurationIdentity, group).Scan(ctx, &revision); err != nil || revision != 1 {
		t.Fatalf("group intent revision=%d: %v", revision, err)
	}
	if err := cache.SaveGroupList(ctx, args, previous, now.Add(time.Hour), []string{}); err != nil {
		t.Fatal(err)
	}
	verified := now.Add(24 * time.Hour)
	if err := cache.SaveGroupList(ctx, args, now, verified, keys); err != nil {
		t.Fatal(err)
	}
	assertList := func() {
		t.Helper()
		var intact bool
		if err := db.NewRaw(`SELECT last_verified_at=? AND content_revision=1 AND jsonb_array_length(release_mbids)=4
			AND pending_release_mbids=jsonb_build_array(?::text,?::text,?::text) FROM provider_release_group_list WHERE group_mbid=?`,
			verified, cached, shared, missing, group).Scan(ctx, &intact); err != nil || !intact {
			t.Fatalf("unexpected membership or pending candidates: %v, %v", intact, err)
		}
	}
	assertList()
	// A newer intent rejects the upsert without a SQL error. The list,
	// pending candidates and verification time must roll back together.
	const setRevision = `UPDATE provider_musicbrainz_enrichment SET content_revision=?
		WHERE predecessor_kind='release_group' AND predecessor_mbid=?`
	exec(setRevision, 3, group)
	if err := cache.SaveGroupList(ctx, args, verified, verified.Add(time.Hour), append(keys, "70000000-0000-4000-8000-000000000001")); err == nil {
		t.Fatal("expected newer group intent to reject revision 2")
	}
	exec(setRevision, 1, group)
	assertList()

	// Use the one-track canonical snapshot fixture without registering recording work.
	card := func(key string) {
		t.Helper()
		r, recording, track, recordingKey := uuid.New(), uuid.New(), uuid.New(), uuid.NewString()
		exec(`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'Album')`, r, source.ProviderID, key)
		exec(`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'Song')`, recording, source.ProviderID, recordingKey)
		exec(`INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,medium,position,displayed_number)
			VALUES (?,?,?,?,0,0,'1')`, track, source.ProviderID, r, recording)
		exec(`INSERT INTO provider_source_release_track(provider_source_id,provider_id,track_id,release_id,recording_id,medium,position,displayed_number,authority,fetch_order)
			VALUES (?,?,?,?,?,0,0,'1',3,1)`, source.ID, source.ProviderID, track, r, recording)
		fields := `{"title":"Album","artist-credit":[],"normalized_artist_credits":[],"media":[{}],
			"normalized_tracks":[{"medium":0,"position":0,"recording_provider_key":"` + recordingKey + `","recording":{"title":"Song"}}]}`
		exec(`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,fields,field_evidence,authority,fetch_order,complete,content_revision,last_successful_check_at)
			VALUES (?,?,'release',?,'Album',?::jsonb,'{"__tracks":{"authority":3,"fetch_order":1},
			"media":{"authority":3,"fetch_order":1},"normalized_tracks":{"authority":3,"fetch_order":1}}',3,1,true,1,?)`,
			source.ID, source.ProviderID, key, fields, verified)
	}
	card(cached)
	// The artist sorts first and consumes the only Release slot.
	exec(`INSERT INTO provider_artist_discography
		(provider_source_id,provider_id,configuration_identity,artist_mbid,release_count,completed_at,release_mbids,release_hints,content_revision,last_verified_at)
		VALUES (?,?,?,?,1,?,jsonb_build_array(?::text),'[{}]',1,?)`, source.ID, source.ProviderID, source.ConfigurationIdentity, artist, verified, shared, verified)
	exec(`INSERT INTO provider_musicbrainz_enrichment(provider_source_id,configuration_identity,predecessor_kind,predecessor_mbid,content_revision)
		VALUES (?,?,'discography',?,1)`, source.ID, source.ConfigurationIdentity, artist)
	river := openPublicationRiver(t, db)
	dispatch := func(limit, want int) {
		t.Helper()
		if n, err := cache.DispatchMusicBrainzEnrichmentPage(ctx, river, source, limit); err != nil || n != want {
			t.Fatalf("limit %d: inserted %d, want %d: %v", limit, n, want, err)
		}
	}
	dispatch(1, 1)
	dispatch(1, 0)
	dispatch(4, 1)
	var jobs []string
	if err := db.NewRaw(`SELECT args->>'mbid' FROM river_job WHERE kind=? AND queue=? AND priority=4
		AND args->>'entity_kind'='release' ORDER BY id`, (MusicBrainzCatalogEntityArgs{}).Kind(), MusicBrainzFetchQueue).
		Scan(ctx, &jobs); err != nil || !slices.Equal(jobs, []string{shared, missing}) {
		t.Fatalf("priority 4 Release jobs: %v, %v", jobs, err)
	}
	var owners int
	if err := db.NewRaw(`SELECT count(*) FROM provider_musicbrainz_enrichment e JOIN river_job j
		ON e.outstanding_deliveries->>?=j.id::text WHERE j.args->>'mbid'=?`, shared, shared).Scan(ctx, &owners); err != nil || owners != 2 {
		t.Fatalf("shared Release job has %d owners: %v", owners, err)
	}

	current := AutomaticFallbackProviderSource{ID: source.ID, ProviderID: source.ProviderID, Endpoint: source.Endpoint, ConfigurationIdentity: source.ConfigurationIdentity}
	assertWaiting := func() {
		t.Helper()
		if delta, err := cache.ReadyEditionDelta(ctx, current, verified); err != nil || delta != nil {
			t.Fatalf("unexpected delta: %+v, %v", delta, err)
		}
	}
	card(shared)
	assertWaiting()
	card(missing)
	exec(`UPDATE river_job SET state='completed',finalized_at=? WHERE kind=?`, verified, (MusicBrainzCatalogEntityArgs{}).Kind())
	dispatch(4, 0) // Settle the two owners of the shared delivery.
	dispatch(4, 0)
	assertList()
	// A new verification reopens the intent, but all cards are now cached.
	if err := cache.SaveGroupList(ctx, args, verified, verified.Add(time.Hour), keys); err != nil {
		t.Fatal(err)
	}
	verified = verified.Add(time.Hour)
	dispatch(4, 0)
	assertList()
	// Complete markers alone cannot prove that the accepted positions match.
	exec(`UPDATE provider_source_release_track SET present=false WHERE provider_source_id=?`, source.ID)
	assertWaiting()
	exec(`UPDATE provider_source_release_track SET present=true WHERE provider_source_id=?`, source.ID)
	ready := func(revision int64) MusicBrainzEditionDelta {
		t.Helper()
		delta, err := cache.ReadyEditionDelta(ctx, current, verified)
		if err != nil || delta == nil || delta.Kind != "release_group" || delta.ListMBID != group || delta.Revision != revision || !slices.Equal(delta.Keys, pending) {
			t.Fatalf("expected complete revision %d: %+v, %v", revision, delta, err)
		}
		return *delta
	}
	ack := func(delta MusicBrainzEditionDelta) {
		t.Helper()
		if err := cache.AcknowledgeEditionDelta(ctx, current, delta); err != nil {
			t.Fatal(err)
		}
	}
	old := ready(1)
	// A new edition arrives while the earlier snapshot is being evaluated.
	const later = "60000000-0000-4000-8000-000000000001"
	pending = append(pending, later)
	if err := cache.SaveGroupList(ctx, args, verified, verified.Add(time.Hour), append(keys, later)); err != nil {
		t.Fatal(err)
	}
	ack(old)
	assertWaiting()
	card(later)
	delta := ready(2)
	// A disabled catalog must not masquerade as an empty successful scan.
	discover := func() error {
		return NewSetupManagerRepository(db).ApplyPublishedEditions(ctx, source.ID, source.ConfigurationIdentity, delta.Kind, delta.ListMBID, delta.Revision, delta.Keys,
			func(context.Context, PublishedAlbum) (uuid.UUID, []MatchingLayoutDecisionAssignment, error) {
				return uuid.Nil, nil, errors.New("unexpected published album")
			})
	}
	if err := discover(); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO catalog_policy(code,priority,enabled) VALUES ('musicbrainz',10,false)`)
	if err := discover(); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("disabled catalog accepted: %v", err)
	}
	assertWaiting()
	ack(delta)
	exec(`UPDATE catalog_policy SET enabled=true WHERE code='musicbrainz'`)
	ready(2)
	exec(`UPDATE app_setting SET setting_value='changed' WHERE setting_name='musicbrainz_config_identity'`)
	assertWaiting()
	ack(delta)
	exec(`UPDATE app_setting SET setting_value=? WHERE setting_name='musicbrainz_config_identity'`, source.ConfigurationIdentity)
	ready(2)

	// Restore the original IDs at a later revision. Neither an old ACK nor
	// an ACK for a subset of this revision may erase current progress.
	if err := cache.SaveGroupList(ctx, args, verified.Add(time.Hour), verified.Add(2*time.Hour), keys); err != nil {
		t.Fatal(err)
	}
	pending = pending[:len(pending)-1]
	currentDelta := ready(3)
	ack(old)
	subset := currentDelta
	subset.Keys = subset.Keys[:1]
	ack(subset)
	ready(3)
	// A cached release without a Recording intent must wake the ordinary
	// dispatcher. A second sweep must not reset its cursor or retry pause.
	recordings := func(want error) {
		t.Helper()
		err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if err := currentDelta.lockPending(ctx, tx, source.ID, source.ConfigurationIdentity); err != nil {
				return err
			}
			err := ensurePublishedRecordings(ctx, tx, source.ID, source.ConfigurationIdentity, []string{cached})
			if !errors.Is(err, want) {
				t.Fatalf("recording readiness: got %v want %v", err, want)
			}
			if err != nil {
				return nil
			}
			snapshot, err := readCanonicalMatchingProjection(ctx, tx, source.Endpoint, source.ConfigurationIdentity, []string{cached}, nil, true, false)
			if err != nil {
				return err
			}
			if track := snapshot.Releases[0].Tracks[0]; track.RecordingTitle != "Song" || !slices.Equal(track.RecordingArtists, []string{"Singer"}) {
				t.Fatalf("recording projection: %+v", track)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	ageIntent := func() {
		exec(`UPDATE provider_musicbrainz_enrichment SET settled_at=now()-interval '2 hours' WHERE predecessor_kind='release' AND predecessor_mbid=?`, cached)
	}
	recordings(ErrMatchingRecordingCardsUnavailable)
	dispatch(4, 1)
	ageIntent()
	recordings(ErrMatchingRecordingCardsUnavailable)
	dispatch(4, 0)
	exec(`UPDATE river_job SET state='discarded',finalized_at=now() WHERE kind=? AND args->>'entity_kind'='recording'`, (MusicBrainzCatalogEntityArgs{}).Kind())
	dispatch(4, 0)
	recordings(ErrMatchingRecordingCardsUnavailable)
	dispatch(4, 0)
	ageIntent()
	recordings(ErrMatchingRecordingCardsUnavailable)
	dispatch(4, 1)
	ready(3)
	exec(`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,fields,field_evidence,authority,fetch_order,complete,content_revision,last_successful_check_at)
		SELECT provider_source_id,provider_id,'recording',fields#>>'{normalized_tracks,0,recording_provider_key}','Song',
		'{"title":"Song","artist-credit":[{"name":"Singer"}]}','{"__direct_recording_lookup":{"authority":3,"fetch_order":2}}',3,2,true,1,now()
		FROM provider_source_entity WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, source.ID, cached)
	recordings(nil)
	// Replace the direct proof entirely. An incomplete browse must keep
	// the list pending until a valid page proves the same Recording.
	browse := func(count int) {
		exec(`UPDATE provider_source_entity SET field_evidence=jsonb_build_object(?::text,
			jsonb_build_object('authority',3,'fetch_order',2,'browse',
				jsonb_build_object('release_id',?::text,'offset',0,'index',0,'count',?::int)))
			WHERE provider_source_id=? AND entity_kind='recording' AND provider_key=(
				SELECT fields#>>'{normalized_tracks,0,recording_provider_key}' FROM provider_source_entity
				WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?)`,
			RecordingBrowseEvidence, cached, count, source.ID, source.ID, cached)
	}
	browse(0)
	recordings(ErrMatchingRecordingCardsUnavailable)
	ready(3)
	browse(1)
	recordings(nil)
	ack(currentDelta)
	var empty bool
	if err := db.NewRaw(`SELECT pending_release_mbids='[]'::jsonb
		FROM provider_release_group_list WHERE group_mbid=?`, group).Scan(ctx, &empty); err != nil || !empty {
		t.Fatalf("acknowledged delta still pending: %v", err)
	}

	// Exercise the other table and key selected by the same ACK statement.
	exec(`UPDATE provider_artist_discography SET pending_release_mbids=jsonb_build_array(?::text)
		WHERE artist_mbid=?`, shared, artist)
	ack(MusicBrainzEditionDelta{Kind: "artist", ListMBID: artist, Revision: 1, Keys: []string{shared}})
	if err := db.NewRaw(`SELECT pending_release_mbids='[]'::jsonb
		FROM provider_artist_discography WHERE artist_mbid=?`, artist).Scan(ctx, &empty); err != nil || !empty {
		t.Fatalf("artist acknowledgement left pending candidates: %v", err)
	}
}
