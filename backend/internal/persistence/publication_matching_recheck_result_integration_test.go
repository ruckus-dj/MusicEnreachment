//go:build integration

package persistence

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/uptrace/bun"
)

func seedMatchingRecheckMove(t *testing.T, f publicationExecutionFixture, outputRoot string, samePath bool) (TrackPublication, uuid.UUID, matchingLocalRecheckSnapshotSource, PublicationResult) {
	t.Helper()
	ctx := t.Context()
	outcome := publicationResultForFixture(f)
	input := publicationInputsFixture(t, "audio")
	input.SourceAuthorityMode = "automatic"
	input.Audio.SizeBytes = 10
	seedPublicationAudioEvidence(t, ctx, f.db, input.Audio)
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := f.db.NewRaw(statement, args...).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	position, track, release := uuid.New(), uuid.New(), uuid.New()
	association, variant, claimID := uuid.New(), input.Audio.MediaVariantID, uuid.New()
	exec(`UPDATE track_publication_attempt SET frozen_inputs=?::jsonb WHERE operation_id=?`, string(mustJSON(input)), f.guard.OperationID)
	// First-audio freshness requires the attempt's immutable cover receipt. This
	// fixture has no selected cover, so freeze the explicit absent state.
	exec(`INSERT INTO publication_attempt_cover_input(operation_id,position_id,release_id,authority_revision,authority_mode,state)
		SELECT ?,position.id,position.release_id,1,'automatic','absent'
		FROM release_track position WHERE position.id=?`, f.guard.OperationID, f.guard.ExpectedPositionID)
	exec(`WITH local AS (INSERT INTO local_release(id,title) VALUES (?,'Old Local release') RETURNING id),
		artist AS (INSERT INTO local_artist(id,name) VALUES (?,'Local artist') RETURNING id)
		INSERT INTO release_artist(release_id,position,artist_id,name) SELECT local.id,0,artist.id,'Local artist' FROM local,artist`,
		release, uuid.New())
	exec(`INSERT INTO local_track(id,title) VALUES (?,'Old Local track')`, track)
	exec(`WITH fixture_position AS (
		INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,0) RETURNING release_id, medium
	), fixture_medium AS (
		INSERT INTO release_medium(release_id,medium)
		SELECT DISTINCT release_id, medium FROM fixture_position
		ON CONFLICT (release_id,medium) DO NOTHING
	) SELECT 1 FROM fixture_position`, position, release, track)
	exec(`INSERT INTO track_source(id,track_id,media_variant_id,decision_method,decision_origin,compatible,selected,metadata)
		VALUES (?,?,?,'automatic',?,true,true,'{}'::jsonb)`, association, track, variant, DecisionOriginLocalFallback)
	old := TrackPublication{SourceSHA256: variant[:], SourceProbeResultID: &input.Audio.ProbeResultID,
		PositionID: position, Epoch: f.guard.Epoch, Generation: uuid.New(), RelativePath: outcome.Observation.RelativePath,
		Ownership: mustJSON(outcome.InstalledOwnership), ActualAudio: outcome.Observation.ActualAudio,
		ActualMetadata: outcome.Observation.ActualMetadata, ActualAssets: outcome.Observation.ActualAssets,
		QualityPolicyVersion: outcome.Observation.QualityPolicyVersion, ValidatedAt: time.Now(),
	}
	if !samePath {
		old.RelativePath = scopePublicationPath("album/local.flac", f.namespaceScope)
		old.Ownership = mustJSON(writeMatchingRecheckOutput(t, outputRoot, old.RelativePath, "predecessor bytes"))
		outcome.InstalledOwnership = writeMatchingRecheckOutput(t, outputRoot, outcome.Observation.RelativePath, "destination bytes")
		outcome.Observation.PayloadSHA256 = outcome.InstalledOwnership.Identity.SHA256
	}
	if _, err := f.db.NewInsert().Model(&old).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(old.RelativePath))
	exec(`INSERT INTO publication_namespace_claim(id,epoch,key_digest,canonical_key,relative_path,node_kind,owner_position_id)
		VALUES (?,?,?,?,?,'file',?)`, claimID, old.Epoch, digest[:], old.RelativePath, old.RelativePath, position)
	exec(`INSERT INTO publication_namespace_reservation(namespace_claim_id,position_id,generation) VALUES (?,?,?)`,
		claimID, position, old.Generation)
	fileClaim := claimID
	if !samePath {
		fileClaim = uuid.New()
		path := outcome.Observation.RelativePath
		digest := sha256.Sum256([]byte(path))
		exec(`INSERT INTO publication_namespace_claim(id,epoch,key_digest,canonical_key,relative_path,node_kind,owner_position_id)
			VALUES (?,?,?,?,?,'file',?)`, fileClaim, old.Epoch, digest[:], path, path, f.guard.ExpectedPositionID)
	}
	exec(`INSERT INTO publication_namespace_reservation(namespace_claim_id,position_id,generation) VALUES (?,?,?)`,
		fileClaim, f.guard.ExpectedPositionID, f.guard.CandidateGeneration)
	if samePath {
		dirs := scopePublicationManifest([]PublicationNamespaceNode{
			{CanonicalKey: "album", RelativePath: "album", NodeKind: "dir", DirectoryScope: "album"},
		}, f.namespaceScope)
		for _, node := range dirs {
			directoryID := uuid.New()
			exec(`INSERT INTO publication_namespace_claim(id,epoch,key_digest,canonical_key,relative_path,node_kind,directory_scope_key)
				VALUES (?,?,?,?,?,'dir',?)`, directoryID, old.Epoch, publicationNamespaceKeyDigest(node.CanonicalKey),
				node.CanonicalKey, node.RelativePath, node.DirectoryScope)
			exec(`INSERT INTO publication_namespace_reservation(namespace_claim_id,position_id,generation) VALUES (?,?,?),(?,?,?)`,
				directoryID, position, old.Generation, directoryID, f.guard.ExpectedPositionID, f.guard.CandidateGeneration)
		}
	}
	return old, claimID, matchingLocalRecheckSnapshotSource{
		ReleaseTrackID: position, LocalTrackID: track, TrackSourceID: association, TrackSourceInserted: true, MediaVariantID: variant,
	}, outcome
}

