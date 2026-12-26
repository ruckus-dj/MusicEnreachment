//go:build integration

package persistence

import (
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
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

	card(shared)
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
}
