//go:build integration

package jobs

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestLocalRecheckRecordingMergePreservesHeldSourcePostgreSQL(t *testing.T) {
	t.Parallel()
	runLocalFallbackAndMusicBrainzRecoveryWithHook(t, "same position", localRecheckProviderHealthy, 0,
		func(ctx context.Context, fixture analysisDispatchFixture, cache *persistence.ProviderCacheRepository, recheck uuid.UUID) {
			testLocalRecheckRecordingMerge(t, ctx, fixture, cache, recheck)
		})
}

func testLocalRecheckRecordingMerge(t *testing.T, ctx context.Context, fixture analysisDispatchFixture,
	cache *persistence.ProviderCacheRepository, recheck uuid.UUID,
) {
	t.Helper()
	db := fixture.database
	path := filepath.Join(fixture.source, "album", "track.flac")
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var position, owner uuid.UUID
	var variant domain.MediaVariantID
	var receiptBefore, holdBefore string
	if err := db.NewRaw(`SELECT (r.incumbent_snapshot->'sources'->0->>'release_track_id')::uuid,
		s.media_variant_id,rt.recording_id,r.incumbent_snapshot::text,to_jsonb(s)::text
		FROM matching_local_recheck r JOIN matching_local_recheck_source s ON s.recheck_id=r.id
		JOIN release_track rt ON rt.id=(r.incumbent_snapshot->'sources'->0->>'release_track_id')::uuid
		WHERE r.id=? AND s.work_id=? AND s.source_location_id=? AND r.state='waiting'`,
		recheck, fixture.work.ID, fixture.track.ID).Scan(ctx, &position, &variant, &owner, &receiptBefore, &holdBefore); err != nil {
		t.Fatalf("read actual Local fallback and source hold: %v", err)
	}
	config, err := fixture.registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var source persistence.AutomaticFallbackProviderSource
	if err := db.NewRaw(`SELECT s.id,s.provider_id,s.endpoint,s.configuration_identity FROM provider_source s
		JOIN provider p ON p.id=s.provider_id WHERE p.code='musicbrainz' AND s.endpoint LIKE ?`,
		"%"+config.BaseURL+"%").Scan(ctx, &source); err != nil {
		t.Fatal(err)
	}
	old, target, oldID, targetID := uuid.NewString(), uuid.NewString(), uuid.New(), uuid.New()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	// Link the already-held variant to a second position after admission.
	// It has the same recording owner, so the merge affects both positions.
	secondTrack, secondPosition := uuid.New(), uuid.New()
	exec(`INSERT INTO local_track(id,title) VALUES (?,'second position')`, secondTrack)
	exec(`WITH fixture_position AS (
		INSERT INTO release_track(id,release_id,track_id,recording_id,position)
		SELECT ?,release_id,?,?,position+1 FROM release_track WHERE id=? RETURNING release_id, medium
	), fixture_medium AS (
		INSERT INTO release_medium(release_id,medium)
		SELECT DISTINCT release_id, medium FROM fixture_position
		ON CONFLICT (release_id,medium) DO NOTHING
	) SELECT 1 FROM fixture_position`, secondPosition, secondTrack, owner, position)
	exec(`INSERT INTO track_source(id,track_id,media_variant_id,decision_method) VALUES (?,?,?,'manual')`, uuid.New(), secondTrack, variant)

	exec(`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'old'),(?,?,?,'target')`,
		oldID, source.ProviderID, old, targetID, source.ProviderID, target)
	exec(testpostgres.ManualBindingSQL("recording", 1), source.ProviderID, oldID, owner)
	exec(`INSERT INTO musicbrainz_lookup_issue(provider_source_id,configuration_identity,entity_kind,mbid,status,
		replacement_mbid,generation,fetch_order,observed_at) VALUES (?,?,'recording',?,'replacement_pending',?,1,1,now())`,
		source.ID, source.ConfigurationIdentity, old, target)
	exec(`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,raw_source,authority,
		complete,fetch_order,content_revision,last_successful_check_at)
		VALUES (?,?,'recording',?,'target',jsonb_build_object('id',?::text),3,true,1,1,now())`,
		source.ID, source.ProviderID, target, target)
	exec(`INSERT INTO provider_response_cache(provider_source_id,provider_id,cache_key,payload,fetched_at,generation,fetch_order,
		accepted_generation,accepted_payload_sha256,accepted_configuration_identity)
		VALUES (?,?,?,jsonb_build_object('id',?::text),now(),1,1,1,?,?)`,
		source.ID, source.ProviderID, "recording-lookup:"+target, target, bytes.Repeat([]byte{1}, 32), source.ConfigurationIdentity)
	var epoch uuid.UUID
	var attemptsBefore, publicationsBefore, publicationOpsBefore int
	if err := db.NewRaw(`SELECT output_epoch,(SELECT count(*) FROM track_publication_attempt),
		(SELECT count(*) FROM track_publication),
		(SELECT count(*) FROM operation WHERE kind='publish_track_v1')
		FROM publication_namespace_state WHERE singleton=true`).
		Scan(ctx, &epoch, &attemptsBefore, &publicationsBefore, &publicationOpsBefore); err != nil {
		t.Fatal(err)
	}
	positions := []uuid.UUID{position, secondPosition}
	previous := make(map[uuid.UUID]int64)
	afterMerge := make(map[uuid.UUID]int64)
	for _, id := range positions {
		var generation int64
		if err := db.NewRaw(`SELECT COALESCE((SELECT requested_generation FROM publication_reconciliation_request
			WHERE output_epoch=? AND position_id=?),0)`, epoch, id).Scan(ctx, &generation); err != nil {
			t.Fatal(err)
		}
		previous[id] = generation
	}
	testpostgres.SeedCatalogRevisions(t, db)
	if err := cache.ReconcileMusicBrainzReplacements(ctx, source, time.Now().Add(-time.Hour)); err != nil {
		t.Fatalf("reconcile real recording merge with Local hold: %v", err)
	}
	var moved bool
	var conflict string
	if err := db.NewRaw(`SELECT EXISTS(SELECT 1 FROM provider_local_recording
		WHERE provider_id=? AND provider_recording_id=? AND local_recording_id=?),
		COALESCE((SELECT merge_conflict_reason FROM musicbrainz_lookup_issue
			WHERE provider_source_id=? AND entity_kind='recording' AND mbid=?),'')`,
		source.ProviderID, targetID, owner, source.ID, old).Scan(ctx, &moved, &conflict); err != nil || !moved {
		t.Errorf("recording binding did not move while original source is held: moved=%v conflict=%q err=%v", moved, conflict, err)
	}
	var receiptAfter, holdAfter string
	if err := db.NewRaw(`SELECT r.incumbent_snapshot::text,to_jsonb(s)::text
		FROM matching_local_recheck r JOIN matching_local_recheck_source s ON s.recheck_id=r.id
		WHERE r.id=? AND s.media_variant_id=? AND r.state='waiting'`, recheck, variant).
		Scan(ctx, &receiptAfter, &holdAfter); err != nil || receiptAfter != receiptBefore || holdAfter != holdBefore {
		t.Errorf("merge changed frozen Local receipt or source hold: receipt unchanged=%v hold unchanged=%v err=%v",
			receiptAfter == receiptBefore, holdAfter == holdBefore, err)
	}
	for _, id := range positions {
		var generation, dirty int64
		var requiresCurrent bool
		if err := db.NewRaw(`SELECT r.requested_generation,r.requires_current,d.generation
			FROM publication_reconciliation_request r JOIN publication_reconciliation_dirty_scope d
			ON d.output_epoch=r.output_epoch AND d.position_id=r.position_id AND d.scope='binding_change'
			WHERE r.output_epoch=? AND r.position_id=?`, epoch, id).
			Scan(ctx, &generation, &requiresCurrent, &dirty); err != nil || generation != previous[id]+1 || dirty != generation || !requiresCurrent {
			t.Errorf("position %s binding demand: previous=%d generation=%d dirty=%d requires_current=%v err=%v", id, previous[id], generation, dirty, requiresCurrent, err)
		}
		afterMerge[id] = generation
	}
	if err := cache.ReconcileMusicBrainzReplacements(ctx, source, time.Now().Add(-time.Hour)); err != nil {
		t.Errorf("replay merge: %v", err)
	}
	for _, id := range positions {
		var generation int64
		if err := db.NewRaw(`SELECT COALESCE((SELECT requested_generation FROM publication_reconciliation_request
			WHERE output_epoch=? AND position_id=?),0)`, epoch, id).Scan(ctx, &generation); err != nil || generation != afterMerge[id] {
			t.Errorf("position %s replay changed generation: after merge=%d after replay=%d err=%v", id, afterMerge[id], generation, err)
		}
	}
	var attempts, publications, publicationOps int
	if err := db.NewRaw(`SELECT (SELECT count(*) FROM track_publication_attempt),
		(SELECT count(*) FROM track_publication),(SELECT count(*) FROM operation WHERE kind='publish_track_v1')`).
		Scan(ctx, &attempts, &publications, &publicationOps); err != nil ||
		attempts != attemptsBefore || publications != publicationsBefore || publicationOps != publicationOpsBefore {
		t.Errorf("merge authorized publication: attempts=%d publications=%d operations=%d err=%v", attempts, publications, publicationOps, err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(original, after) {
		t.Errorf("held original changed: %v", err)
	}
}
