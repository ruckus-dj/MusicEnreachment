//go:build integration

package persistence

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestMusicBrainzMergeWitnessReplayAndOwnersPostgreSQL(t *testing.T) {
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	repo := NewProviderCacheRepository(db)
	source := ProviderSource{ID: uuid.New(), ProviderID: uuid.New(), Namespace: "merge", Endpoint: "https://example.test/ws/2", ConfigurationIdentity: "merge"}
	if err := repo.CreateProvider(ctx, &Provider{ID: source.ProviderID, Code: "musicbrainz"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity',?)
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`, source.ConfigurationIdentity)
	old, target := uuid.NewString(), uuid.NewString()
	targetID := uuid.New()
	oldID, movedOwner := uuid.New(), uuid.New()
	hash := bytes.Repeat([]byte{1}, 32)
	exec(`INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'target')`, targetID, source.ProviderID, target)
	exec(`INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'old')`, oldID, source.ProviderID, old)
	exec(`INSERT INTO local_artist(id,name) VALUES (?, 'old')`, movedOwner)
	exec(`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,raw_source,authority,complete,fetch_order,content_revision,last_successful_check_at)
		VALUES (?,?,'artist',?,'target',jsonb_build_object('id',?::text),3,true,1,1,now())`, source.ID, source.ProviderID, target, target)
	exec(`INSERT INTO provider_response_cache(provider_source_id,provider_id,cache_key,payload,fetched_at,generation,fetch_order,accepted_generation,accepted_payload_sha256,accepted_configuration_identity)
		VALUES (?,?,?,jsonb_build_object('id',?::text),now(),1,1,1,?,?)`, source.ID, source.ProviderID, "artist-lookup:"+target, target, hash, source.ConfigurationIdentity)
	pending := func(id string) int64 {
		t.Helper()
		ticket, err := repo.BeginRefresh(ctx, source.ID, "artist-lookup:"+id, source.ConfigurationIdentity)
		if err != nil {
			t.Fatal(err)
		}
		if err := repo.RecordMusicBrainzLookupIssue(ctx, ticket, nil, MusicBrainzLookupIssue{
			Status: MusicBrainzLookupReplacementPending, ReplacementMBID: target, ObservedAt: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
		return ticket.FetchOrder
	}
	input := musicBrainzMerge{Source: source, Kind: "artist", OldMBID: old, TargetMBID: target,
		IssueFetchOrder: pending(old), TargetContentRevision: 1, TargetAcceptedGeneration: 1, TargetPayloadSHA256: hash}
	if _, err := repo.acceptMusicBrainzMerge(ctx, input, moveMusicBrainzArtistBinding); !errors.Is(err, errMusicBrainzMergeStale) {
		t.Fatalf("target witness preceding redirect: %v", err)
	}
	refreshTargetEvidence := func() {
		t.Helper()
		exec(`UPDATE provider_source_entity SET last_successful_check_at=clock_timestamp()
			WHERE provider_source_id=? AND entity_kind='artist' AND provider_key=?`, source.ID, target)
	}
	refreshTargetEvidence()
	stale := input
	stale.TargetContentRevision++
	if _, err := repo.acceptMusicBrainzMerge(ctx, stale, moveMusicBrainzArtistBinding); !errors.Is(err, errMusicBrainzMergeStale) {
		t.Fatalf("stale target: %v", err)
	}
	stale = input
	stale.FreshAfter = time.Now().Add(time.Hour)
	if _, err := repo.acceptMusicBrainzMerge(ctx, stale, moveMusicBrainzArtistBinding); !errors.Is(err, errMusicBrainzMergeStale) {
		t.Fatalf("expired target: %v", err)
	}
	for _, retired := range []uuid.UUID{oldID, targetID} {
		exec(`INSERT INTO musicbrainz_manual_entity_receipt(preview_digest,provider_id,entity_kind,old_provider_entity_id,intent)
			VALUES (repeat('a',64),?,'artist',?,'{}')`, source.ProviderID, retired)
		if _, err := repo.acceptMusicBrainzMerge(ctx, input, moveMusicBrainzArtistBinding); !errors.Is(err, errMusicBrainzMergeStale) {
			t.Fatalf("retired artist %s: %v", retired, err)
		}
		exec(`DELETE FROM musicbrainz_manual_entity_receipt WHERE preview_digest=repeat('a',64)`)
	}
	// Insert on another connection after the merge observed the old binding absent.
	inserted := false
	conflict, err := repo.acceptMusicBrainzMerge(ctx, input, func(ctx context.Context, tx bun.Tx, merge musicBrainzMergeContext) (string, error) {
		if merge.OldOwnerID != uuid.Nil {
			return "", fmt.Errorf("expected absent old owner, got %s", merge.OldOwnerID)
		}
		insertCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if _, err := db.ExecContext(insertCtx, `INSERT INTO provider_local_artist(provider_id,provider_artist_id,local_artist_id,method)
			VALUES (?, ?, ?, 'manual')`, source.ProviderID, oldID, movedOwner); err != nil {
			return "", fmt.Errorf("insert concurrent old binding: %w", err)
		}
		inserted = true
		return moveMusicBrainzArtistBinding(ctx, tx, merge)
	})
	if !inserted || conflict != "" || !errors.Is(err, errMusicBrainzMergeStale) {
		t.Fatalf("late binding: inserted=%v conflict=%q err=%v", inserted, conflict, err)
	}
	var oldOwnerAfter uuid.UUID
	if err := db.NewRaw(`SELECT local_artist_id FROM provider_local_artist WHERE provider_id=? AND provider_artist_id=?`,
		source.ProviderID, oldID).Scan(ctx, &oldOwnerAfter); err != nil || oldOwnerAfter != movedOwner {
		t.Fatalf("late binding did not survive: owner=%v err=%v", oldOwnerAfter, err)
	}
	var aliases, targetBindings, pendingIssues int
	if err := db.NewRaw(`SELECT
		(SELECT count(*) FROM musicbrainz_accepted_alias WHERE provider_id=? AND entity_kind='artist' AND old_mbid=?),
		(SELECT count(*) FROM provider_local_artist WHERE provider_id=? AND provider_artist_id=?),
		(SELECT count(*) FROM musicbrainz_lookup_issue WHERE provider_source_id=? AND configuration_identity=? AND entity_kind='artist'
			AND mbid=? AND status='replacement_pending' AND replacement_mbid=? AND fetch_order=?
			AND merge_conflict_reason IS NULL)`,
		source.ProviderID, old, source.ProviderID, targetID, source.ID, source.ConfigurationIdentity, old, target, input.IssueFetchOrder).
		Scan(ctx, &aliases, &targetBindings, &pendingIssues); err != nil || aliases != 0 || targetBindings != 0 || pendingIssues != 1 {
		t.Fatalf("late binding left partial work: aliases=%d target bindings=%d pending issues=%d err=%v", aliases, targetBindings, pendingIssues, err)
	}
	// The historical provider-wide artist-tag advisory fence is retired. Hold
	// its exact shared resource to prove it can no longer block an artist
	// merge or its replay.
	tagAdmission, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tagAdmission.Rollback() }()
	var held bool
	if err := tagAdmission.NewRaw(`SELECT pg_try_advisory_xact_lock_shared(hashtextextended('musicbrainz-artist-tags-provider:' || ?,0))`,
		source.ProviderID.String()).Scan(ctx, &held); err != nil || !held {
		t.Fatalf("hold historical provider-tag advisory: held=%v err=%v", held, err)
	}
	if conflict, err := repo.acceptMusicBrainzMerge(ctx, input, moveMusicBrainzArtistBinding); err != nil || conflict != "" {
		t.Fatalf("accept while historical provider-tag advisory held: conflict=%q err=%v", conflict, err)
	}
	if conflict, err := repo.acceptMusicBrainzMerge(ctx, input, moveMusicBrainzArtistBinding); err != nil || conflict != "" {
		t.Fatalf("replay: conflict=%q err=%v", conflict, err)
	}
	if err := tagAdmission.Rollback(); err != nil {
		t.Fatal(err)
	}
	var owner uuid.UUID
	if err := db.NewRaw(`SELECT local_artist_id FROM provider_local_artist WHERE provider_id=? AND provider_artist_id=?`,
		source.ProviderID, targetID).Scan(ctx, &owner); err != nil || owner != movedOwner {
		t.Fatalf("artist binding not moved: owner=%v err=%v", owner, err)
	}
	stale = input
	stale.OldMBID = uuid.NewString()
	stale.IssueFetchOrder = pending(stale.OldMBID)
	stale.IssueFetchOrder++
	if _, err := repo.acceptMusicBrainzMerge(ctx, stale, moveMusicBrainzArtistBinding); !errors.Is(err, errMusicBrainzMergeStale) {
		t.Fatalf("stale issue: %v", err)
	}
	other := uuid.NewString()
	otherID, oldOwner := uuid.New(), uuid.New()
	exec(`INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'other')`, otherID, source.ProviderID, other)
	exec(`INSERT INTO local_artist(id,name) VALUES (?, 'other')`, oldOwner)
	exec(`INSERT INTO provider_local_artist(provider_id,provider_artist_id,local_artist_id,method)
		VALUES (?, ?, ?, 'manual')`, source.ProviderID, otherID, oldOwner)
	input.OldMBID, input.IssueFetchOrder = other, pending(other)
	refreshTargetEvidence()
	conflict, err = repo.acceptMusicBrainzMerge(ctx, input, moveMusicBrainzArtistBinding)
	if err != nil || conflict != "distinct_local_artist_owners" {
		t.Fatalf("distinct owners: conflict=%q err=%v", conflict, err)
	}
	var reason string
	var order int64
	if err := db.NewRaw(`SELECT merge_conflict_reason,merge_conflict_fetch_order FROM musicbrainz_lookup_issue
		WHERE provider_source_id=? AND configuration_identity=? AND entity_kind='artist' AND mbid=?`,
		source.ID, source.ConfigurationIdentity, other).Scan(ctx, &reason, &order); err != nil || reason != conflict || order != input.IssueFetchOrder {
		t.Fatalf("conflict evidence: reason=%q order=%d err=%v", reason, order, err)
	}
	source.ConfigurationIdentity = "merge-rotated"
	exec(`UPDATE provider_source SET configuration_identity=? WHERE id=?`, source.ConfigurationIdentity, source.ID)
	exec(`UPDATE app_setting SET setting_value=? WHERE setting_name='musicbrainz_config_identity'`, source.ConfigurationIdentity)
	input.Source = source
	input.OldMBID = uuid.NewString()
	input.IssueFetchOrder = pending(input.OldMBID)
	refreshTargetEvidence()
	if _, err := repo.acceptMusicBrainzMerge(ctx, input, moveMusicBrainzArtistBinding); !errors.Is(err, errMusicBrainzMergeStale) {
		t.Fatalf("previous configuration target witness: %v", err)
	}
	source.ConfigurationIdentity = "merge"
	exec(`UPDATE provider_source SET configuration_identity=? WHERE id=?`, source.ConfigurationIdentity, source.ID)
	exec(`UPDATE app_setting SET setting_value=? WHERE setting_name='musicbrainz_config_identity'`, source.ConfigurationIdentity)
	input.Source = source
	input.OldMBID = uuid.NewString()
	input.IssueFetchOrder = pending(input.OldMBID)
	ticket, err := repo.BeginRefresh(ctx, source.ID, "artist-lookup:"+target, source.ConfigurationIdentity)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.RecordMusicBrainzLookupIssue(ctx, ticket, nil, MusicBrainzLookupIssue{
		Status: MusicBrainzLookupNotFound, ObservedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.acceptMusicBrainzMerge(ctx, input, moveMusicBrainzArtistBinding); err == nil {
		t.Fatal("target with newer issue accepted")
	}
}

func TestMusicBrainzAcceptedConfigurationFollowsCanonicalResponsePostgreSQL(t *testing.T) {
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	repo := NewProviderCacheRepository(db)
	source := ProviderSource{ID: uuid.New(), ProviderID: uuid.New(), Namespace: "config", Endpoint: "https://example.test/ws/2", ConfigurationIdentity: "config-a"}
	if err := repo.CreateProvider(ctx, &Provider{ID: source.ProviderID, Code: "musicbrainz"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity',?)
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`, source.ConfigurationIdentity)
	id := uuid.NewString()
	body := json.RawMessage(fmt.Sprintf(`{"id":%q,"name":"Artist","sort-name":"Artist"}`, id))
	graph := ProviderGraph{
		Entities: []ProviderSourceEntity{{Kind: "artist", ProviderKey: id, Name: "Artist", Fields: body, RawSource: body, Authority: 3, Complete: true}},
		Artists:  []ProviderArtist{{ID: uuid.New(), ProviderKey: id, Name: "Artist", RawSource: body}},
	}
	apply := func(g ProviderGraph, at time.Time) {
		t.Helper()
		ticket, err := repo.BeginRefresh(ctx, source.ID, "artist-lookup:"+id, source.ConfigurationIdentity)
		if err != nil {
			t.Fatal(err)
		}
		if err := repo.ApplySuccessfulResponse(ctx, ProviderSuccessfulResponse{Ticket: ticket, FetchedAt: at, Payload: body, Graph: g}); err != nil {
			t.Fatal(err)
		}
	}
	first := time.Now().UTC().Truncate(time.Microsecond)
	apply(graph, first)
	source.ConfigurationIdentity = "config-b"
	exec(`UPDATE provider_source SET configuration_identity=? WHERE id=?`, source.ConfigurationIdentity, source.ID)
	exec(`UPDATE app_setting SET setting_value=? WHERE setting_name='musicbrainz_config_identity'`, source.ConfigurationIdentity)
	apply(graph, first.Add(time.Hour))
	var identity string
	var fetched time.Time
	if err := db.NewRaw(`SELECT accepted_configuration_identity,fetched_at FROM provider_response_cache WHERE provider_source_id=? AND cache_key=?`,
		source.ID, "artist-lookup:"+id).Scan(ctx, &identity, &fetched); err != nil || identity != source.ConfigurationIdentity || !fetched.Equal(first) {
		t.Fatalf("unchanged canonical response: identity=%q fetched=%v err=%v", identity, fetched, err)
	}
	apply(ProviderGraph{}, first.Add(2*time.Hour))
	var cleared bool
	if err := db.NewRaw(`SELECT accepted_configuration_identity IS NULL FROM provider_response_cache WHERE provider_source_id=? AND cache_key=?`,
		source.ID, "artist-lookup:"+id).Scan(ctx, &cleared); err != nil || !cleared {
		t.Fatalf("non-canonical response should clear identity: cleared=%v err=%v", cleared, err)
	}
}