func TestMatchingRecheckSamePathRetirementScopesOverlapPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	first := preparePublicationResultFixture(t)
	second := preparePublicationResultFixtureWithDatabase(t, first.db, "independent")
	moved := preparePublicationResultFixtureWithDatabase(t, first.db, "batch")
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	firstOld, firstClaim, firstSource, firstResult := seedMatchingRecheckMove(t, first, "", true)
	secondOld, secondClaim, secondSource, secondResult := seedMatchingRecheckMove(t, second, "", true)
	movedOld, movedClaim, movedSource, movedResult := seedMatchingRecheckMove(t, moved, root, false)
	sourceRoot, scan := uuid.New(), uuid.New()
	sourcePath := t.TempDir()
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := first.db.ExecContext(ctx, statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO source_root(id,configured_path,display_name,scan_generation,inventory_path,processing_mode,status)
		VALUES (?,?,'Retirement source',1,?,'in_place','available')`, sourceRoot, sourcePath, sourcePath)
	exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
		VALUES (?,'scan_source','succeeded','succeeded','{}'::jsonb,now())`, scan)
	bindWork := func(source *matchingLocalRecheckSnapshotSource, path string) {
		source.SourceRootID, source.SourceLocationID, source.WorkID = sourceRoot, uuid.New(), uuid.New()
		exec(`INSERT INTO source_location(id,source_root_id,relative_path,size_bytes,mtime,last_seen_scan_generation,probe_status,media_variant_id)
			VALUES (?,?,?,10,'2025-01-01 UTC',1,'audio',?)`, source.SourceLocationID, sourceRoot, path, source.MediaVariantID)
		exec(`INSERT INTO source_analysis_work(id,location_id,source_root_id,configured_path,inventory_path,relative_path,size_bytes,mtime,origin_scan_operation_id,current_location_id)
			VALUES (?,?,?,?,?,?,10,'2025-01-01 UTC',?,?)`, source.WorkID, source.SourceLocationID, sourceRoot, sourcePath,
			sourcePath, path, scan, source.SourceLocationID)
		exec(`INSERT INTO source_work_variant_identity(work_id,media_variant_id) VALUES (?,?)`, source.WorkID, source.MediaVariantID)
	}
	// Distinct source works under one root must not conflict.
	bindWork(&firstSource, "first.flac")
	bindWork(&secondSource, "second.flac")
	seedMatchingRecheckReceipt(t, first, seedMatchingRecheckBatch(t, first.db, firstSource), firstOld, firstClaim, true)
	seedMatchingRecheckReceipt(t, second, seedMatchingRecheckBatch(t, first.db, secondSource), secondOld, secondClaim, true)
	movedRecheck := seedMatchingRecheckBatch(t, first.db, movedSource)
	seedMatchingRecheckReceipt(t, moved, movedRecheck, movedOld, movedClaim, false)
	repository := NewSetupManagerRepository(first.db)
	repository.SetRiverInserter(openPublicationRiver(t, first.db))
	// Exercise the legacy exact-receipt settlement and callback lock scopes.
	// Fresh matching installs use the ordinary Begin/Finish permit instead.
	if err := repository.RecordMatchingRecheckMoveCandidate(ctx, moved.guard, movedResult.Observation.RelativePath, movedResult.Observation.PayloadSHA256); err != nil {
		t.Fatal(err)
	}
	if committed, err := repository.CommitPublicationResult(ctx, moved.guard, movedResult); err != nil || !committed {
		t.Fatalf("commit independent different-path result: committed=%v error=%v", committed, err)
	}
	seedMatchingRecheckLegacySamePathResult(t, first, firstResult)
	seedMatchingRecheckLegacySamePathResult(t, second, secondResult)
	paused, release := coordinationRelease(t)
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- simulateLegacyMatchingRecheckSamePath(ctx, repository, first.guard, firstOld.RelativePath, func() (PublicationResult, error) {
			close(started)
			select {
			case <-paused:
				return firstResult, nil
			case <-ctx.Done():
				return PublicationResult{}, ctx.Err()
			}
		})
	}()
	awaitCoordinationSignal(t, started)
	if allowed, err := repository.CheckPublicationTargetReplacement(ctx, second.guard, secondOld.RelativePath); err != nil || !allowed {
		t.Fatalf("independent preflight did not overlap paused install: allowed=%v error=%v", allowed, err)
	}
	if err := simulateLegacyMatchingRecheckSamePath(ctx, repository, second.guard, secondOld.RelativePath, func() (PublicationResult, error) {
		return secondResult, nil
	}); err != nil {
		t.Fatalf("independent install did not overlap paused install: %v", err)
	}
	capture := func(_ context.Context, relative string, current TrackPublication, claim uuid.UUID) (*ObsoletePublicationOutputCleanupAdmission, error) {
		native := filepath.Join(root, filepath.FromSlash(relative))
		info, err := os.Stat(native)
		if err != nil {
			return nil, err
		}
		return &ObsoletePublicationOutputCleanupAdmission{Epoch: current.Epoch, PositionID: current.PositionID, Generation: current.Generation,
			RelativePath: relative, NamespaceClaimID: claim, NativePath: native, FileSize: info.Size(), ModifiedAt: info.ModTime()}, nil
	}
	acquire := func(context.Context, []MatchingRecheckPublicationEndpoint) (func(), error) {
		return func() {}, nil
	}
	if err := repository.FinalizeMatchingRecheckMovedOutputSet(ctx, movedRecheck, moved.guard.Epoch, acquire, capture); err != nil {
		t.Fatalf("independent batch finalization did not overlap paused install: %v", err)
	}
	var retained bool
	if err := first.db.NewRaw(`SELECT EXISTS(SELECT 1 FROM matching_local_recheck WHERE id=?)`, movedRecheck).Scan(ctx, &retained); err != nil || retained {
		t.Fatalf("batch finalization did not retire its predecessor while first move was paused: retained=%v error=%v", retained, err)
	}
	short, stop := context.WithTimeout(ctx, 3*time.Second)
	defer stop()
	if _, err := first.db.ExecContext(short, `DELETE FROM source_work_variant_identity WHERE work_id=?`, firstSource.WorkID); err != nil {
		t.Fatalf("unrelated inventory write waited for the native callback: %v", err)
	}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func seedMatchingRecheckBatch(t *testing.T, db *bun.DB, sources ...matchingLocalRecheckSnapshotSource) uuid.UUID {
	t.Helper()
	ctx := t.Context()
	recheck, applied := uuid.New(), uuid.New()
	if _, err := db.NewRaw(`INSERT INTO operation(id,kind,state,stage,input_snapshot,attempt,started_at,finished_at)
		VALUES (?,'matching_apply_v1','succeeded','succeeded','{}'::jsonb,1,now(),now())`, applied).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	snapshot := matchingLocalRecheckSnapshot{Version: 1, LocalApplyOperationID: applied, Sources: sources}
	if _, err := db.NewRaw(`INSERT INTO matching_local_recheck(id,local_apply_operation_id,state,next_recheck_at,incumbent_snapshot)
		VALUES (?,?,'publishing',now(),?::jsonb)`, recheck, applied, string(mustJSON(snapshot))).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	return recheck
}

