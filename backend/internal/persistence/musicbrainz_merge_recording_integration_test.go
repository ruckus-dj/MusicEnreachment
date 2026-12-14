//go:build integration

package persistence

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestMusicBrainzRecordingMergeChecksPredecessorPositionsPostgreSQL(t *testing.T) {
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	repo, source := seedMusicBrainzMergeSource(t, ctx, db)
	providerID := source.ProviderID
	secondary := ProviderSource{ID: uuid.New(), ProviderID: providerID, Namespace: "secondary", Endpoint: "https://secondary.example.test/ws/2", ConfigurationIdentity: "previous"}
	if err := repo.CreateProviderSource(ctx, &secondary); err != nil {
		t.Fatal(err)
	}
	first, firstKey := uuid.New(), uuid.New()
	owner, other := uuid.New(), uuid.New()
	artist, release, track, releaseID, trackID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	ownerTrackID := uuid.New()
	exec := musicBrainzMergeTestExec(t, ctx, db)
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		for _, fixture := range []struct {
			query string
			args  []any
		}{
			{`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'first')`,
				[]any{first, providerID, firstKey}},
			{`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'edition')`, []any{release, providerID, uuid.New()}},
			{`INSERT INTO provider_release_track(id,provider_id,release_id,recording_id,displayed_number,present)
				VALUES (?,?,?,?,'1',false)`, []any{track, providerID, release, first}},
			{`INSERT INTO local_artist(id,name) VALUES (?,'artist')`, []any{artist}},
			{`INSERT INTO local_release(id,title) VALUES (?,'release')`, []any{releaseID}},
			{`INSERT INTO release_artist(release_id,position,artist_id,name,name_join_phrase)
				VALUES (?,0,?,'artist','')`, []any{releaseID, artist}},
			{`INSERT INTO local_recording(id,title) VALUES (?,'old owner'),(?,'manual owner')`, []any{owner, other}},
			{`INSERT INTO local_track(id,title) VALUES (?,'track'),(?,'unbound track')`, []any{trackID, ownerTrackID}},
			{`WITH fixture_position AS (
				INSERT INTO release_track(release_id,track_id,recording_id,medium,position) VALUES (?,?,?,0,0),(?,?,?,0,1) RETURNING release_id, medium
			), fixture_medium AS (
				INSERT INTO release_medium(release_id,medium)
				SELECT DISTINCT release_id, medium FROM fixture_position
				ON CONFLICT (release_id,medium) DO NOTHING
			) SELECT 1 FROM fixture_position`,
				[]any{releaseID, trackID, other, releaseID, ownerTrackID, owner}},
			{testpostgres.ManualBindingSQL("track", 1), []any{providerID, track, trackID}},
		} {
			if _, err := tx.ExecContext(ctx, fixture.query, fixture.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	input := seedMusicBrainzRecordingMerge(t, ctx, db, source, owner)
	exec(testpostgres.AliasSQL(`INSERT INTO musicbrainz_accepted_alias
		(provider_id,entity_kind,old_mbid,target_mbid,issue_target_mbid,provider_source_id,configuration_identity,issue_fetch_order)
		VALUES (?,'recording',?,?,?,?,?,1)`), providerID, firstKey, input.OldMBID, input.OldMBID, source.ID, source.ConfigurationIdentity)
	var old, target uuid.UUID
	if err := db.NewRaw(`SELECT old.id,target.id FROM provider_recording old JOIN provider_recording target USING (provider_id)
		WHERE old.provider_id=? AND old.provider_key=? AND target.provider_key=?`,
		providerID, input.OldMBID, input.TargetMBID).Scan(ctx, &old, &target); err != nil {
		t.Fatal(err)
	}

	merge := musicBrainzMergeContext{
		ProviderSourceID: source.ID, ProviderID: providerID, Kind: "recording",
		OldMBID: input.OldMBID, TargetMBID: input.TargetMBID,
		OldProviderEntityID: old, TargetProviderEntityID: target, OldOwnerID: owner,
	}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		reason, err := moveMusicBrainzRecordingBinding(ctx, tx, merge)
		if err == nil && reason != "local_recording_conflict" {
			t.Errorf("merge with an incompatible alias-backed position: %q", reason)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var retained uuid.UUID
	if err := db.NewRaw(`SELECT provider_recording_id FROM provider_local_recording WHERE provider_id=? AND local_recording_id=?`,
		providerID, owner).Scan(ctx, &retained); err != nil || retained != old {
		t.Fatalf("conflicting merge moved recording binding: %s (%v)", retained, err)
	}
	// Now make the predecessor visible only in an inactive source. The
	// provider-wide registry track deliberately points at another recording.
	unrelatedRecording := uuid.New()
	exec(`INSERT INTO provider_recording(id,provider_id,provider_key,title) VALUES (?,?,?,'unrelated')`, unrelatedRecording, providerID, uuid.New())
	testpostgres.SeedCatalogRevisions(t, db)
	exec(`UPDATE provider_release_track SET recording_id=? WHERE provider_id=? AND id=?`, unrelatedRecording, providerID, track)
	exec(`INSERT INTO provider_source_release_track(provider_source_id,provider_id,track_id,release_id,recording_id,
		medium,position,displayed_number,authority,fetch_order) VALUES (?,?,?,?,?,0,0,'1',3,1)`,
		secondary.ID, providerID, track, release, first)
	observeGraph := func(ctx context.Context, tx bun.Tx) error {
		merge.Graph = &musicBrainzGraphCapture{providerID: providerID}
		_, err := readMusicBrainzMergePredecessors(ctx, tx, merge)
		return err
	}
	holder, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	if err := observeGraph(ctx, holder); err != nil {
		t.Fatal(err)
	}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		proof := musicBrainzGraphCapture{providerID: providerID}
		if err := proof.observe(ctx, tx, "recording", firstKey.String()); err != nil {
			return err
		}
		return proof.advance(ctx, tx)
	}); err != nil {
		t.Fatal(err)
	}
	if err := merge.Graph.advance(ctx, holder); !errors.Is(err, errMusicBrainzMergeStale) {
		t.Fatalf("flatten after predecessor change: %v, want stale", err)
	}
	if err := holder.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := observeGraph(ctx, tx); err != nil {
			return err
		}
		scope, err := observeMusicBrainzMergeCompatibilityScope(ctx, tx, merge)
		if err != nil {
			return err
		}
		reason, err := moveMusicBrainzRecordingBinding(ctx, tx, merge)
		if err != nil || reason != "local_recording_conflict" {
			t.Fatalf("merge with an incompatible source-only position: %q, %v", reason, err)
		}
		writer, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if err := writeCatalogEdgesForTest(writer, db, providerSourceTrackMutation, `UPDATE provider_source_release_track
			SET present=false WHERE provider_source_id=? AND track_id=?`, secondary.ID, track); err != nil {
			t.Fatalf("remove secondary projection during merge: %v", err)
		}
		return scope.advance(ctx, tx)
	}); !errors.Is(err, errMusicBrainzMergeStale) {
		t.Fatalf("stale conflict after removing secondary projection: %v", err)
	}
	exec(`UPDATE provider_source_release_track SET present=true WHERE provider_source_id=? AND track_id=?`, secondary.ID, track)
	var position, epoch uuid.UUID
	if err := db.NewRaw(`SELECT id FROM release_track WHERE track_id=?`, trackID).Scan(ctx, &position); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &epoch); err != nil {
		t.Fatal(err)
	}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		positions, err := readMusicBrainzMergeBindingPositions(ctx, tx, merge)
		if err != nil {
			return err
		}
		for _, got := range positions {
			if got == position {
				return nil
			}
		}
		t.Errorf("secondary provider predecessor position %s missing from affected positions %v", position, positions)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Once that position is compatible, the ordinary publication attempt
	// backed by the secondary source must not veto an actual merge.
	exec(`UPDATE release_track SET recording_id=CASE WHEN id=? THEN ?::uuid ELSE ?::uuid END
		WHERE release_id=? AND track_id IN (?,?)`, position, owner, other, releaseID, trackID, ownerTrackID)
	operation, candidate := uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO operation(id,kind,state,stage,input_snapshot)
			VALUES (?,'publish_track_v1','queued','queued',jsonb_build_object(
				'version',1,'position_id',?::uuid,'output_epoch',?::uuid,'intent_kind','rewrite'))`, operation, position, epoch); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO track_publication_attempt
			(operation_id,position_id,epoch,candidate_generation,intent_kind,phase,frozen_inputs,namespace_manifest)
			VALUES (?,?,?,?,'rewrite','queued',jsonb_build_object('provider_tags',
				jsonb_build_object('provider_source_id',?::text)),'{}')`, operation, position, epoch, candidate, secondary.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if conflict, err := repo.acceptMusicBrainzMerge(ctx, input, moveMusicBrainzRecordingBinding); err != nil || conflict != "" {
		t.Fatalf("merge with ordinary secondary-source attempt: conflict=%q, err=%v", conflict, err)
	}
	if err := db.NewRaw(`SELECT provider_recording_id FROM provider_local_recording WHERE provider_id=? AND local_recording_id=?`,
		providerID, owner).Scan(ctx, &retained); err != nil || retained != target {
		t.Fatalf("compatible merge did not move recording binding: %s (%v)", retained, err)
	}
	var attemptRetained bool
	if err := db.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM track_publication_attempt WHERE operation_id=? AND position_id=? AND candidate_generation=? AND phase='queued'
	)`, operation, position, candidate).Scan(ctx, &attemptRetained); err != nil || !attemptRetained {
		t.Fatalf("ordinary publication attempt was not retained: retained=%t, err=%v", attemptRetained, err)
	}
}
