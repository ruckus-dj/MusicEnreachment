//go:build integration

package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func publicationResultForFixture(f publicationExecutionFixture) PublicationResult {
	size, mtime := int64(10), int64(20)
	observation := newValidPublicationStageObservation()
	observation.RelativePath = scopePublicationPath(observation.RelativePath, f.namespaceScope)
	return PublicationResult{
		Observation: observation,
		InstalledOwnership: PublicationCurrentOwnership{Version: PublicationCurrentOwnershipVersion, Identity: PublicationFileIdentity{
			SizeBytes: &size, MTime: &mtime, SHA256: observation.PayloadSHA256,
		}},
	}
}

func preparePublicationResultFixture(t *testing.T) publicationExecutionFixture {
	t.Helper()
	return preparePublicationResultFixtureFromExecution(t, newPublicationExecutionFixture(t), "")
}

func preparePublicationResultFixtureWithDatabase(t *testing.T, db *bun.DB, scope string) publicationExecutionFixture {
	t.Helper()
	return preparePublicationResultFixtureFromExecution(t, newPublicationExecutionFixtureWithDatabase(t, db, scope), scope)
}

func preparePublicationResultFixtureFromExecution(t *testing.T, f publicationExecutionFixture, scope string) publicationExecutionFixture {
	t.Helper()
	ctx := context.Background()
	nodes := scopePublicationManifest([]PublicationNamespaceNode{
		{CanonicalKey: "album", RelativePath: "album", NodeKind: "dir", DirectoryScope: "album"},
		{CanonicalKey: "album/track.flac", RelativePath: "album/track.flac", NodeKind: "file"},
	}, scope)
	manifest, err := json.Marshal(struct {
		Version int                        `json:"version"`
		Nodes   []PublicationNamespaceNode `json:"nodes"`
	}{Version: 1, Nodes: nodes})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE track_publication_attempt SET namespace_manifest=?::jsonb WHERE operation_id=?`, string(manifest), f.guard.OperationID); err != nil {
		t.Fatal(err)
	}
	if outcome, err := NewSetupManagerRepository(f.db).ClaimPublicationDelivery(ctx, f.guard); err != nil || outcome != PublicationDeliveryAcquired {
		t.Fatalf("claim publication delivery = %q, %v", outcome, err)
	}
	return f
}

func TestPublicationSettlementRejectsChangedExecutionPostgreSQL(t *testing.T) {
	for _, target := range []string{"attempt", "River timestamp", "claim"} {
		t.Run(target, func(t *testing.T) {
			t.Parallel()
			f := preparePublicationResultFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			// Pause after CURRENT has been written, but before we consume
			// the delivery. The competing change must commit independently.
			barrier := &publicationInstallWriteBarrier{match: "DELETE FROM track_publication_attempt a", before: func() {
				query, id := `UPDATE track_publication_attempt SET matching_confidence=0.37 WHERE operation_id=?`, any(f.guard.OperationID)
				switch target {
				case "River timestamp":
					query, id = `UPDATE river_job SET attempted_at=COALESCE(attempted_at,now())+interval '1 second' WHERE id=?`, f.guard.RiverJobID
				case "claim":
					query = `UPDATE publication_execution_claim SET state='quiescent' WHERE operation_id=?`
				}
				res, err := f.db.ExecContext(ctx, query, id)
				if err != nil {
					t.Fatal(err)
				}
				if err := requireRowsAffected(res, 1, "change settlement authority"); err != nil {
					t.Fatal(err)
				}
			}}
			repo := NewSetupManagerRepository(f.db.WithQueryHook(barrier))
			ok, err := repo.CommitPublicationResult(ctx, f.guard, publicationResultForFixture(f))
			if !barrier.hit || ok || !errors.Is(err, ErrPublicationAdmissionConflict) {
				t.Fatalf("paused=%t settlement=%t err=%v", barrier.hit, ok, err)
			}
			var intact bool
			if err := f.db.NewRaw(`SELECT EXISTS (
				SELECT 1 FROM operation o JOIN track_publication_attempt a ON a.operation_id=o.id
				JOIN publication_execution_claim c ON c.operation_id=o.id
				WHERE o.id=? AND o.state='running'
				AND NOT EXISTS (SELECT 1 FROM track_publication WHERE position_id=a.position_id)
				AND NOT EXISTS (SELECT 1 FROM publication_result_receipt WHERE operation_id=o.id)
			)`, f.guard.OperationID).Scan(ctx, &intact); err != nil || !intact {
				t.Fatalf("partial settlement: intact=%t err=%v", intact, err)
			}
		})
	}
}

func TestCommitPublicationResultInstallsCurrentProjectionPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := preparePublicationResultFixture(t)
	repository := NewSetupManagerRepository(f.db)
	digest := sha256.Sum256([]byte("original source"))
	// Seed only durable evidence. No location, analysis work or source selection
	// can supply a capture once publication history is gone.
	if _, err := f.db.NewRaw(`WITH frozen AS (
		UPDATE track_publication_attempt SET matching_confidence=0,
			frozen_inputs=jsonb_set(frozen_inputs,'{audio,source_sha256}',to_jsonb(encode(?::bytea,'hex')))
		WHERE operation_id=? RETURNING frozen_inputs->'audio' AS audio
	), variant AS (
		INSERT INTO media_variant(id,size_bytes,source_sha256,sha256_calculated_at,sha256_algorithm)
		SELECT (audio->>'media_variant_id')::uuid,(audio->>'size_bytes')::bigint,?,now(),'sha256' FROM frozen RETURNING source_sha256,size_bytes
	), observation AS (
		INSERT INTO media_probe_result(id,size_bytes,source_sha256,ffprobe_version,ffprobe_json,analysis_policy_version,observed_tags,inspected_at)
		SELECT (audio->>'probe_result_id')::uuid,size_bytes,source_sha256,audio->>'ffprobe_version',
			'{"format":{"duration":"42"}}',(audio->>'analysis_policy_version')::integer,'{}',now()
		FROM frozen CROSS JOIN variant
	)
	INSERT INTO media_metadata_result(id,winning_result_id,source_sha256,observed_tags,provenance,observed_at)
	SELECT ?,?,source_sha256,'{"TITLE":["Original title"]}','{}',now() FROM variant`,
		digest[:], f.guard.OperationID, digest[:], uuid.New(), uuid.New()).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if _, err := f.db.ExecContext(ctx, "INSERT INTO app_setting(setting_name,setting_value) VALUES ('output_directory',?)", root); err != nil {
		t.Fatal(err)
	}
	workspace, err := repository.RegisterPublicationWorkspace(ctx, f.guard, PublicationWorkspaceOrdinary, root)
	if err != nil {
		t.Fatal(err)
	}
	result := publicationResultForFixture(f)
	committed, err := repository.CommitPublicationResult(ctx, f.guard, result)
	if err != nil || !committed {
		t.Fatalf("commit publication result = %v, %v", committed, err)
	}
	recordedAt := requirePublicationResultReceipt(t, f.db, f.guard)
	var current TrackPublication
	if err := f.db.NewSelect().Model(&current).Where("position_id=?", f.guard.ExpectedPositionID).Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if current.Epoch != f.guard.Epoch || current.Generation != f.guard.CandidateGeneration || current.RelativePath != result.Observation.RelativePath || !sameJSONValue(current.ActualAudio, result.Observation.ActualAudio) || !sameJSONValue(current.ActualMetadata, result.Observation.ActualMetadata) {
		t.Fatalf("current publication does not match installed result: %+v", current)
	}
	if current.MatchingConfidence == nil || *current.MatchingConfidence != 0 {
		t.Fatalf("current confidence = %v; want the exact frozen value of zero", current.MatchingConfidence)
	}
	var state, stage string
	if err := f.db.NewRaw(`SELECT state,stage FROM operation WHERE id=?`, f.guard.OperationID).Scan(ctx, &state, &stage); err != nil {
		t.Fatal(err)
	}
	if state != "succeeded" || stage != "succeeded" {
		t.Fatalf("operation terminal state = %s/%s", state, stage)
	}
	for _, query := range []string{
		`SELECT count(*) FROM track_publication_attempt WHERE operation_id=?`,
		`SELECT count(*) FROM publication_execution_claim WHERE operation_id=?`,
	} {
		var count int
		if err := f.db.NewRaw(query, f.guard.OperationID).Scan(ctx, &count); err != nil || count != 0 {
			t.Fatalf("consumed delivery rows count = %d, %v", count, err)
		}
	}
	if err := f.db.NewRaw(`SELECT state,attempt FROM river_job WHERE id=?`, f.guard.RiverJobID).Scan(ctx, &state, new(int)); err != nil || state != "running" {
		t.Fatalf("River job is not the running delivery: %s, %v", state, err)
	}
	committed, err = repository.CommitPublicationResult(ctx, f.guard, result)
	if err != nil || committed {
		t.Fatalf("retry without attempt = %v, %v", committed, err)
	}
	if afterReplay := requirePublicationResultReceipt(t, f.db, f.guard); !afterReplay.Equal(recordedAt) {
		t.Fatalf("replay rewrote receipt time from %v to %v", recordedAt, afterReplay)
	}
	cutoff := time.Now().Add(time.Hour)
	if err := repository.DeleteSucceededBefore(ctx, cutoff); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.GetOperation(ctx, f.guard.OperationID); err != nil {
		t.Fatalf("workspace lost recovery owner: %v", err)
	}
	if err := repository.RetirePublicationWorkspace(ctx, workspace); err != nil {
		t.Fatal(err)
	}
	if err := repository.DeleteSucceededBefore(ctx, cutoff); err != nil {
		t.Fatal(err)
	}
	reopened := NewSetupManagerRepository(f.db)
	if _, err := reopened.GetOperation(ctx, f.guard.OperationID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("settled operation after workspace retirement: %v", err)
	}
	var releaseID uuid.UUID
	if err := f.db.NewRaw("SELECT release_id FROM release_track WHERE id=?", current.PositionID).Scan(ctx, &releaseID); err != nil {
		t.Fatal(err)
	}
	snapshot, err := reopened.ReadLibraryPublicationContext(ctx, releaseID, current.PositionID)
	if err != nil || snapshot.Current == nil || snapshot.Current.Record.Generation != current.Generation || snapshot.ActiveAttempt != nil {
		t.Fatalf("publication after history cleanup: %v", err)
	}
	if string(current.SourceSHA256) != string(digest[:]) {
		t.Fatalf("committed source SHA-256 = %x, want %x", current.SourceSHA256, digest)
	}
	if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		rewrite := PublicationInputs{Rewrite: &PublicationRewriteInput{CurrentGeneration: current.Generation}}
		capture, err := publicationMatchingCapture(ctx, tx, current.PositionID, rewrite)
		if err != nil {
			return err
		}
		if capture == nil || capture.WorkID != uuid.Nil || capture.LocationID != uuid.Nil ||
			!sameJSONValue(capture.Tags, json.RawMessage(`{"TITLE":["Original title"]}`)) ||
			!sameJSONValue(capture.ProbeResult, json.RawMessage(`{"format":{"duration":"42"}}`)) {
			t.Fatalf("original matching evidence after cleanup = %+v", capture)
		}
		rewrite.Rewrite.CurrentGeneration = uuid.New()
		if stale, err := publicationMatchingCapture(ctx, tx, current.PositionID, rewrite); err != nil || stale != nil {
			t.Fatalf("unrelated generation returned %+v, %v", stale, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if after := requirePublicationResultReceipt(t, f.db, f.guard); !after.Equal(recordedAt) {
		t.Fatal("cleanup changed generation receipt")
	}
}

func TestCommitPublicationResultSQLFailureRollsBackAllStatePostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := preparePublicationResultFixture(t)
	// The digest exists and has the correct size, but belongs to another variant.
	digest := sha256.Sum256([]byte("other source"))
	if _, err := f.db.ExecContext(ctx, `WITH frozen AS (
		UPDATE track_publication_attempt SET frozen_inputs=jsonb_set(frozen_inputs,'{audio,source_sha256}',to_jsonb(encode(?::bytea,'hex')))
		WHERE operation_id=? RETURNING frozen_inputs->'audio' AS audio
	), probe AS (
		INSERT INTO media_probe_result(id,size_bytes,ffprobe_version,ffprobe_json,analysis_policy_version,observed_tags,inspected_at)
		SELECT (audio->>'probe_result_id')::uuid,(audio->>'size_bytes')::bigint,
			audio->>'ffprobe_version','{}',(audio->>'analysis_policy_version')::integer,'{}',now() FROM frozen
	)
	INSERT INTO media_variant(id,size_bytes,source_sha256,sha256_calculated_at,sha256_algorithm)
	SELECT ?, (audio->>'size_bytes')::bigint, ?, now(),'SHA-256' FROM frozen`, digest[:], f.guard.OperationID, uuid.New(), digest[:]); err != nil {
		t.Fatal(err)
	}
	if ok, err := NewSetupManagerRepository(f.db).CommitPublicationResult(ctx, f.guard, publicationResultForFixture(f)); ok || !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("settled with another variant's digest: %v, %v", ok, err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE track_publication_attempt SET frozen_inputs=frozen_inputs #- '{audio,source_sha256}' WHERE operation_id=?`, f.guard.OperationID); err != nil {
		t.Fatal(err)
	}
	var generation uuid.UUID
	if err := f.db.NewRaw(`SELECT candidate_generation FROM track_publication_attempt WHERE operation_id=?`, f.guard.OperationID).Scan(ctx, &generation); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `CREATE FUNCTION fail_publication_result_attempt_delete() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected publication result failure'; END $$`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `CREATE TRIGGER fail_publication_result_attempt_delete AFTER DELETE ON track_publication_attempt FOR EACH ROW EXECUTE FUNCTION fail_publication_result_attempt_delete()`); err != nil {
		t.Fatal(err)
	}
	_, err := NewSetupManagerRepository(f.db).CommitPublicationResult(ctx, f.guard, publicationResultForFixture(f))
	if err == nil {
		t.Fatal("expected injected SQL failure")
	}
	requireNoPublicationResultReceipt(t, f.db)
	var count int
	if err := f.db.NewRaw(`SELECT count(*) FROM track_publication WHERE position_id=?`, f.guard.ExpectedPositionID).Scan(ctx, &count); err != nil || count != 0 {
		t.Fatalf("projection survived rollback: count=%d err=%v", count, err)
	}
	var state, phase, claimState string
	if err := f.db.NewRaw(`SELECT state FROM operation WHERE id=?`, f.guard.OperationID).Scan(ctx, &state); err != nil {
		t.Fatal(err)
	}
	if err := f.db.NewRaw(`SELECT phase FROM track_publication_attempt WHERE operation_id=?`, f.guard.OperationID).Scan(ctx, &phase); err != nil {
		t.Fatal(err)
	}
	if err := f.db.NewRaw(`SELECT state FROM publication_execution_claim WHERE operation_id=?`, f.guard.OperationID).Scan(ctx, &claimState); err != nil {
		t.Fatal(err)
	}
	if state != "running" || phase != "preparing" || claimState != "executing" {
		t.Fatalf("rollback changed authority: operation=%s attempt=%s claim=%s", state, phase, claimState)
	}
	for _, table := range []string{"publication_source_hold", "operation_tool_read_hold"} {
		if err := f.db.NewRaw(`SELECT count(*) FROM `+table+` WHERE operation_id=?`, f.guard.OperationID).Scan(ctx, &count); err != nil || count != 0 {
			t.Fatalf("rollback changed %s: count=%d err=%v", table, count, err)
		}
	}
	if err := f.db.NewRaw(`SELECT candidate_generation FROM track_publication_attempt WHERE operation_id=?`, f.guard.OperationID).Scan(ctx, &generation); err != nil || generation != f.guard.CandidateGeneration {
		t.Fatalf("attempt changed after rollback: generation=%s err=%v", generation, err)
	}
}