func seedMatchingRecheckReceipt(t *testing.T, f publicationExecutionFixture, recheck uuid.UUID, old TrackPublication, claimID uuid.UUID, samePath bool) {
	t.Helper()
	var protection string
	if err := f.db.RunInTx(t.Context(), nil, func(ctx context.Context, tx bun.Tx) error {
		var release uuid.UUID
		if err := tx.NewRaw(`SELECT release_id FROM release_track WHERE id=?`, f.guard.ExpectedPositionID).Scan(ctx, &release); err != nil {
			return err
		}
		var err error
		protection, err = readMatchingRecheckProtection(ctx, tx, release, f.guard.ExpectedPositionID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	witness, err := matchingRecheckMoveWitness(old, claimID, protection)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.NewRaw(`INSERT INTO matching_local_recheck_publication(operation_id,recheck_id,output_epoch,position_id,candidate_generation,
		predecessor_position_id,predecessor_generation,predecessor_claim_id,same_path,predecessor_snapshot)
		VALUES (?,?,?,?,?,?,?,?,?,?::jsonb)`, f.guard.OperationID, recheck, old.Epoch, f.guard.ExpectedPositionID,
		f.guard.CandidateGeneration, old.PositionID, old.Generation, claimID, samePath, string(witness)).Exec(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func seedMatchingRecheckLegacySamePathResult(t *testing.T, f publicationExecutionFixture, result PublicationResult) {
	t.Helper()
	// The scalar matching candidate digest is only valid for a different-path
	// move. A legacy same-path move instead records the exact native result.
	if _, err := f.db.ExecContext(t.Context(), `UPDATE track_publication_attempt
		SET execution_start=jsonb_build_object('version',1,'inputs',frozen_inputs,'native_result',?::jsonb)
		WHERE operation_id=?`, string(mustPublicationJSON(result)), f.guard.OperationID); err != nil {
		t.Fatal(err)
	}
}

func seedPublicationArtistReview(t *testing.T, db *bun.DB, position uuid.UUID) func(bool) {
	t.Helper()
	artist := uuid.NewString()
	if _, err := db.ExecContext(t.Context(), `INSERT INTO catalog_search_schedule(release_id,code,reviewed_artist_keys)
		SELECT release_id,code,ARRAY[?] FROM release_track CROSS JOIN (VALUES ('musicbrainz'),('local')) provider(code)
		WHERE id=?`, artist, position); err != nil {
		t.Fatal(err)
	}
	return func(reset bool) {
		t.Helper()
		var ok bool
		if err := db.NewRaw(`SELECT count(*)=2 AND bool_and(reviewed_artist_keys=
			CASE WHEN code='musicbrainz' AND ? THEN ARRAY[]::text[] ELSE ARRAY[?] END)
			FROM catalog_search_schedule WHERE release_id=(SELECT release_id FROM release_track WHERE id=?)`,
			reset, artist, position).Scan(t.Context(), &ok); err != nil || !ok {
			t.Fatalf("position %s expected MusicBrainz review reset=%v, Local unchanged: %v", position, reset, err)
		}
	}
}

func TestCommitMatchingRecheckSamePathMovesCurrentPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := preparePublicationResultFixture(t)
	old, claimID, source, outcome := seedMatchingRecheckMove(t, f, "", true)
	recheck := seedMatchingRecheckBatch(t, f.db, source)
	seedMatchingRecheckReceipt(t, f, recheck, old, claimID, true)
	association := source.TrackSourceID
	position := old.PositionID
	checkOld := seedPublicationArtistReview(t, f.db, position)
	checkNew := seedPublicationArtistReview(t, f.db, f.guard.ExpectedPositionID)
	repository := NewSetupManagerRepository(f.db)
	// A changed same-path target cannot settle without a recorded candidate,
	// even when all other authority and publication observations are valid.
	digest := sha256.Sum256([]byte("unrelated same-path target"))
	unrecorded := outcome
	unrecorded.Observation.PayloadSHA256 = hex.EncodeToString(digest[:])
	unrecorded.InstalledOwnership.Identity.SHA256 = unrecorded.Observation.PayloadSHA256
	if committed, err := repository.CommitPublicationResult(ctx, f.guard, unrecorded); committed || !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("unrecorded same-path target settled: committed=%v error=%v", committed, err)
	}
	var retained bool
	if err := f.db.NewRaw(`SELECT EXISTS(SELECT 1 FROM track_publication WHERE position_id=? AND generation=?)
		AND NOT EXISTS(SELECT 1 FROM track_publication WHERE position_id=?)`, position, old.Generation,
		f.guard.ExpectedPositionID).Scan(ctx, &retained); err != nil || !retained {
		t.Fatalf("unrecorded result changed CURRENT: retained=%v error=%v", retained, err)
	}
	calls := 0
	install := func() (PublicationResult, error) {
		calls++
		return outcome, nil
	}
	if err := simulateLegacyMatchingRecheckSamePath(ctx, repository, f.guard, old.RelativePath, install); !errors.Is(err, ErrPublicationAdmissionConflict) || calls != 0 {
		t.Fatalf("unrecorded target reached legacy native callback: calls=%d err=%v", calls, err)
	}
	// Preserve legacy exact-receipt coverage for the callback's retirement
	// fencing. Fresh moves are covered by the ordinary permit tests.
	seedMatchingRecheckLegacySamePathResult(t, f, outcome)
	if _, err := f.db.NewRaw(`UPDATE track_source SET decision_method='manual', decision_origin=NULL WHERE id=?`, association).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := simulateLegacyMatchingRecheckSamePath(ctx, repository, f.guard, old.RelativePath, install); !errors.Is(err, ErrPublicationAdmissionConflict) || calls != 0 {
		t.Fatalf("manual protection reached native callback: calls=%d err=%v", calls, err)
	}
	if _, err := f.db.NewRaw(`UPDATE track_source SET decision_method='automatic', decision_origin=? WHERE id=?`, DecisionOriginLocalFallback, association).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	foreignVariant := domain.MediaVariantID(sha256.Sum256([]byte(uuid.NewString())))
	if _, err := f.db.ExecContext(ctx, `INSERT INTO media_variant(source_sha256,size_bytes,sha256_calculated_at,sha256_algorithm) VALUES (?,10,now(),'SHA-256')`, foreignVariant); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE track_source SET media_variant_id=? WHERE id=?`, foreignVariant, association); err != nil {
		t.Fatal(err)
	}
	if err := simulateLegacyMatchingRecheckSamePath(ctx, repository, f.guard, old.RelativePath, install); !errors.Is(err, ErrPublicationAdmissionConflict) || calls != 0 {
		t.Fatalf("changed predecessor variant reached native callback: calls=%d err=%v", calls, err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE track_source SET media_variant_id=? WHERE id=?`, source.MediaVariantID, association); err != nil {
		t.Fatal(err)
	}
	unblockInstall, releaseInstall := coordinationRelease(t)
	started := make(chan struct{})
	installed := make(chan error, 1)
	go func() {
		installed <- simulateLegacyMatchingRecheckSamePath(ctx, repository, f.guard, old.RelativePath, func() (PublicationResult, error) {
			close(started)
			<-unblockInstall
			return install()
		})
	}()
	awaitCoordinationSignal(t, started)
	short, stop := context.WithTimeout(ctx, 3*time.Second)
	defer stop()
	if err := f.db.RunInTx(short, nil, func(ctx context.Context, tx bun.Tx) error {
		return lockSourceFingerprintMutations(ctx, tx)
	}); err != nil {
		t.Fatalf("source writer waited for the legacy native callback: %v", err)
	}
	releaseInstall()
	if err := <-installed; err != nil || calls != 1 {
		t.Fatalf("commit matching MOVE calls=%d err=%v", calls, err)
	}
	checkOld(true)
	checkNew(true)
	var correct bool
	err := f.db.NewRaw(`SELECT
		EXISTS(SELECT 1 FROM track_publication p JOIN publication_namespace_claim c ON c.owner_position_id=p.position_id
			JOIN publication_namespace_reservation r ON r.namespace_claim_id=c.id AND r.position_id=p.position_id AND r.generation=p.generation
			WHERE p.position_id=? AND p.generation=? AND p.relative_path=? AND c.id=?)
		AND NOT EXISTS(SELECT 1 FROM track_publication WHERE position_id=?)
		AND NOT EXISTS(SELECT 1 FROM publication_namespace_reservation WHERE position_id=? AND generation=?)
		AND NOT EXISTS(SELECT 1 FROM matching_local_recheck WHERE id=?)
		AND NOT EXISTS(SELECT 1 FROM track_source WHERE id=?)
		AND NOT EXISTS(SELECT 1 FROM source_cleanup_item WHERE operation_id=?)`,
		f.guard.ExpectedPositionID, f.guard.CandidateGeneration, old.RelativePath, claimID,
		position, position, old.Generation, recheck, association, f.guard.OperationID).Scan(ctx, &correct)
	if err != nil || !correct {
		t.Fatalf("same-path move did not transfer exact ownership without cleanup: %v, %v", correct, err)
	}
}

// This models legacy receipt settlement without filesystem I/O. Actual native
// installers must acquire a durable, one-time permit before rename.
func simulateLegacyMatchingRecheckSamePath(
	ctx context.Context, repository *SetupManagerRepository, guard PublicationDeliveryGuard, relativePath string,
	result func() (PublicationResult, error),
) error {
	if err := repository.db.RunInTx(ctx, publicationStartSnapshotOptions(), func(ctx context.Context, tx bun.Tx) error {
		delivery, member, err := readMatchingRecheckMoveDelivery(ctx, tx, guard, "check legacy matching move")
		if err != nil || member == nil {
			return errors.Join(ErrPublicationAdmissionConflict, err)
		}
		if !validSHA256(matchingRecheckMoveCandidateDigest(&delivery.Attempt, member)) {
			return ErrPublicationAdmissionConflict
		}
		return validateMatchingRecheckNamespaceReplacementTx(ctx, tx, &delivery.Attempt, member, relativePath)
	}); err != nil {
		return err
	}
	proof, err := result()
	if err != nil {
		return err
	}
	committed, err := repository.CommitPublicationResult(ctx, guard, proof)
	if !committed || err != nil {
		return errors.Join(ErrPublicationAdmissionConflict, err)
	}
	return nil
}

func TestMatchingRecheckMoveCandidateRejectsExecutionChangeWhileWritingPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	fixture := preparePublicationResultFixture(t)
	old, claim, source, result := seedMatchingRecheckMove(t, fixture, t.TempDir(), false)
	seedMatchingRecheckReceipt(t, fixture, seedMatchingRecheckBatch(t, fixture.db, source), old, claim, false)
	repository := NewSetupManagerRepository(fixture.db)
	holder, pid := beginPublicationNamespaceBlocker(t, ctx, fixture.db)
	if _, err := holder.ExecContext(ctx, `SELECT operation_id FROM matching_local_recheck_publication
		WHERE operation_id=? FOR UPDATE`, fixture.guard.OperationID); err != nil {
		t.Fatal(err)
	}
	if _, err := holder.NewRaw(`UPDATE publication_execution_claim SET state='quiescent'
		WHERE operation_id=? AND application_attempt=?`, fixture.guard.OperationID, fixture.guard.ApplicationAttempt).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- repository.RecordMatchingRecheckMoveCandidate(ctx, fixture.guard, result.Observation.RelativePath, result.Observation.PayloadSHA256)
	}()
	waitForPublicationNamespaceBlocker(t, ctx, fixture.db, pid, done)
	if err := holder.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("recording a candidate after claim return: %v", err)
	}
	var persisted bool
	if err := fixture.db.NewRaw(`SELECT candidate_payload_sha256 IS NOT NULL FROM matching_local_recheck_publication WHERE operation_id=?`,
		fixture.guard.OperationID).Scan(ctx, &persisted); err != nil || persisted {
		t.Fatalf("stale execution left a candidate proof: persisted=%v err=%v", persisted, err)
	}
}

func writeMatchingRecheckOutput(t *testing.T, root, relativePath, contents string) PublicationCurrentOwnership {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(relativePath))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(contents))
	return PublicationCurrentOwnership{Version: PublicationCurrentOwnershipVersion, Identity: PublicationFileIdentity{
		SizeBytes: publicationFixtureInt64(info.Size()), MTime: publicationFixtureInt64(info.ModTime().UnixMicro()), SHA256: hex.EncodeToString(digest[:]),
	}}
}

func TestMatchingRecheckMixedReceiptsEnqueueOnLastSamePathPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	moved := preparePublicationResultFixture(t)
	same := preparePublicationResultFixtureWithDatabase(t, moved.db, "same")
	root := t.TempDir()
	movedOld, movedClaim, movedSource, _ := seedMatchingRecheckMove(t, moved, root, false)
	sameOld, sameClaim, sameSource, _ := seedMatchingRecheckMove(t, same, root, true)
	recheck := seedMatchingRecheckBatch(t, moved.db, movedSource, sameSource)
	seedMatchingRecheckReceipt(t, moved, recheck, movedOld, movedClaim, false)
	seedMatchingRecheckReceipt(t, same, recheck, sameOld, sameClaim, true)
	repository := NewSetupManagerRepository(moved.db)
	repository.SetRiverInserter(openPublicationRiver(t, moved.db))
	settle := func(tx bun.Tx, fixture publicationExecutionFixture) error {
		member, err := lockPublicationMatchingRecheckMemberTx(ctx, tx, &TrackPublicationAttempt{OperationID: fixture.guard.OperationID})
		if err != nil {
			return err
		}
		return repository.settlePublicationMatchingRecheckResultTx(ctx, tx, member)
	}
	holder, pid := beginPublicationNamespaceBlocker(t, ctx, moved.db)
	if err := settle(holder, moved); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- moved.db.RunInTx(ctx, nil, func(_ context.Context, tx bun.Tx) error {
			return settle(tx, same)
		})
	}()
	waitForPublicationNamespaceBlocker(t, ctx, moved.db, pid, done)
	if err := holder.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var jobs int
	if err := moved.db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=? AND args->>'recheck_id'=? AND args->>'output_epoch'=?`,
		MatchingRecheckMovedFinalizeJobKind, recheck.String(), same.guard.Epoch.String()).Scan(ctx, &jobs); err != nil || jobs != 1 {
		t.Fatalf("mixed receipts finalization jobs=%d err=%v", jobs, err)
	}
}

func TestFinalizeMatchingRecheckMovedOutputsPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	first := preparePublicationResultFixture(t)
	second := preparePublicationResultFixtureWithDatabase(t, first.db, "second")
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Each fixture starts with a separate release. Put the two distinct
	// sources on one album on each side before freezing the move receipts.
	secondTrack := func(left, right uuid.UUID) {
		t.Helper()
		if _, err := first.db.ExecContext(ctx, `UPDATE release_track SET position=1,
			release_id=(SELECT release_id FROM release_track WHERE id=?) WHERE id=?`, left, right); err != nil {
			t.Fatal(err)
		}
	}
	secondTrack(first.guard.ExpectedPositionID, second.guard.ExpectedPositionID)
	firstOld, firstClaim, firstSource, firstResult := seedMatchingRecheckMove(t, first, root, false)
	secondOld, secondClaim, secondSource, secondResult := seedMatchingRecheckMove(t, second, root, false)
	secondTrack(firstOld.PositionID, secondOld.PositionID)
	recheck := seedMatchingRecheckBatch(t, first.db, firstSource, secondSource)
	seedMatchingRecheckReceipt(t, first, recheck, firstOld, firstClaim, false)
	seedMatchingRecheckReceipt(t, second, recheck, secondOld, secondClaim, false)
	repository := NewSetupManagerRepository(first.db)
	repository.SetRiverInserter(openPublicationRiver(t, first.db))
	// Exercise legacy exact-receipt settlement feeding the batch finalizer;
	// this is not a fresh native install or a permit admission test.
	settleLegacy := func(f publicationExecutionFixture, result PublicationResult) {
		t.Helper()
		if err := repository.RecordMatchingRecheckMoveCandidate(ctx, f.guard, result.Observation.RelativePath, result.Observation.PayloadSHA256); err != nil {
			t.Fatal(err)
		}
		if committed, err := repository.CommitPublicationResult(ctx, f.guard, result); err != nil || !committed {
			t.Fatalf("commit moved result: %v, %v", committed, err)
		}
	}
	settleLegacy(first, firstResult)
	firstReceipt := requirePublicationResultReceipt(t, first.db, first.guard)
	var jobs int
	countFinalizeJobs := func() int {
		t.Helper()
		if err := first.db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=? AND args->>'recheck_id'=? AND args->>'output_epoch'=?`,
			MatchingRecheckMovedFinalizeJobKind, recheck.String(), first.guard.Epoch.String()).Scan(ctx, &jobs); err != nil {
			t.Fatal(err)
		}
		return jobs
	}
	if countFinalizeJobs() != 0 {
		t.Fatal("partial receipt set enqueued finalization")
	}
	for _, id := range []uuid.UUID{firstOld.PositionID, first.guard.ExpectedPositionID} {
		if used, err := matchingRecheckPublicationUsesPosition(ctx, first.db, firstOld.Epoch, id); err != nil || !used {
			t.Fatalf("unsettled move endpoint %s is not protected: %v, %v", id, used, err)
		}
	}
	if blocked, err := libraryDeletionPositionBlocked(ctx, first.db, first.guard.ExpectedPositionID, firstOld.Epoch, first.guard.CandidateGeneration); err != nil || !blocked {
		t.Fatalf("unsettled destination is deletable: %v, %v", blocked, err)
	}
	var captures int
	var endpoints []MatchingRecheckPublicationEndpoint
	acquire := func(_ context.Context, lockScope []MatchingRecheckPublicationEndpoint) (func(), error) {
		endpoints = lockScope
		return func() {}, nil
	}
	capture := func(_ context.Context, relative string, current TrackPublication, claim uuid.UUID) (*ObsoletePublicationOutputCleanupAdmission, error) {
		captures++
		native := filepath.Join(root, filepath.FromSlash(relative))
		info, err := os.Stat(native)
		if err != nil {
			return nil, err
		}
		var ownership PublicationCurrentOwnership
		if err := decodeStrictJSON(current.Ownership, &ownership); err != nil {
			return nil, err
		}
		if ownership.Identity.SizeBytes == nil || *ownership.Identity.SizeBytes != info.Size() ||
			ownership.Identity.MTime == nil || *ownership.Identity.MTime != info.ModTime().UnixMicro() {
			return nil, errors.New("output identity changed")
		}
		return &ObsoletePublicationOutputCleanupAdmission{Epoch: current.Epoch, PositionID: current.PositionID, Generation: current.Generation,
			RelativePath: relative, NamespaceClaimID: claim, NativePath: native, FileSize: info.Size(), ModifiedAt: info.ModTime()}, nil
	}
	finalize := func() {
		t.Helper()
		if err := repository.FinalizeMatchingRecheckMovedOutputSet(ctx, recheck, first.guard.Epoch, acquire, capture); err != nil {
			t.Fatal(err)
		}
	}
	finalize()
	if captures != 0 || len(endpoints) != 0 {
		t.Fatal("partial success reached native proof")
	}
	if err := repository.RecoverMissingMatchingRecheckMovedFinalizeDeliveries(ctx); err != nil || countFinalizeJobs() != 0 {
		t.Fatalf("recovery enqueued partial receipt set: %v", err)
	}
	if err := repository.RecordMatchingRecheckMoveCandidate(ctx, second.guard, secondResult.Observation.RelativePath, secondResult.Observation.PayloadSHA256); err != nil {
		t.Fatal(err)
	}
	failing := &sourceRepublishFailAfterRiverInsert{RiverInserter: openPublicationRiver(t, first.db)}
	checkOld := seedPublicationArtistReview(t, first.db, firstOld.PositionID)
	checkNew := seedPublicationArtistReview(t, first.db, second.guard.ExpectedPositionID)
	repository.SetRiverInserter(failing)
	if committed, err := repository.CommitPublicationResult(ctx, second.guard, secondResult); err == nil || committed {
		t.Fatalf("failed enqueue committed receipt: committed=%v err=%v", committed, err)
	}
	checkNew(false)
	var receiptCommitted bool
	if err := first.db.NewRaw(`SELECT committed_at IS NOT NULL FROM matching_local_recheck_publication WHERE operation_id=?`, second.guard.OperationID).Scan(ctx, &receiptCommitted); err != nil || receiptCommitted || countFinalizeJobs() != 0 {
		t.Fatalf("failed enqueue did not roll back receipt and job: committed=%v err=%v", receiptCommitted, err)
	}
	// Restart after only the first result survived. Redelivery of that
	// result must not replace the first generation or finish the album.
	repository = NewSetupManagerRepository(first.db)
	repository.SetRiverInserter(openPublicationRiver(t, first.db))
	if committed, err := repository.CommitPublicationResult(ctx, first.guard, firstResult); err != nil || committed {
		t.Fatalf("replayed first position: committed=%v err=%v", committed, err)
	}
	if !requirePublicationResultReceipt(t, first.db, first.guard).Equal(firstReceipt) || countFinalizeJobs() != 0 {
		t.Fatal("replaying the first position changed its receipt or finalized an incomplete album")
	}
	settleLegacy(second, secondResult)
	checkNew(true)
	checkOld(false)
	if countFinalizeJobs() != 1 {
		t.Fatal("complete receipt set did not enqueue exact finalization")
	}
	if err := repository.FinalizeMatchingRecheckMovedOutputSet(ctx, recheck, uuid.New(), acquire, capture); err != nil || captures != 0 || len(endpoints) != 0 {
		t.Fatalf("stale epoch reached native proof: captures=%d err=%v", captures, err)
	}
	if _, err := first.db.NewRaw(`DELETE FROM river_job WHERE kind=? AND args->>'recheck_id'=?`,
		MatchingRecheckMovedFinalizeJobKind, recheck.String()).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	recovered := make(chan error, 2)
	for range cap(recovered) {
		go func() { recovered <- repository.RecoverMissingMatchingRecheckMovedFinalizeDeliveries(ctx) }()
	}
	for range cap(recovered) {
		if err := <-recovered; err != nil {
			t.Fatal(err)
		}
	}
	if countFinalizeJobs() != 1 {
		t.Fatal("concurrent recovery did not restore exactly one missing delivery")
	}
	if _, err := first.db.NewRaw(`UPDATE river_job SET state='completed', finalized_at=now() WHERE kind=? AND args->>'recheck_id'=?`,
		MatchingRecheckMovedFinalizeJobKind, recheck.String()).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := repository.RecoverMissingMatchingRecheckMovedFinalizeDeliveries(ctx); err != nil || countFinalizeJobs() != 2 {
		t.Fatalf("terminal job suppressed recovery: %v", err)
	}
	secondTarget := filepath.Join(root, filepath.FromSlash(secondResult.Observation.RelativePath))
	if err := os.Rename(secondTarget, secondTarget+".hidden"); err != nil {
		t.Fatal(err)
	}
	if err := repository.FinalizeMatchingRecheckMovedOutputSet(ctx, recheck, first.guard.Epoch, acquire, capture); !errors.Is(err, ErrMatchingRecheckMovedOutputPending) {
		t.Fatalf("missing destination: got %v, want pending", err)
	}
	var predecessors int
	if err := first.db.NewRaw(`SELECT count(*) FROM track_publication WHERE position_id IN (?,?)`, firstOld.PositionID, secondOld.PositionID).Scan(ctx, &predecessors); err != nil || predecessors != 2 {
		t.Fatalf("missing destination retired predecessor: count=%d err=%v", predecessors, err)
	}
	if err := os.Rename(secondTarget+".hidden", secondTarget); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(secondTarget)
	if err != nil {
		t.Fatal(err)
	}
	mtime := info.ModTime().Add(time.Second)
	if err := os.Chtimes(secondTarget, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	if err := repository.FinalizeMatchingRecheckMovedOutputSet(ctx, recheck, first.guard.Epoch, acquire, capture); !errors.Is(err, ErrMatchingRecheckMovedOutputPending) {
		t.Fatalf("changed destination mtime: got %v, want pending", err)
	}
	if err := os.Chtimes(secondTarget, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	// A changed complete set must invalidate the plan even when none of the
	// moved receipts changed and the new receipt needs no native cleanup.
	same := preparePublicationResultFixtureWithDatabase(t, first.db, "drift-same")
	sameOld, sameClaim, _, _ := seedMatchingRecheckMove(t, same, root, true)
	drift := func(ctx context.Context, relative string, current TrackPublication, claim uuid.UUID) (*ObsoletePublicationOutputCleanupAdmission, error) {
		if current.PositionID == firstOld.PositionID {
			seedMatchingRecheckReceipt(t, same, recheck, sameOld, sameClaim, true)
			if _, err := first.db.NewRaw(`UPDATE matching_local_recheck_publication SET committed_at=now()
				WHERE operation_id=?`, same.guard.OperationID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
		}
		return capture(ctx, relative, current, claim)
	}
	if err := repository.FinalizeMatchingRecheckMovedOutputSet(ctx, recheck, first.guard.Epoch, acquire, drift); !errors.Is(err, ErrMatchingRecheckMovedOutputPending) {
		t.Fatalf("changed receipt: got %v, want pending", err)
	}
	if _, err := first.db.NewRaw(`DELETE FROM matching_local_recheck_publication WHERE operation_id=?`, same.guard.OperationID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	t.Run("pending install on committed destination", func(t *testing.T) {
		writer := newPublicationExecutionFixtureWithDatabase(t, first.db, "finalize-custody")
		destination := firstResult.Observation.RelativePath
		release, want := seedDestructiveConsumerPermit(t, first.db, writer.guard, true, publicationInstallScope{
			Target: publicationInstallEndpoint{PositionID: writer.guard.ExpectedPositionID, CanonicalKey: destination, RelativePath: destination},
		})
		defer release()
		if err := repository.FinalizeMatchingRecheckMovedOutputSet(ctx, recheck, first.guard.Epoch, acquire, capture); !errors.Is(err, ErrMatchingRecheckMovedOutputPending) || !errors.Is(err, want) {
			t.Fatalf("finalize with destination custody: %v", err)
		}
		var retained bool
		if err := first.db.NewRaw(`SELECT EXISTS(SELECT 1 FROM track_publication WHERE position_id=?)
			AND NOT EXISTS(SELECT 1 FROM obsolete_publication_output_cleanup WHERE namespace_claim_id=?)`,
			firstOld.PositionID, firstClaim).Scan(ctx, &retained); err != nil || !retained {
			t.Fatalf("custody did not keep predecessor and defer cleanup: retained=%t err=%v", retained, err)
		}
	})
	t.Run("manual association changes while retirement waits", func(t *testing.T) {
		holder, pid := beginPublicationNamespaceBlocker(t, ctx, first.db)
		if _, err := holder.ExecContext(ctx, `UPDATE track_source SET decision_method='manual',decision_origin=NULL WHERE id=?`,
			firstSource.TrackSourceID); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			done <- repository.FinalizeMatchingRecheckMovedOutputSet(ctx, recheck, first.guard.Epoch, acquire, capture)
		}()
		waitForPublicationNamespaceBlocker(t, ctx, first.db, pid, done)
		if err := holder.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; !errors.Is(err, ErrMatchingRecheckMovedOutputPending) {
			t.Fatalf("retirement with newly committed manual protection: %v", err)
		}
		var retained bool
		if err := first.db.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM track_source WHERE id=? AND decision_method='manual'
		) AND EXISTS (
			SELECT 1 FROM track_publication WHERE position_id=? AND generation=?
		) AND NOT EXISTS (
			SELECT 1 FROM obsolete_publication_output_cleanup WHERE namespace_claim_id=?
		)`, firstSource.TrackSourceID, firstOld.PositionID, firstOld.Generation, firstClaim).
			Scan(ctx, &retained); err != nil || !retained {
			t.Fatalf("stale retirement changed predecessor authority: retained=%v err=%v", retained, err)
		}
		if _, err := first.db.ExecContext(ctx, `UPDATE track_source SET decision_method='automatic',decision_origin=? WHERE id=?`,
			DecisionOriginLocalFallback, firstSource.TrackSourceID); err != nil {
			t.Fatal(err)
		}
	})
	captures = 0
	finalize()
	if len(endpoints) != 4 {
		t.Fatalf("finalization did not fence the full receipt set: %+v", endpoints)
	}
	checkOld(true)
	var settled bool
	err = first.db.NewRaw(`SELECT NOT EXISTS(SELECT 1 FROM matching_local_recheck WHERE id=?)
		AND NOT EXISTS(SELECT 1 FROM track_publication WHERE position_id IN (?,?))
		AND NOT EXISTS(SELECT 1 FROM track_source WHERE id=?)
		AND EXISTS(SELECT 1 FROM track_publication WHERE position_id=? AND generation=? AND source_sha256=? AND source_probe_result_id=?)
		AND EXISTS(SELECT 1 FROM track_publication WHERE position_id=? AND generation=? AND source_sha256=? AND source_probe_result_id=?)
		AND EXISTS(SELECT 1 FROM obsolete_publication_output_cleanup c JOIN operation o ON o.id=c.operation_id
			JOIN river_job job ON job.id=o.river_job_id WHERE c.namespace_claim_id=? AND c.position_id=? AND c.generation=?)`,
		recheck, firstOld.PositionID, secondOld.PositionID, firstSource.TrackSourceID,
		first.guard.ExpectedPositionID, first.guard.CandidateGeneration, firstOld.SourceSHA256, *firstOld.SourceProbeResultID,
		second.guard.ExpectedPositionID, second.guard.CandidateGeneration, secondOld.SourceSHA256, *secondOld.SourceProbeResultID,
		firstClaim, firstOld.PositionID, firstOld.Generation).Scan(ctx, &settled)
	if err != nil || !settled || captures != 4 {
		t.Fatalf("settle complete move with old/new output proofs: settled=%v captures=%d err=%v", settled, captures, err)
	}
	if used, err := matchingRecheckPublicationUsesPosition(ctx, first.db, firstOld.Epoch, first.guard.ExpectedPositionID); err != nil || used {
		t.Fatalf("settled destination protection was not released: %v, %v", used, err)
	}

	t.Run("abandon partial result with pruned delivery", func(t *testing.T) {
		done := preparePublicationResultFixtureWithDatabase(t, first.db, "partial-done")
		failed := preparePublicationResultFixtureWithDatabase(t, first.db, "partial-failed")
		doneOld, doneClaim, doneSource, doneResult := seedMatchingRecheckMove(t, done, root, false)
		failedOld, failedClaim, failedSource, failedResult := seedMatchingRecheckMove(t, failed, root, false)
		batch := seedMatchingRecheckBatch(t, first.db, doneSource, failedSource)
		seedMatchingRecheckReceipt(t, done, batch, doneOld, doneClaim, false)
		seedMatchingRecheckReceipt(t, failed, batch, failedOld, failedClaim, false)
		if err := NewSettingsRepository(first.db).Set(ctx, "output_directory", root); err != nil {
			t.Fatal(err)
		}
		exec := func(sql string, args ...any) {
			t.Helper()
			if _, err := first.db.NewRaw(sql, args...).Exec(ctx); err != nil {
				t.Fatal(err)
			}
		}
		exec(`UPDATE operation SET state='failed',stage='failed',safe_error='delivery failed',finished_at=now() WHERE id=?`, failed.guard.OperationID)
		exec(`UPDATE publication_execution_claim SET state='quiescent' WHERE operation_id=?`, failed.guard.OperationID)
		exec(`UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, failed.guard.RiverJobID)
		exec(`DELETE FROM river_job WHERE id=?`, failed.guard.RiverJobID)
		if _, err := repository.PreviewMatchingRecheckAbandonment(ctx, failed.guard.OperationID); !errors.Is(err, ErrPublicationAdmissionConflict) {
			t.Fatalf("abandonment without a committed replacement: %v", err)
		}
		settleLegacy(done, doneResult)
		if err := os.Remove(filepath.Join(root, filepath.FromSlash(failedResult.Observation.RelativePath))); err != nil {
			t.Fatal(err)
		}
		holder, err := first.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = holder.Rollback() }()
		if _, err := holder.ExecContext(ctx, `SELECT id FROM release_track WHERE id=? FOR UPDATE`, failed.guard.ExpectedPositionID); err != nil {
			t.Fatal(err)
		}
		if _, err := holder.ExecContext(ctx, `SELECT operation_id FROM track_publication_attempt WHERE operation_id=? FOR UPDATE`, failed.guard.OperationID); err != nil {
			t.Fatal(err)
		}
		previewCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		preview, err := repository.PreviewMatchingRecheckAbandonment(previewCtx, failed.guard.OperationID)
		if err != nil || len(preview.Positions) != 2 {
			t.Fatalf("preview did not use a nonlocking snapshot: %+v, %v", preview, err)
		}
		if err := holder.Rollback(); err != nil {
			t.Fatal(err)
		}
		verify := func(ctx context.Context, output string, pred []MatchingRecheckAbandonmentPredecessor) error {
			if output != root || len(pred) != 1 || pred[0].Current.PositionID != failedOld.PositionID ||
				pred[0].AbsentTargetPath != failedResult.Observation.RelativePath {
				return errors.New("unexpected abandonment proof scope")
			}
			if _, err := os.Lstat(filepath.Join(output, filepath.FromSlash(pred[0].AbsentTargetPath))); !errors.Is(err, os.ErrNotExist) {
				return errors.New("abandoned destination is not absent")
			}
			_, err := capture(ctx, pred[0].Current.RelativePath, pred[0].Current, pred[0].NamespaceClaimID)
			return err
		}
		if err := repository.AbandonMatchingRecheckPublications(ctx, failed.guard.OperationID, strings.Repeat("0", 64), acquire, verify); !errors.Is(err, ErrPublicationAdmissionConflict) {
			t.Fatalf("changed abandonment revision: %v", err)
		}
		err = repository.AbandonMatchingRecheckPublications(ctx, failed.guard.OperationID, preview.Revision, acquire,
			func(ctx context.Context, output string, pred []MatchingRecheckAbandonmentPredecessor) error {
				if err := verify(ctx, output, pred); err != nil {
					return err
				}
				_, err := first.db.ExecContext(ctx, `UPDATE operation SET safe_error='new terminal evidence' WHERE id=?`, failed.guard.OperationID)
				return err
			})
		if !errors.Is(err, ErrPublicationAdmissionConflict) {
			t.Fatalf("abandonment accepted an operation changed during proof: %v", err)
		}
		preview, err = repository.PreviewMatchingRecheckAbandonment(ctx, failed.guard.OperationID)
		if err != nil {
			t.Fatal(err)
		}
		var want error
		var release func()
		claimCustody := func(ctx context.Context, lockScope []MatchingRecheckPublicationEndpoint) (func(), error) {
			release, want = seedDestructiveConsumerPermit(t, first.db, failed.guard, true, publicationInstallScope{
				Target: publicationInstallEndpoint{
					PositionID: failed.guard.ExpectedPositionID, CanonicalKey: failedResult.Observation.RelativePath,
					RelativePath: failedResult.Observation.RelativePath,
				},
			})
			return acquire(ctx, lockScope)
		}
		err = repository.AbandonMatchingRecheckPublications(ctx, failed.guard.OperationID, preview.Revision, claimCustody,
			func(context.Context, string, []MatchingRecheckAbandonmentPredecessor) error {
				t.Error("abandonment verified native output despite newly acquired custody")
				return nil
			})
		if want == nil || !errors.Is(err, want) {
			t.Fatalf("abandonment with newly acquired prepared custody: %v", err)
		}
		release()
		if err := repository.AbandonMatchingRecheckPublications(ctx, failed.guard.OperationID, preview.Revision, acquire, verify); err != nil {
			t.Fatal(err)
		}
		if len(endpoints) != 4 {
			t.Fatalf("abandonment did not fence committed and unfinished members: %+v", endpoints)
		}
		var closed bool
		if err := first.db.NewRaw(`SELECT NOT EXISTS(SELECT 1 FROM matching_local_recheck WHERE id=?)
			AND NOT EXISTS(SELECT 1 FROM operation WHERE id=?)
			AND NOT EXISTS(SELECT 1 FROM publication_namespace_claim WHERE owner_position_id=?)
			AND EXISTS(SELECT 1 FROM track_publication WHERE position_id=? AND generation=?)
			AND EXISTS(SELECT 1 FROM track_publication WHERE position_id=? AND generation=?)`,
			batch, failed.guard.OperationID, failed.guard.ExpectedPositionID,
			done.guard.ExpectedPositionID, done.guard.CandidateGeneration,
			failedOld.PositionID, failedOld.Generation).Scan(ctx, &closed); err != nil || !closed {
			t.Fatalf("partial abandonment did not preserve committed and untouched CURRENT: %v, %v", closed, err)
		}
	})
}