func PublicationCapturesAcrossRootRemoval(t *testing.T, db *bun.DB, audio PublicationAudioInput, digest [sha256.Size]byte, locations int64) (IncomingGroupingCapture, IncomingGroupingCapture) {
	t.Helper()
	ctx := t.Context()
	repo := NewSetupManagerRepository(db)
	f := preparePublicationResultFixtureWithDatabase(t, db, "probe")
	position := f.guard.ExpectedPositionID
	check := func(label string, input PublicationInputs) IncomingGroupingCapture {
		t.Helper()
		var result IncomingGroupingCapture
		if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			capture, err := publicationMatchingCapture(ctx, tx, position, input)
			if err != nil || capture == nil {
				t.Fatalf("%s capture = %+v, %v", label, capture, err)
			}
			duration, err := exactStoredMetadataDuration(capture.ProbeResult)
			if err != nil || duration == nil {
				t.Fatalf("%s duration from %s: %v", label, capture.ProbeResult, err)
			}
			t.Logf("%s duration = %.0f s", label, *duration)
			if *duration != 180 || capture.ProbeWinner == nil || *capture.ProbeWinner != audio.ProbeResultID {
				t.Errorf("%s probe = %v, duration = %v, want %s and 180", label, capture.ProbeWinner, *duration, audio.ProbeResultID)
			}
			result = *capture
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return result
	}
	before := check("selected work", PublicationInputs{Audio: &audio})
	input := publicationInputsFixture(t, "audio")
	input.Audio.WorkID, input.Audio.MediaVariantID, input.Audio.ProbeResultID = audio.WorkID, audio.MediaVariantID, audio.ProbeResultID
	input.Audio.RootID, input.Audio.LocationID = audio.RootID, audio.LocationID
	input.Audio.SourceSHA256, input.Audio.SizeBytes = hex.EncodeToString(digest[:]), before.SizeBytes
	input.Audio.FFProbeVersion, input.Audio.AnalysisPolicyVersion = *before.ProbeVersion, *before.ProbePolicy
	if _, err := db.ExecContext(ctx, "UPDATE track_publication_attempt SET frozen_inputs=?::jsonb WHERE operation_id=?", string(mustJSON(input)), f.guard.OperationID); err != nil {
		t.Fatal(err)
	}
	if ok, err := repo.CommitPublicationResult(ctx, f.guard, publicationResultForFixture(f)); err != nil || !ok {
		t.Fatalf("commit selected probe: %v, %v", ok, err)
	}
	if err := NewSourceInventoryRepository(db).DeleteSourceRoot(ctx, audio.RootID, audio.ConfiguredRootPath, locations); err != nil {
		t.Fatal(err)
	}
	if err := repo.DeleteSucceededBefore(ctx, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	// Changing the metadata catalog after cleanup must not replace the
	// analysis accepted for this generation, even for an identical SHA.
	var releaseID uuid.UUID
	if err := db.NewRaw("SELECT release_id FROM release_track WHERE id=?", position).Scan(ctx, &releaseID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO provider(id,code) VALUES (?, 'musicbrainz') ON CONFLICT (code) DO NOTHING", uuid.New()); err != nil {
		t.Fatal(err)
	}
	for _, code := range []string{"musicbrainz", "local"} {
		edition := uuid.New()
		var provider uuid.UUID
		if err := db.NewRaw("INSERT INTO provider_release(id,provider_id,provider_key,title) SELECT ?,id,?,'Probe edition' FROM provider WHERE code=? RETURNING provider_id", edition, edition.String(), code).Scan(ctx, &provider); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, testpostgres.ManualBindingSQL("release", 1), provider, edition, releaseID); err != nil {
			t.Fatal(err)
		}
		if err := repo.SetMetadataEdition(ctx, releaseID, uuid.Nil, edition); err != nil {
			t.Fatal(err)
		}
		var retained bool
		if err := db.NewRaw(`SELECT p.source_sha256=? AND p.source_probe_result_id=? FROM track_publication p JOIN media_probe_result r ON (r.source_sha256,r.id)=(p.source_sha256,p.source_probe_result_id) WHERE p.position_id=? AND p.generation=?`, digest[:], audio.ProbeResultID, position, f.guard.CandidateGeneration).Scan(ctx, &retained); err != nil || !retained {
			t.Fatalf("%s pin changed CURRENT source or probe: %v", code, err)
		}
	}
	return before, check("CURRENT rewrite after cleanup", PublicationInputs{Rewrite: &PublicationRewriteInput{CurrentGeneration: f.guard.CandidateGeneration}})
}
