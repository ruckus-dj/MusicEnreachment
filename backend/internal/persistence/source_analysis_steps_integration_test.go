//go:build integration

package persistence_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestSourceAnalysisApplyCacheAndRetryLifecycleWithPostgreSQL(t *testing.T) {
	t.Parallel()
	database := testpostgres.OpenMigratedWithRiver(t)
	t.Run("apply_and_promotion", func(t *testing.T) { runSourceAnalysisStepAppliesAndPromotion(t, database) })
	t.Run("probe_cache_sha_first", func(t *testing.T) { runSourceProbeCacheRegistersWhenSHACompletesFirst(t, database) })
	t.Run("fingerprint_selection_cleanup", func(t *testing.T) { runSourceFingerprintSelectionCleanupAfterReruns(t, database) })
	t.Run("failed_retry_retains_selection", func(t *testing.T) { runFailedAnalysisStepRetryRetainsPriorSelection(t, database) })
	t.Run("successful_probe_retry_clears_error", func(t *testing.T) { runSuccessfulProbeRetryClearsPriorProbeFailure(t, database) })
	t.Run("fingerprint_promotion_and_digestless_rerun", func(t *testing.T) { runFingerprintPromotionAndDigestlessRerunSerializeAcrossRoots(t, database) })
	t.Run("concurrent_sha_apply_canonical_variant", func(t *testing.T) { runConcurrentSourceSHA256ApplyUsesOneCanonicalVariant(t, database) })
	t.Run("conflicting_size", func(t *testing.T) {
		ctx := t.Context()
		f := normalizedWorkOperationWithDatabase(t, database, canonicalAnalysisRootPath(t, "size-conflict"), true, []persistence.SourceAnalysisStepInput{{Step: persistence.SourceStepSHA256, State: "pending"}})
		op := f.batchOperation(t)
		admitAndRunNormalizedAnalysis(t, ctx, database, f.repository, f.client, op)
		claim := persistence.SourceStepClaim{WorkID: f.work.ID, OperationID: op.ID, OperationAttempt: op.Attempt, JobID: *op.RiverJobID, Step: persistence.SourceStepSHA256}
		attempt, err := f.repository.ClaimSourceAnalysisStep(ctx, claim)
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256([]byte("size conflict"))
		if _, err := database.ExecContext(ctx, `INSERT INTO media_variant(size_bytes,source_sha256,sha256_calculated_at,sha256_algorithm,sha256_applied_operation_id)
 VALUES(512,?,now(),'sha256',?)`, digest[:], op.ID); err != nil {
			t.Fatal(err)
		}
		_, err = f.repository.ApplySourceSHA256(ctx, persistence.SourceSHA256Apply{WorkID: f.work.ID, OperationID: op.ID, OperationAttempt: op.Attempt, JobID: claim.JobID, StepAttempt: attempt, SHA256: digest[:], CalculatedAt: time.Now().UTC(), Algorithm: "sha256"})
		if err == nil || !strings.Contains(err.Error(), "conflicting size") {
			t.Fatalf("size conflict: %v", err)
		}
		var state, diagnostic string
		var intact bool
		if err := database.NewRaw(`SELECT s.state,coalesce(s.safe_error,''),s.success_sha_variant_id IS NULL AND l.media_variant_id IS NULL
 AND EXISTS(SELECT 1 FROM media_variant WHERE source_sha256=? AND size_bytes=512)
 FROM source_analysis_step s CROSS JOIN source_location l WHERE s.work_id=? AND s.step='sha256' AND l.id=?`, digest[:], f.work.ID, f.location.ID).Scan(ctx, &state, &diagnostic, &intact); err != nil {
			t.Fatal(err)
		}
		if state != "failed" || !strings.Contains(diagnostic, "conflicting size") || !intact {
			t.Fatalf("size conflict: state=%s diagnostic=%q original intact and unlinked=%v", state, diagnostic, intact)
		}
	})
	t.Run("held_digest_does_not_block_another_file", func(t *testing.T) { runHeldDigestDoesNotBlockAnotherFile(t, database) })
}

func runSourceAnalysisStepAppliesAndPromotion(t *testing.T, database *bun.DB) {
	ctx := context.Background()
	repository := persistence.NewSourceInventoryRepository(database)
	client := openScanEnqueueRiver(t, database)
	root := createInventoryRoot(t, ctx, repository, canonicalAnalysisRootPath(t, "step-apply"))
	location := insertAnalysisLocation(t, ctx, database, root.ID, "album/track.flac", 4096, probeMtime())
	establishInventory(t, ctx, database, root)
	work := normalizedWork(t, ctx, repository, root, location,
		persistence.SourceAnalysisStepInput{Step: persistence.SourceStepSHA256, State: "pending"},
		persistence.SourceAnalysisStepInput{Step: persistence.SourceStepProbe, State: "pending"},
		persistence.SourceAnalysisStepInput{Step: persistence.SourceStepFingerprint, State: "pending"},
	)
	probeTool := insertVerifiedAnalysisTool(t, ctx, database, "ffmpeg", "ffprobe", "7.1.2", "ffprobe version 7.1.2")
	fingerprintTool := insertVerifiedAnalysisTool(t, ctx, database, "fpcalc", "fpcalc", "1.5.1", "fpcalc version 1.5.1")
	tools := []persistence.SourceAnalysisToolSelection{probeTool, fingerprintTool}
	fixture := newAnalysisStepFixture(t, ctx, database, repository, client, root, location, work, persistence.SourceAnalysisModeBatch, nil, nil, false, tools)
	operation := fixture.operation
	jobID := *operation.RiverJobID

	if _, err := database.ExecContext(ctx, `INSERT INTO source_analysis_work_execution(work_id,operation_id,operation_attempt,job_id,processing_mode)
 VALUES (?,?,?,?,'in_place') ON CONFLICT DO NOTHING`, work.ID, operation.ID, operation.Attempt, jobID); err != nil {
		t.Fatal(err)
	}
	shaAttempt := fixture.claim(persistence.SourceStepSHA256)
	digest := make([]byte, 32)
	digest[0] = 0x7a
	shaApply := persistence.SourceSHA256Apply{
		WorkID: work.ID, OperationID: operation.ID, OperationAttempt: operation.Attempt,
		JobID: jobID, StepAttempt: shaAttempt, SHA256: digest,
		CalculatedAt: time.Now().UTC().Truncate(time.Microsecond), Algorithm: "SHA-256",
	}
	probeAttempt := fixture.claim(persistence.SourceStepProbe)
	probe := persistence.SourceProbeApply{
		WorkID: work.ID, OperationID: operation.ID, OperationAttempt: operation.Attempt,
		JobID: jobID, StepAttempt: probeAttempt, SizeBytes: location.SizeBytes,
		AnalysisPolicy: persistence.SourceAnalysisPolicyVersion, FFProbeVersion: "7.1.2",
		FFProbeJSON:  json.RawMessage(`{"format":{"format_name":"flac"}}`),
		ObservedTags: json.RawMessage(`{"ARTIST":["fixture"]}`), InspectedAt: time.Now().UTC().Truncate(time.Microsecond), AudioStreamCount: 1,
	}
	if _, err := repository.ApplySourceProbe(ctx, probe); !errors.Is(err, persistence.ErrSourceAnalysisStale) {
		t.Fatalf("probe before SHA: %v", err)
	}
	canonical, err := repository.ApplySourceSHA256(ctx, shaApply)
	if err != nil {
		t.Fatalf("apply SHA-256: %v", err)
	}
	probeResult, err := repository.ApplySourceProbe(ctx, probe)
	if err != nil {
		t.Fatalf("apply probe: %v", err)
	}
	var probeStatus string
	if err := database.NewRaw(`SELECT probe_status FROM source_location WHERE id=?`, location.ID).Scan(ctx, &probeStatus); err != nil || probeStatus != "audio" {
		t.Fatalf("location probe status = %q, %v; want audio", probeStatus, err)
	}
	if duplicate, err := repository.ApplySourceProbe(ctx, probe); err != nil || duplicate.ID != probeResult.ID {
		t.Fatalf("idempotent probe apply = %v, %v; want result %s", duplicate, err, probeResult.ID)
	}
	grouping := persistence.NewIncomingGroupingRepository(database)
	beforeRepair, err := grouping.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.NewRaw(`UPDATE source_location SET probe_status='no_audio' WHERE id=?`, location.ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ApplySourceProbe(ctx, probe); err != nil {
		t.Fatalf("repair probe status by replay: %v", err)
	}
	if afterRepair, err := grouping.State(ctx); err != nil || !afterRepair.NeedsRefresh || afterRepair.Revision != beforeRepair.Revision+1 {
		t.Fatalf("grouping after probe status repair = %+v, %v; want dirty revision %d", afterRepair, err, beforeRepair.Revision+1)
	}
	changedProbe := probe
	changedProbe.FFProbeVersion = "different"
	if _, err := repository.ApplySourceProbe(ctx, changedProbe); !errors.Is(err, persistence.ErrSourceAnalysisStale) {
		t.Fatalf("same-fence probe with changed result = %v, want stale refusal", err)
	}
	var lookupDigest [sha256.Size]byte
	copy(lookupDigest[:], digest)
	cachedProbe, found, err := repository.LookupSourceProbe(ctx, lookupDigest, probe.FFProbeVersion, probe.AnalysisPolicy)
	if err != nil || !found || cachedProbe.ID != probeResult.ID {
		t.Fatalf("probe cache after SHA promotion = %+v, %v, %v; want original selected result %s", cachedProbe, found, err, probeResult.ID)
	}
	if duplicate, err := repository.ApplySourceSHA256(ctx, shaApply); err != nil || duplicate.ID != canonical.ID {
		t.Fatalf("idempotent SHA apply = %v, %v; want canonical %s", duplicate, err, canonical.ID)
	}
	wrongDigest := shaApply
	wrongDigest.SHA256 = append([]byte(nil), digest...)
	wrongDigest.SHA256[0]++
	if _, err := repository.ApplySourceSHA256(ctx, wrongDigest); !errors.Is(err, persistence.ErrSourceAnalysisStale) {
		t.Fatalf("same-fence SHA apply with changed digest = %v, want stale refusal", err)
	}
	locationAfterHash, err := repository.GetSourceLocation(ctx, root.ID, location.ID)
	if err != nil || locationAfterHash.MediaVariantID == nil || *locationAfterHash.MediaVariantID != canonical.ID {
		t.Fatalf("location after hash promotion = %+v, %v; want canonical variant %s", locationAfterHash, err, canonical.ID)
	}
	storedProbe, err := repository.GetMediaProbeResult(ctx, probeResult.ID)
	if err != nil || string(storedProbe.SourceSHA256) != string(lookupDigest[:]) ||
		storedProbe.FFProbeVersion == nil || *storedProbe.FFProbeVersion != probe.FFProbeVersion ||
		storedProbe.AppliedOperationID == nil || *storedProbe.AppliedOperationID != operation.ID {
		t.Fatalf("selected probe provenance = %+v, %v", storedProbe, err)
	}
	// A digest has one stable current row. A successful calculation promotes its
	// contents in place while every step continues to reference that identity.
	winner := &persistence.SourceFingerprintResult{
		ID: uuid.New(), FPCalcVersion: "1.5.1", VersionBanner: "fpcalc 1.5.1",
		AlgorithmNamespace: "chromaprint", AlgorithmID: 1, Fingerprint: "111,222",
		ReportedDuration: 12.5, CalculatedAt: time.Now().UTC().Truncate(time.Microsecond),
		AppliedOperationID: uuid.New(), ParserContractVersion: 1, SourceSHA256: digest,
	}
	if _, err := database.NewInsert().Model(winner).Exec(ctx); err != nil {
		t.Fatalf("insert existing fingerprint cache winner: %v", err)
	}
	fingerprintAttempt := fixture.claim(persistence.SourceStepFingerprint)
	computed := persistence.SourceFingerprintResult{
		ID: uuid.New(), FPCalcVersion: winner.FPCalcVersion, VersionBanner: winner.VersionBanner,
		AlgorithmNamespace: winner.AlgorithmNamespace, AlgorithmID: winner.AlgorithmID,
		Fingerprint: "333,444", ReportedDuration: 12.5,
		CalculatedAt: winner.CalculatedAt.Add(time.Second), ParserContractVersion: 1,
	}
	fingerprintApply := persistence.SourceFingerprintApply{WorkID: work.ID, OperationID: operation.ID, OperationAttempt: operation.Attempt, JobID: jobID, StepAttempt: fingerprintAttempt, Result: computed}
	selected, err := repository.ApplySourceFingerprint(ctx, fingerprintApply)
	if err != nil || selected.ID != winner.ID || selected.Fingerprint != computed.Fingerprint {
		t.Fatalf("apply fingerprint = %+v, %v; selected result should be the promoted stable identity", selected, err)
	}
	if duplicate, err := repository.ApplySourceFingerprint(ctx, fingerprintApply); err != nil || duplicate.ID != selected.ID {
		t.Fatalf("idempotent fingerprint apply = %+v, %v", duplicate, err)
	}
	var cacheResult uuid.UUID
	if err := database.NewRaw(`SELECT id FROM media_fingerprint_result WHERE source_sha256=?`, digest).Scan(ctx, &cacheResult); err != nil || cacheResult != winner.ID {
		t.Fatalf("current fingerprint identity = %s, %v; stable ID %s was replaced", cacheResult, err, winner.ID)
	}
	if err := repository.SettleNormalizedSourceAnalysisOperation(ctx, operation.ID, "succeeded", "fingerprint", ""); err != nil {
		t.Fatalf("finish initial normalized operation: %v", err)
	}
	cutoff := time.Now().Add(time.Hour)
	if _, err := database.ExecContext(ctx, `UPDATE river_job SET state='running', attempted_at=now() WHERE id=?`, jobID); err != nil {
		t.Fatal(err)
	}
	// Force fresh sessions for history cleanup without closing the parent pool shared by later subtests.
	stats := database.Stats()
	if stats.InUse != 0 {
		t.Fatalf("cannot rotate analysis connections: %d still in use", stats.InUse)
	}
	database.SetMaxIdleConns(0)
	database.SetMaxIdleConns(stats.MaxOpenConnections / 2)
	history := persistence.NewSetupManagerRepository(database)
	client = openScanEnqueueRiver(t, database)
	if err := history.DeleteSucceededBefore(ctx, cutoff); err != nil {
		t.Fatal(err)
	}
	var live bool
	if err := database.NewRaw(`SELECT EXISTS (SELECT FROM source_analysis_work_execution e
		JOIN operation o ON o.id=e.operation_id AND o.attempt=e.operation_attempt
		WHERE e.operation_id=? AND e.operation_attempt=? AND e.work_id=? AND e.job_id=?)`,
		operation.ID, operation.Attempt, work.ID, jobID).Scan(ctx, &live); err != nil || !live {
		t.Fatalf("lost running analysis delivery after settlement: %v", err)
	}
	if _, err := database.ExecContext(ctx, `UPDATE river_job SET state='completed', finalized_at=now() WHERE id=?`, jobID); err != nil {
		t.Fatal(err)
	}
	if err := history.DeleteSucceededBefore(ctx, cutoff); err != nil {
		t.Fatal(err)
	}
	var retired bool
	if err := database.NewRaw(`SELECT NOT EXISTS(SELECT 1 FROM operation WHERE id=?)
        AND NOT EXISTS(SELECT 1 FROM source_analysis_work_execution WHERE operation_id=? AND work_id=?)`, operation.ID, operation.ID, work.ID).Scan(ctx, &retired); err != nil || !retired {
		t.Fatalf("unreferenced analysis execution or operation retained: %v", err)
	}
	if _, err := database.ExecContext(ctx, `WITH cleared AS (UPDATE media_probe_result SET applied_operation_id=NULL WHERE id=?) UPDATE media_variant SET sha256_applied_operation_id=NULL WHERE source_sha256=?`, probeResult.ID, canonical.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := database.ExecContext(ctx, `UPDATE media_fingerprint_result SET applied_operation_id=NULL WHERE id=?`, winner.ID); err != nil {
		t.Fatal(err)
	}
	repository = persistence.NewSourceInventoryRepository(database)
	if cached, ok, err := repository.LookupSourceProbe(ctx, lookupDigest, probe.FFProbeVersion, probe.AnalysisPolicy); err != nil || !ok || cached.ID != probeResult.ID {
		t.Fatalf("reopened probe cache after history cleanup: %v", err)
	}
	targetStep := string(persistence.SourceStepFingerprint)
	cacheReuseFixture := newAnalysisStepFixture(t, ctx, database, repository, client, root, location, work,
		persistence.SourceAnalysisModeSingleStep, &work.ID, &targetStep, true, []persistence.SourceAnalysisToolSelection{fingerprintTool})
	reuseClaim := persistence.SourceStepClaim{
		WorkID: work.ID, OperationID: cacheReuseFixture.operation.ID, OperationAttempt: cacheReuseFixture.operation.Attempt,
		JobID: *cacheReuseFixture.operation.RiverJobID, Step: persistence.SourceStepFingerprint,
	}
	fingerprintAttempt = cacheReuseFixture.claim(persistence.SourceStepFingerprint)
	reused, err := repository.ReuseSourceFingerprint(ctx, reuseClaim, fingerprintAttempt)
	if err != nil || reused.ID != winner.ID {
		t.Fatalf("reuse cached fingerprint = %+v, %v; want first cache winner %s", reused, err, winner.ID)
	}
	// A later calculation changes the canonical winner and payload, while the
	// canonical row identity remains stable. Replaying this delivery must remain
	// idempotent after that update.
	newer := *winner
	newer.ID = uuid.New()
	newer.WinningResultID = newer.ID
	newer.Fingerprint = "555,666"
	newer.CalculatedAt = winner.CalculatedAt.Add(2 * time.Second)
	newer.SourceSHA256 = nil
	if _, err := database.NewInsert().Model(&newer).Exec(ctx); err != nil {
		t.Fatalf("insert replacement fingerprint candidate: %v", err)
	}
	if _, err := database.NewUpdate().Model((*persistence.SourceFingerprintResult)(nil)).
		Set("winning_result_id=?", newer.ID).Set("fingerprint=?", newer.Fingerprint).
		Set("calculated_at=?", newer.CalculatedAt).Where("id=?", winner.ID).Exec(ctx); err != nil {
		t.Fatalf("select replacement canonical fingerprint candidate: %v", err)
	}
	var currentCacheID uuid.UUID
	if err := database.NewRaw(`SELECT id FROM media_fingerprint_result WHERE source_sha256=?`, digest).Scan(ctx, &currentCacheID); err != nil || currentCacheID != winner.ID {
		t.Fatalf("current fingerprint cache identity = %s, %v; want canonical row %s", currentCacheID, err, winner.ID)
	}
	// In this canonical-row schema the ID is stable, so the changed selection
	// is observed through its winning candidate identity and contents.
	var currentWinningID uuid.UUID
	if err := database.NewRaw(`SELECT winning_result_id FROM media_fingerprint_result WHERE source_sha256=?`, digest).Scan(ctx, &currentWinningID); err != nil || currentWinningID != newer.ID || currentWinningID == reused.WinningResultID {
		t.Fatalf("current fingerprint winner = %s, %v; want replacement of retained winner %s", currentWinningID, err, reused.WinningResultID)
	}
	if replay, err := repository.ReuseSourceFingerprint(ctx, reuseClaim, fingerprintAttempt); err != nil || replay.ID != reused.ID {
		t.Fatalf("replay persisted fingerprint success = %+v, %v; want retained canonical result identity %s", replay, err, reused.ID)
	}
	if duplicate, err := repository.ReuseSourceFingerprint(ctx, reuseClaim, fingerprintAttempt); err != nil || duplicate.ID != winner.ID {
		t.Fatalf("idempotent fingerprint reuse = %+v, %v; want cache winner %s", duplicate, err, winner.ID)
	}
	if err := repository.SettleNormalizedSourceAnalysisOperation(ctx, cacheReuseFixture.operation.ID, "succeeded", "fingerprint", ""); err != nil {
		t.Fatalf("finish cache-reuse operation: %v", err)
	}

	// A failed explicit rerun retains the prior successful fingerprint selection.
	failureFixture := newAnalysisStepFixture(t, ctx, database, repository, client, root, location, work,
		persistence.SourceAnalysisModeSingleStep, &work.ID, &targetStep, true, []persistence.SourceAnalysisToolSelection{fingerprintTool})
	fingerprintAttempt = failureFixture.claim(persistence.SourceStepFingerprint)
	if err := repository.FailSourceAnalysisStep(ctx, persistence.SourceStepFailure{
		WorkID: work.ID, OperationID: failureFixture.operation.ID, OperationAttempt: failureFixture.operation.Attempt,
		JobID: *failureFixture.operation.RiverJobID, StepAttempt: fingerprintAttempt, Step: persistence.SourceStepFingerprint, SafeError: "fpcalc failed",
	}); err != nil {
		t.Fatalf("fail fingerprint rerun: %v", err)
	}
	var preserved uuid.UUID
	if err := database.NewRaw(`SELECT success_fingerprint_result_id FROM source_analysis_step WHERE work_id=? AND step='fingerprint'`, work.ID).Scan(ctx, &preserved); err != nil || preserved != winner.ID {
		t.Fatalf("fingerprint after failed rerun = %s, %v; want previous success %s", preserved, err, winner.ID)
	}
	if err := repository.SettleNormalizedSourceAnalysisOperation(ctx, failureFixture.operation.ID, "failed", "fingerprint", "fpcalc failed"); err != nil {
		t.Fatalf("settle failed fingerprint rerun: %v", err)
	}

	// A stale location identity rejects late results without changing selections.
	if _, err := database.NewUpdate().Model((*persistence.SourceLocation)(nil)).Set("size_bytes=size_bytes+1").Where("id=?", location.ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ApplySourceSHA256(ctx, shaApply); !errors.Is(err, persistence.ErrSourceAnalysisStale) {
		t.Fatalf("stale SHA delivery = %v, want ErrSourceAnalysisStale", err)
	}
}

func runFingerprintPromotionAndDigestlessRerunSerializeAcrossRoots(t *testing.T, database *bun.DB) {
	ctx := context.Background()
	repository := persistence.NewSourceInventoryRepository(database)
	client := openScanEnqueueRiver(t, database)
	fingerprintTool := insertVerifiedAnalysisTool(t, ctx, database, "fpcalc", "fpcalc", "1.5.1", "fpcalc version 1.5.1")

	rootA := createInventoryRoot(t, ctx, repository, canonicalAnalysisRootPath(t, "fingerprint-promotion-race-a"))
	locationA := insertAnalysisLocation(t, ctx, database, rootA.ID, "track.flac", 2048, probeMtime())
	establishInventory(t, ctx, database, rootA)
	workA := normalizedWork(t, ctx, repository, rootA, locationA,
		persistence.SourceAnalysisStepInput{Step: persistence.SourceStepSHA256, State: "pending"},
		persistence.SourceAnalysisStepInput{Step: persistence.SourceStepFingerprint, State: "pending"},
	)
	fixtureA := newAnalysisStepFixture(t, ctx, database, repository, client, rootA, locationA, workA,
		persistence.SourceAnalysisModeBatch, nil, nil, false, []persistence.SourceAnalysisToolSelection{fingerprintTool})

	rootB := createInventoryRoot(t, ctx, repository, canonicalAnalysisRootPath(t, "fingerprint-promotion-race-b"))
	locationB := insertAnalysisLocation(t, ctx, database, rootB.ID, "track.flac", 2048, probeMtime())
	establishInventory(t, ctx, database, rootB)
	workB := normalizedWork(t, ctx, repository, rootB, locationB,
		persistence.SourceAnalysisStepInput{Step: persistence.SourceStepFingerprint, State: "pending"},
	)

	seedSuccessfulSHA(t, database, workB)
	shared := &persistence.SourceFingerprintResult{
		ID: uuid.New(), WinningResultID: uuid.New(), FPCalcVersion: "1.5.1", VersionBanner: "fpcalc version 1.5.1",
		AlgorithmNamespace: "chromaprint", AlgorithmID: 1, Fingerprint: "111,222", ReportedDuration: 12,
		CalculatedAt: time.Now().UTC().Truncate(time.Microsecond), AppliedOperationID: uuid.New(), ParserContractVersion: 1,
	}
	shared.WinningResultID = shared.ID
	if _, err := database.NewInsert().Model(shared).Exec(ctx); err != nil {
		t.Fatalf("insert shared digestless fingerprint: %v", err)
	}
	if _, err := database.NewRaw(`UPDATE source_analysis_step SET state='succeeded',success_fingerprint_result_id=?,success_reuse_origin='executed' WHERE work_id=? AND step='fingerprint'`, shared.ID, workB.ID).Exec(ctx); err != nil {
		t.Fatalf("seed successful fingerprint for explicit rerun: %v", err)
	}
	targetStep := string(persistence.SourceStepFingerprint)
	fixtureB := newAnalysisStepFixture(t, ctx, database, repository, client, rootB, locationB, workB,
		persistence.SourceAnalysisModeSingleStep, &workB.ID, &targetStep, true, []persistence.SourceAnalysisToolSelection{fingerprintTool})
	if _, err := database.NewRaw(`UPDATE source_analysis_step SET state='succeeded',success_fingerprint_result_id=?,success_reuse_origin='executed',last_operation_id=? WHERE work_id=? AND step='fingerprint'`, shared.ID, fixtureA.operation.ID, workA.ID).Exec(ctx); err != nil {
		t.Fatalf("select shared fingerprint for promotion: %v", err)
	}
	runAttemptB := fixtureB.claim(persistence.SourceStepFingerprint)
	if _, err := database.NewRaw(`UPDATE source_analysis_step SET success_fingerprint_result_id=? WHERE work_id=? AND step='fingerprint'`, shared.ID, workB.ID).Exec(ctx); err != nil {
		t.Fatalf("retain shared fingerprint for rerun: %v", err)
	}

	shaAttemptA := fixtureA.claim(persistence.SourceStepSHA256)
	digest := make([]byte, sha256.Size)
	digest[0] = 0x63
	// A pre-existing canonical row forces promotion to re-point all work
	// selections away from the digestless result while the rerun tries to retire
	// that same shared result.
	canonical := &persistence.SourceFingerprintResult{
		ID: uuid.New(), WinningResultID: uuid.New(), SourceSHA256: digest,
		FPCalcVersion: "1.5.1", VersionBanner: "fpcalc version 1.5.1",
		AlgorithmNamespace: "chromaprint", AlgorithmID: 1, Fingerprint: "000,111", ReportedDuration: 12,
		CalculatedAt: shared.CalculatedAt.Add(-time.Second), AppliedOperationID: uuid.New(), ParserContractVersion: 1,
	}
	canonical.WinningResultID = canonical.ID
	if _, err := database.NewRaw(`INSERT INTO media_variant (size_bytes,source_sha256,sha256_calculated_at,sha256_algorithm,sha256_applied_operation_id) VALUES (?,?,?,?,?)`, workA.SizeBytes, digest, time.Now().UTC().Truncate(time.Microsecond), "SHA-256", fixtureA.operation.ID).Exec(ctx); err != nil {
		t.Fatalf("insert canonical SHA variant: %v", err)
	}
	if _, err := database.NewInsert().Model(canonical).Exec(ctx); err != nil {
		t.Fatalf("insert existing canonical fingerprint result: %v", err)
	}
	promotion := persistence.SourceSHA256Apply{
		WorkID: workA.ID, OperationID: fixtureA.operation.ID, OperationAttempt: fixtureA.operation.Attempt,
		JobID: *fixtureA.operation.RiverJobID, StepAttempt: shaAttemptA, SHA256: digest,
		CalculatedAt: time.Now().UTC().Truncate(time.Microsecond), Algorithm: "SHA-256",
	}
	rerun := persistence.SourceFingerprintApply{
		WorkID: workB.ID, OperationID: fixtureB.operation.ID, OperationAttempt: fixtureB.operation.Attempt,
		JobID: *fixtureB.operation.RiverJobID, StepAttempt: runAttemptB,
		Result: persistence.SourceFingerprintResult{
			ID: uuid.New(), FPCalcVersion: "1.5.1", VersionBanner: "fpcalc version 1.5.1",
			AlgorithmNamespace: "chromaprint", AlgorithmID: 1, Fingerprint: "333,444", ReportedDuration: 12,
			CalculatedAt: time.Now().UTC().Add(time.Second).Truncate(time.Microsecond), ParserContractVersion: 1,
		},
	}
	holder, err := database.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	if _, err := holder.ExecContext(ctx, holdSourceMutationCompatibility); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	go func() {
		<-start
		_, err := repository.ApplySourceSHA256(ctx, promotion)
		results <- err
	}()
	go func() {
		<-start
		_, err := repository.ApplySourceFingerprint(ctx, rerun)
		results <- err
	}()
	close(start)
	for range 2 {
		select {
		case err := <-results:
			if err != nil {
				t.Fatalf("concurrent fingerprint promotion/rerun: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("fingerprint promotion and digestless rerun did not both complete")
		}
	}
}

func runSourceProbeCacheRegistersWhenSHACompletesFirst(t *testing.T, database *bun.DB) {
	ctx := context.Background()
	repository := persistence.NewSourceInventoryRepository(database)
	client := openScanEnqueueRiver(t, database)
	root := createInventoryRoot(t, ctx, repository, canonicalAnalysisRootPath(t, "probe-cache-sha-first"))
	copies := []struct {
		path, duration string
		age            time.Duration
	}{
		{"album/track.flac", "210", time.Second},
		{"copy/track.flac", "180", 0},
		{"late/track.flac", "210", 2 * time.Second},
	}
	establishInventory(t, ctx, database, root)
	probeTool := insertVerifiedAnalysisTool(t, ctx, database, "ffmpeg", "ffprobe", "7.1.2", "ffprobe version 7.1.2")
	digest := sha256.Sum256([]byte("probe-cache-sha-first"))
	now := time.Now().UTC().Truncate(time.Microsecond)
	var audio persistence.PublicationAudioInput
	var first uuid.UUID
	var canonicalID domain.MediaVariantID
	// Each owner settles before the next observation. The oldest observation arrives last.
	for i, file := range copies {
		location := insertAnalysisLocation(t, ctx, database, root.ID, file.path, 4096, probeMtime())
		steps := []persistence.SourceAnalysisStepInput{{Step: persistence.SourceStepSHA256, State: "pending"}, {Step: persistence.SourceStepProbe, State: "pending"}}
		if i == 1 {
			steps = append(steps, persistence.SourceAnalysisStepInput{Step: persistence.SourceStepMetadata, State: "pending"})
		}
		work := normalizedWork(t, ctx, repository, root, location, steps...)
		fixture := newAnalysisStepFixture(t, ctx, database, repository, client, root, location, work, persistence.SourceAnalysisModeBatch, nil, nil, false, []persistence.SourceAnalysisToolSelection{probeTool})
		op := fixture.operation
		variant, err := repository.ApplySourceSHA256(ctx, persistence.SourceSHA256Apply{
			WorkID: work.ID, OperationID: op.ID, OperationAttempt: op.Attempt, JobID: *op.RiverJobID,
			StepAttempt: fixture.claim(persistence.SourceStepSHA256), SHA256: digest[:], CalculatedAt: now.Add(-time.Minute), Algorithm: "SHA-256",
		})
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			canonicalID = variant.ID
		} else if variant.ID != canonicalID {
			t.Fatal("copies produced multiple variants")
		}
		if i == 1 {
			metadata, err := repository.ApplySourceMetadata(ctx, persistence.SourceMetadataApply{
				WorkID: work.ID, OperationID: op.ID, OperationAttempt: op.Attempt, JobID: *op.RiverJobID,
				StepAttempt: fixture.claim(persistence.SourceStepMetadata), ObservedTags: json.RawMessage(`{"TITLE":["Track"],"ARTIST":["Artist"]}`),
				Provenance: json.RawMessage(`{"source":"test"}`), ObservedAt: now,
			})
			if err != nil {
				t.Fatal(err)
			}
			audio = persistence.PublicationAudioInput{RootID: root.ID, ConfiguredRootPath: root.ConfiguredPath, WorkID: work.ID, LocationID: location.ID, MediaVariantID: variant.ID,
				AnalysedMetadata: &persistence.PublicationAnalysedMetadata{MetadataResultID: metadata.ID}}
		}
		probe := persistence.SourceProbeApply{
			WorkID: work.ID, OperationID: op.ID, OperationAttempt: op.Attempt, JobID: *op.RiverJobID,
			StepAttempt: fixture.claim(persistence.SourceStepProbe), SizeBytes: location.SizeBytes,
			AnalysisPolicy: persistence.SourceAnalysisPolicyVersion, FFProbeVersion: "7.1.2",
			FFProbeJSON:  json.RawMessage(`{"format":{"format_name":"flac","duration":"` + file.duration + `"},"streams":[{"index":1,"codec_type":"audio","codec_name":"flac","channels":2,"bits_per_raw_sample":"16"}]}`),
			ObservedTags: json.RawMessage(`{}`), InspectedAt: now.Add(-file.age), AudioStreamCount: 1,
		}
		if i == 0 {
			if _, hit, err := repository.LookupSourceProbe(ctx, digest, probe.FFProbeVersion, probe.AnalysisPolicy); err != nil || hit {
				t.Fatalf("initial probe lookup = %v, %v", hit, err)
			}
		}
		selected, err := repository.ApplySourceProbe(ctx, probe)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = selected.ID
		}
		if i == 1 {
			audio.ProbeResultID = selected.ID
			if first == selected.ID {
				t.Fatal("second work did not select its own observation")
			}
			stale := probe
			stale.StepAttempt++
			if _, err := repository.ApplySourceProbe(ctx, stale); !errors.Is(err, persistence.ErrSourceAnalysisStale) {
				t.Fatalf("unexpected attempt accepted: %v", err)
			}
		}
		cached, hit, err := repository.LookupSourceProbe(ctx, digest, probe.FFProbeVersion, probe.AnalysisPolicy)
		if err != nil || !hit || cached.ID != first {
			t.Fatalf("cache after apply %d = %+v, %v, %v; want first observation %s", i, cached, hit, err, first)
		}
		t.Logf("work %d selected %s, cache %s", i, selected.ID, cached.ID)
		if err := repository.SettleNormalizedSourceAnalysisOperation(ctx, probe.OperationID, "succeeded", "probe", ""); err != nil {
			t.Fatal(err)
		}
	}
	var observations int
	if err := database.NewRaw(`SELECT count(*) FROM media_probe_result WHERE source_sha256=?`, digest[:]).Scan(ctx, &observations); err != nil || observations != len(copies) {
		t.Fatalf("observations = %d, %v, want %d", observations, err, len(copies))
	}
	before, after := persistence.PublicationCapturesAcrossRootRemoval(t, database, audio, digest, int64(len(copies)))
	length := int64(180000)
	position := catalogdb.MatchingReleaseTrack{ID: uuid.New(), RecordingProviderKey: "track", RecordingTitle: "Track", ReleaseLengthMS: &length}
	provider := persistence.PublicationProviderTagContext{Position: position, Release: catalogdb.MatchingRelease{
		ProviderKey: "release", Name: "Album", Tracks: []catalogdb.MatchingReleaseTrack{position},
	}}
	score := func(capture persistence.IncomingGroupingCapture) float64 {
		t.Helper()
		value, err := service.ScorePublicationMatchingCapture(capture, provider)
		if err != nil || value == nil {
			t.Fatalf("score capture: %v, %v", value, err)
		}
		t.Logf("probe %v confidence %.10f", capture.ProbeWinner, *value)
		return *value
	}
	if live, rewrite := score(before), score(after); live != 1 || rewrite != 1 {
		t.Errorf("confidence before and after removal: %v -> %v, want 1 for both", live, rewrite)
	}
}

func runSourceFingerprintSelectionCleanupAfterReruns(t *testing.T, database *bun.DB) {
	ctx := context.Background()
	repository := persistence.NewSourceInventoryRepository(database)
	client := openScanEnqueueRiver(t, database)
	root := createInventoryRoot(t, ctx, repository, canonicalAnalysisRootPath(t, "fingerprint-cleanup"))
	location := insertAnalysisLocation(t, ctx, database, root.ID, "track.flac", 2048, probeMtime())
	establishInventory(t, ctx, database, root)
	work := normalizedWork(t, ctx, repository, root, location,
		persistence.SourceAnalysisStepInput{Step: persistence.SourceStepFingerprint, State: "pending"},
	)
	seedSuccessfulSHA(t, database, work)
	priorSelection := &persistence.SourceFingerprintResult{
		ID: uuid.New(), FPCalcVersion: "1.5.1", VersionBanner: "fpcalc version 1.5.1",
		AlgorithmNamespace: "chromaprint", AlgorithmID: 1, Fingerprint: "prior-selection",
		ReportedDuration: 12.5, CalculatedAt: time.Now().UTC().Truncate(time.Microsecond),
		AppliedOperationID: uuid.New(), ParserContractVersion: 1,
	}
	if _, err := database.NewInsert().Model(priorSelection).Exec(ctx); err != nil {
		t.Fatalf("insert prior fingerprint selection: %v", err)
	}
	if _, err := database.ExecContext(ctx, `UPDATE source_analysis_step SET state='succeeded',success_fingerprint_result_id=?,success_reuse_origin='executed' WHERE work_id=? AND step='fingerprint'`, priorSelection.ID, work.ID); err != nil {
		t.Fatalf("seed successful fingerprint selection: %v", err)
	}
	fingerprintTool := insertVerifiedAnalysisTool(t, ctx, database, "fpcalc", "fpcalc", "1.5.1", "fpcalc version 1.5.1")
	step := string(persistence.SourceStepFingerprint)
	initial := newAnalysisStepFixture(t, ctx, database, repository, client, root, location, work,
		persistence.SourceAnalysisModeSingleStep, &work.ID, &step, true, []persistence.SourceAnalysisToolSelection{fingerprintTool})
	apply := func(fixture *analysisStepFixture, attempt int, fingerprint string) uuid.UUID {
		t.Helper()
		result := persistence.SourceFingerprintResult{
			ID: uuid.New(), FPCalcVersion: "1.5.1", VersionBanner: "fpcalc 1.5.1",
			AlgorithmNamespace: "chromaprint", AlgorithmID: 1, Fingerprint: fingerprint,
			ReportedDuration: 12.5, CalculatedAt: time.Now().UTC().Truncate(time.Microsecond),
			ParserContractVersion: 1,
		}
		selected, err := repository.ApplySourceFingerprint(ctx, persistence.SourceFingerprintApply{
			WorkID: work.ID, OperationID: fixture.operation.ID, OperationAttempt: fixture.operation.Attempt,
			JobID: *fixture.operation.RiverJobID, StepAttempt: attempt, Result: result,
		})
		if err != nil {
			t.Fatalf("apply fingerprint %q: %v", fingerprint, err)
		}
		return selected.ID
	}
	firstID := apply(initial, initial.claim(persistence.SourceStepFingerprint), "111,222")
	var exists bool
	if err := database.NewRaw(`SELECT EXISTS(SELECT 1 FROM media_fingerprint_result WHERE id=?)`, priorSelection.ID).Scan(ctx, &exists); err != nil || exists {
		t.Fatalf("successful rerun left the previous selection: exists=%v err=%v", exists, err)
	}
	if err := repository.SettleNormalizedSourceAnalysisOperation(ctx, initial.operation.ID, "succeeded", "fingerprint", ""); err != nil {
		t.Fatalf("settle successful explicit rerun: %v", err)
	}
	failedRerun := newAnalysisStepFixture(t, ctx, database, repository, client, root, location, work,
		persistence.SourceAnalysisModeSingleStep, &work.ID, &step, true, []persistence.SourceAnalysisToolSelection{fingerprintTool})
	failedAttempt := failedRerun.claim(persistence.SourceStepFingerprint)
	if err := repository.FailSourceAnalysisStep(ctx, persistence.SourceStepFailure{
		WorkID: work.ID, OperationID: failedRerun.operation.ID, OperationAttempt: failedRerun.operation.Attempt,
		JobID: *failedRerun.operation.RiverJobID, StepAttempt: failedAttempt, Step: persistence.SourceStepFingerprint, SafeError: "fpcalc failed",
	}); err != nil {
		t.Fatalf("fail fingerprint rerun: %v", err)
	}
	if err := database.NewRaw(`SELECT EXISTS(SELECT 1 FROM media_fingerprint_result WHERE id=?)`, firstID).Scan(ctx, &exists); err != nil || !exists {
		t.Fatalf("failed rerun removed prior selection: exists=%v err=%v", exists, err)
	}
	if err := repository.SettleNormalizedSourceAnalysisOperation(ctx, failedRerun.operation.ID, "failed", "fingerprint", "fpcalc failed"); err != nil {
		t.Fatalf("settle failed explicit rerun: %v", err)
	}
	retry := newAnalysisStepFixture(t, ctx, database, repository, client, root, location, work,
		persistence.SourceAnalysisModeSingleStep, &work.ID, &step, false, []persistence.SourceAnalysisToolSelection{fingerprintTool})
	secondID := apply(retry, retry.claim(persistence.SourceStepFingerprint), "333,444")
	if secondID != firstID {
		t.Fatal("retry replaced canonical fingerprint identity")
	}
	digest := make([]byte, 32)
	digest[0] = 0x5c

	if _, err := database.ExecContext(ctx, `INSERT INTO media_variant(size_bytes,source_sha256,sha256_calculated_at,sha256_algorithm,sha256_applied_operation_id) VALUES(?,?,now(),'SHA-256',?)`, location.SizeBytes, digest, retry.operation.ID); err != nil {
		t.Fatalf("insert SHA cache identity: %v", err)
	}
	cached := &persistence.SourceFingerprintResult{
		ID: uuid.New(), SourceSHA256: digest, FPCalcVersion: "1.5.1", VersionBanner: "fpcalc 1.5.1",
		AlgorithmNamespace: "chromaprint", AlgorithmID: 1, Fingerprint: "555,666",
		ReportedDuration: 12.5, CalculatedAt: time.Now().UTC().Truncate(time.Microsecond),
		AppliedOperationID: retry.operation.ID, ParserContractVersion: 1,
	}
	if _, err := database.NewInsert().Model(cached).Exec(ctx); err != nil {
		t.Fatalf("insert cache-backed fingerprint: %v", err)
	}
	if err := repository.SettleNormalizedSourceAnalysisOperation(ctx, retry.operation.ID, "succeeded", "fingerprint", ""); err != nil {
		t.Fatalf("finish normalized operation: %v", err)
	}
	if err := repository.DeleteSourceRoot(ctx, root.ID, root.ConfiguredPath, 1); err != nil {
		t.Fatalf("delete root: %v", err)
	}
	if err := database.NewRaw(`SELECT EXISTS(SELECT 1 FROM media_fingerprint_result WHERE id=?)`, secondID).Scan(ctx, &exists); err != nil || !exists {
		t.Fatalf("root deletion lost last successful fingerprint: exists=%v err=%v", exists, err)
	}
	if err := database.NewRaw(`SELECT EXISTS(SELECT 1 FROM media_fingerprint_result WHERE id=?)`, cached.ID).Scan(ctx, &exists); err != nil || !exists {
		t.Fatalf("root deletion removed cache-backed fingerprint: exists=%v err=%v", exists, err)
	}
}

func runConcurrentSourceSHA256ApplyUsesOneCanonicalVariant(t *testing.T, database *bun.DB) {
	ctx := context.Background()
	repository := persistence.NewSourceInventoryRepository(database)
	client := openScanEnqueueRiver(t, database)
	digest := make([]byte, 32)
	digest[0] = 0x31
	inputs := make([]persistence.SourceSHA256Apply, 2)
	for index := range inputs {
		path := canonicalAnalysisRootPath(t, "concurrent-hash-"+string(rune('a'+index)))
		root := createInventoryRoot(t, ctx, repository, path)
		location := insertAnalysisLocation(t, ctx, database, root.ID, "track.flac", 512, probeMtime())
		establishInventory(t, ctx, database, root)
		work := normalizedWork(t, ctx, repository, root, location,
			persistence.SourceAnalysisStepInput{Step: persistence.SourceStepSHA256, State: "pending"},
		)
		operation := normalizedOperation(t, root, location, work, persistence.SourceAnalysisModeBatch, nil, nil, true, false, nil)
		admitAndRunNormalizedAnalysis(t, ctx, database, repository, client, operation)
		jobID := *operation.RiverJobID
		stepAttempt, err := repository.ClaimSourceAnalysisStep(ctx, persistence.SourceStepClaim{WorkID: work.ID, OperationID: operation.ID, OperationAttempt: operation.Attempt, JobID: jobID, Step: persistence.SourceStepSHA256})
		if err != nil {
			t.Fatal(err)
		}
		inputs[index] = persistence.SourceSHA256Apply{WorkID: work.ID, OperationID: operation.ID, OperationAttempt: operation.Attempt, JobID: jobID, StepAttempt: stepAttempt, SHA256: append([]byte(nil), digest...), CalculatedAt: time.Now().UTC().Truncate(time.Microsecond), Algorithm: "SHA-256"}
	}
	type outcome struct {
		id  domain.MediaVariantID
		err error
	}
	outcomes := make(chan outcome, len(inputs))
	var wait sync.WaitGroup
	for _, input := range inputs {
		wait.Add(1)
		go func(apply persistence.SourceSHA256Apply) {
			defer wait.Done()
			variant, err := repository.ApplySourceSHA256(ctx, apply)
			if err != nil {
				outcomes <- outcome{err: err}
				return
			}
			outcomes <- outcome{id: variant.ID}
		}(input)
	}
	wait.Wait()
	close(outcomes)
	canonical := domain.MediaVariantID(digest)
	for got := range outcomes {
		if got.err != nil {
			t.Fatalf("concurrent SHA apply: %v", got.err)
		}
		if got.id != canonical {
			t.Fatalf("canonical IDs differ: %s / %s", canonical, got.id)
		}
	}
	var count int
	if err := database.NewRaw(`SELECT count(*) FROM media_variant WHERE source_sha256=?`, digest).Scan(ctx, &count); err != nil || count != 1 {
		t.Fatalf("canonical rows = %d, %v; want exactly one", count, err)
	}
}

// Pause SHA application on its own connection after each election INSERT.
// The first conflict must be followed by a committed cascade before the
// application can read the owner. Never trigger on the cleanup connection.
type electionRetirementBarrier struct {
	retire  func(context.Context) error
	inserts int
	err     error
}

func (*electionRetirementBarrier) BeforeQuery(ctx context.Context, _ *bun.QueryEvent) context.Context {
	return ctx
}

func (b *electionRetirementBarrier) AfterQuery(ctx context.Context, event *bun.QueryEvent) {
	if event.Err != nil || !strings.Contains(event.Query, "INSERT INTO media_variant_analysis(") {
		return
	}
	b.inserts++
	if b.inserts == 1 {
		b.err = b.retire(ctx)
	}
}

func runHeldDigestDoesNotBlockAnotherFile(t *testing.T, database *bun.DB) {
	ctx, cancel := context.WithTimeout(t.Context(), analysisRaceTimeout)
	defer cancel()
	repository := persistence.NewSourceInventoryRepository(database)
	client := openScanEnqueueRiver(t, database)
	root := createInventoryRoot(t, ctx, repository, canonicalAnalysisRootPath(t, "held-digest"))
	establishInventory(t, ctx, database, root)
	stamp := time.Now().UTC().Truncate(time.Microsecond)
	makeApply := func(path string, digest []byte) persistence.SourceSHA256Apply {
		t.Helper()
		location := insertAnalysisLocation(t, ctx, database, root.ID, path, 512, probeMtime())
		work := normalizedWork(t, ctx, repository, root, location,
			persistence.SourceAnalysisStepInput{Step: persistence.SourceStepSHA256, State: "pending"},
		)
		operation := normalizedOperation(t, root, location, work, persistence.SourceAnalysisModeBatch, nil, nil, true, false, nil)
		admitAndRunNormalizedAnalysis(t, ctx, database, repository, client, operation)
		claim := persistence.SourceStepClaim{WorkID: work.ID, OperationID: operation.ID, OperationAttempt: operation.Attempt, JobID: *operation.RiverJobID, Step: persistence.SourceStepSHA256}
		attempt, err := repository.ClaimSourceAnalysisStep(ctx, claim)
		if err != nil {
			t.Fatal(err)
		}
		return persistence.SourceSHA256Apply{WorkID: work.ID, OperationID: claim.OperationID, OperationAttempt: claim.OperationAttempt, JobID: claim.JobID, StepAttempt: attempt, SHA256: digest, CalculatedAt: stamp, Algorithm: "SHA-256"}
	}
	digestA := sha256.Sum256([]byte("held digest"))
	digestB := sha256.Sum256([]byte("independent digest"))
	first := makeApply("a/track.flac", digestA[:])
	second := makeApply("b/track.flac", digestB[:])
	canonical := domain.MediaVariantID(digestA)
	if _, err := database.NewRaw(`INSERT INTO media_variant(size_bytes,source_sha256,sha256_calculated_at,sha256_algorithm,sha256_applied_operation_id)
		VALUES(512,?,?,'SHA-256',?)`, digestA[:], stamp, first.OperationID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	holder, err := database.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	var holderPID int
	if err := holder.NewRaw(`SELECT pg_backend_pid() FROM media_variant WHERE source_sha256=? FOR NO KEY UPDATE`, canonical).Scan(ctx, &holderPID); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		variant, err := repository.ApplySourceSHA256(ctx, first)
		if err == nil && variant.ID != canonical {
			err = errors.New("shared digest selected a second canonical row")
		}
		result <- err
	}()
	assertPostgresLockWait(t, ctx, database, holderPID)

	// Both deliveries are in the same root, but only the first shares the
	// held digest. The second must finish before the first can proceed.
	variant, err := repository.ApplySourceSHA256(ctx, second)
	if err != nil || variant.ID == canonical {
		t.Fatalf("independent analysis while same-root digest is locked: %+v, %v", variant, err)
	}
	if err := holder.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := awaitResult(t, result, "same-digest SHA application"); err != nil {
		t.Fatal(err)
	}

	// The first copy now owns this digest. Finish it, then detach its
	// immutable work while a new copy is ready to publish the same SHA.
	delivery := persistence.SourceAnalysisOperationDelivery{Attempt: first.OperationAttempt, JobID: first.JobID}
	if err := repository.SettleNormalizedSourceAnalysisDelivery(ctx, first.OperationID, delivery, "succeeded", "finished", ""); err != nil {
		t.Fatal(err)
	}
	duplicate := makeApply("copy/track.flac", digestA[:])
	if _, err := database.NewRaw(`UPDATE source_analysis_work SET current_location_id=NULL,invalidated_at=now()
		WHERE id=?`, first.WorkID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	barrier := &electionRetirementBarrier{retire: func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		var owner uuid.UUID
		if err := database.NewRaw(`SELECT owner_work_id FROM media_variant_analysis WHERE source_sha256=?`, digestA[:]).Scan(ctx, &owner); err != nil {
			return err
		}
		if owner != first.WorkID {
			return errors.New("wrong election owner before retirement")
		}
		if _, err := persistence.NewSetupManagerRepository(database).RetireDetachedSourceAnalysis(ctx, 500); err != nil {
			return err
		}
		var removed bool
		if err := database.NewRaw(`SELECT NOT EXISTS (SELECT FROM source_analysis_work WHERE id=?)
			AND NOT EXISTS (SELECT FROM media_variant_analysis WHERE source_sha256=?)
			AND EXISTS (SELECT FROM media_variant WHERE source_sha256=?)`, first.WorkID, digestA[:], digestA[:]).Scan(ctx, &removed); err != nil {
			return err
		}
		if !removed {
			return errors.New("retirement did not remove only the old owner and its election")
		}
		return nil
	}}
	copyRepository := persistence.NewSourceInventoryRepository(database.WithQueryHook(barrier))
	selected, err := copyRepository.ApplySourceSHA256(ctx, duplicate)
	if barrier.err != nil || err != nil || barrier.inserts != 2 || selected == nil || selected.ID != canonical {
		t.Fatalf("SHA across retirement: cleanup=%v apply=%v inserts=%d variant=%+v", barrier.err, err, barrier.inserts, selected)
	}
	var committed bool
	if err := database.NewRaw(`SELECT EXISTS (SELECT FROM media_variant_analysis a
		JOIN source_analysis_step s ON s.work_id=a.owner_work_id AND s.success_sha_variant_id=a.source_sha256
		WHERE a.source_sha256=? AND (a.owner_work_id,a.operation_id,a.operation_attempt,a.job_id)=(?,?,?,?)
		  AND s.step='sha256' AND s.state='succeeded' AND s.step_attempt=?)`,
		digestA[:], duplicate.WorkID, duplicate.OperationID, duplicate.OperationAttempt, duplicate.JobID, duplicate.StepAttempt).
		Scan(ctx, &committed); err != nil || !committed {
		t.Fatalf("new election and original SHA claim: committed=%v err=%v", committed, err)
	}
}

func runFailedAnalysisStepRetryRetainsPriorSelection(t *testing.T, database *bun.DB) {
	for _, step := range []persistence.SourceStepName{persistence.SourceStepProbe, persistence.SourceStepSHA256} {
		t.Run(string(step), func(t *testing.T) {
			ctx := context.Background()
			repository := persistence.NewSourceInventoryRepository(database)
			root := createInventoryRoot(t, ctx, repository, canonicalAnalysisRootPath(t, "failed-step-"+string(step)))
			location := insertAnalysisLocation(t, ctx, database, root.ID, "track.flac", 1024, probeMtime())
			establishInventory(t, ctx, database, root)
			priorFailure := "prior step attempt failed"
			work := normalizedWork(t, ctx, repository, root, location,
				persistence.SourceAnalysisStepInput{Step: step, State: "failed", SafeError: &priorFailure},
			)

			var selectedID any
			if step == persistence.SourceStepProbe {
				variantID := seedSuccessfulSHA(t, database, work)
				selectedID = insertProbeRow(t, ctx, database, location.SizeBytes, uuid.New(), &variantID)
			} else {
				digest := make([]byte, 32)
				digest[0] = 0x37
				selectedID = domain.MediaVariantID(digest)
				if _, err := database.ExecContext(ctx, `INSERT INTO media_variant(size_bytes,source_sha256,sha256_calculated_at,sha256_algorithm,sha256_applied_operation_id)
					VALUES(?,?,now(),'SHA-256',?)`, location.SizeBytes, digest, uuid.New()); err != nil {
					t.Fatalf("insert prior SHA selection: %v", err)
				}
			}
			column := "success_probe_result_id"
			if step == persistence.SourceStepSHA256 {
				column = "success_sha_variant_id"
			}
			if _, err := database.ExecContext(ctx, `UPDATE source_analysis_step SET `+column+`=?,success_reuse_origin='executed' WHERE work_id=? AND step=?`, selectedID, work.ID, step); err != nil {
				t.Fatalf("seed prior successful selection: %v", err)
			}

			var selectedTools []persistence.SourceAnalysisToolSelection
			if step == persistence.SourceStepProbe {
				selectedTools = []persistence.SourceAnalysisToolSelection{
					insertVerifiedAnalysisTool(t, ctx, database, "ffmpeg", "ffprobe", "7.1.2", "ffprobe version 7.1.2"),
				}
			}
			targetStep := string(step)
			fixture := newAnalysisStepFixture(t, ctx, database, repository, openScanEnqueueRiver(t, database), root, location, work,
				persistence.SourceAnalysisModeSingleStep, &work.ID, &targetStep, false, selectedTools)
			attempt := fixture.claim(step)
			if err := repository.FailSourceAnalysisStep(ctx, persistence.SourceStepFailure{
				WorkID: work.ID, OperationID: fixture.operation.ID, OperationAttempt: fixture.operation.Attempt,
				JobID: *fixture.operation.RiverJobID, StepAttempt: attempt, Step: step, SafeError: "retry failed",
			}); err != nil {
				t.Fatalf("fail exact-step retry: %v", err)
			}
			if step == persistence.SourceStepProbe {
				var probeStatus string
				if err := database.NewRaw(`SELECT probe_status FROM source_location WHERE id=?`, location.ID).Scan(ctx, &probeStatus); err != nil || probeStatus != "audio" {
					t.Fatalf("location probe status = %q, %v; want retained audio result", probeStatus, err)
				}
				var safeError string
				if err := database.NewRaw(`SELECT safe_error FROM source_analysis_step WHERE work_id=? AND step=?`, work.ID, step).Scan(ctx, &safeError); err != nil || safeError != "retry failed" {
					t.Fatalf("probe retry safe error = %q, %v", safeError, err)
				}
			}
			var retained bool
			if err := database.NewRaw(`SELECT `+column+`=? FROM source_analysis_step WHERE work_id=? AND step=?`, selectedID, work.ID, step).Scan(ctx, &retained); err != nil || !retained {
				t.Fatalf("failed retry retained %v, %v; want retained prior result %s", retained, err, selectedID)
			}
			if err := repository.SettleNormalizedSourceAnalysisOperation(ctx, fixture.operation.ID, "failed", string(step), "retry failed"); err != nil {
				t.Fatalf("settle failed exact-step retry: %v", err)
			}
		})
	}
}

func runSuccessfulProbeRetryClearsPriorProbeFailure(t *testing.T, database *bun.DB) {
	ctx := context.Background()
	repository := persistence.NewSourceInventoryRepository(database)
	client := openScanEnqueueRiver(t, database)
	root := createInventoryRoot(t, ctx, repository, canonicalAnalysisRootPath(t, "probe-retry-status"))
	location := insertAnalysisLocation(t, ctx, database, root.ID, "track.flac", 1024, probeMtime())
	if _, err := database.NewRaw(`UPDATE source_location SET probe_status='not_analyzed',safe_error=NULL WHERE id=?`, location.ID).Exec(ctx); err != nil {
		t.Fatalf("set initial unanalysed probe state: %v", err)
	}
	establishInventory(t, ctx, database, root)
	work := normalizedWork(t, ctx, repository, root, location,
		persistence.SourceAnalysisStepInput{Step: persistence.SourceStepProbe, State: "pending"},
	)
	seedSuccessfulSHA(t, database, work)
	probeTool := insertVerifiedAnalysisTool(t, ctx, database, "ffmpeg", "ffprobe", "7.1.2", "ffprobe version 7.1.2")
	targetStep := string(persistence.SourceStepProbe)
	failedFixture := newAnalysisStepFixture(t, ctx, database, repository, client, root, location, work,
		persistence.SourceAnalysisModeBatch, nil, nil, false, []persistence.SourceAnalysisToolSelection{probeTool})
	failedAttempt := failedFixture.claim(persistence.SourceStepProbe)
	if err := repository.FailSourceAnalysisStep(ctx, persistence.SourceStepFailure{
		WorkID: work.ID, OperationID: failedFixture.operation.ID, OperationAttempt: failedFixture.operation.Attempt,
		JobID: *failedFixture.operation.RiverJobID, StepAttempt: failedAttempt, Step: persistence.SourceStepProbe, SafeError: "ffprobe failed",
	}); err != nil {
		t.Fatalf("fail initial probe: %v", err)
	}
	if err := repository.SettleNormalizedSourceAnalysisOperation(ctx, failedFixture.operation.ID, "failed", "probe", "ffprobe failed"); err != nil {
		t.Fatalf("settle failed initial probe: %v", err)
	}
	var failedStatus string
	if err := database.NewRaw(`SELECT probe_status FROM source_location WHERE id=?`, location.ID).Scan(ctx, &failedStatus); err != nil || failedStatus != "probe_error" {
		t.Fatalf("location after failed probe = %q, %v; want probe_error", failedStatus, err)
	}

	retryFixture := newAnalysisStepFixture(t, ctx, database, repository, client, root, location, work,
		persistence.SourceAnalysisModeSingleStep, &work.ID, &targetStep, false, []persistence.SourceAnalysisToolSelection{probeTool})
	attempt := retryFixture.claim(persistence.SourceStepProbe)
	_, err := repository.ApplySourceProbe(ctx, persistence.SourceProbeApply{
		WorkID: work.ID, OperationID: retryFixture.operation.ID, OperationAttempt: retryFixture.operation.Attempt,
		JobID: *retryFixture.operation.RiverJobID, StepAttempt: attempt, SizeBytes: location.SizeBytes,
		AnalysisPolicy: persistence.SourceAnalysisPolicyVersion, FFProbeVersion: "7.1.2",
		FFProbeJSON: json.RawMessage(`{"format":{"format_name":"flac"}}`), ObservedTags: json.RawMessage(`{}`),
		InspectedAt: time.Now().UTC().Truncate(time.Microsecond), AudioStreamCount: 1,
	})
	if err != nil {
		t.Fatalf("apply successful probe retry: %v", err)
	}
	var status string
	var safeError *string
	if err := database.NewRaw(`SELECT probe_status,safe_error FROM source_location WHERE id=?`, location.ID).Scan(ctx, &status, &safeError); err != nil {
		t.Fatalf("read location after successful probe retry: %v", err)
	}
	if status != "audio" || safeError != nil {
		t.Fatalf("location after successful probe retry = status %q, error %v; want audio and no error", status, safeError)
	}
}

type analysisStepFixture struct {
	t          *testing.T
	repository *persistence.SourceInventoryRepository
	ctx        context.Context
	work       *persistence.SourceAnalysisWork
	operation  *persistence.Operation
}

func newAnalysisStepFixture(
	t *testing.T,
	ctx context.Context,
	database *bun.DB,
	repository *persistence.SourceInventoryRepository,
	client persistence.RiverInserter,
	root *persistence.SourceRoot,
	location persistence.SourceLocation,
	work *persistence.SourceAnalysisWork,
	mode string,
	targetWorkID *uuid.UUID,
	targetStep *string,
	rerun bool,
	selectedTools []persistence.SourceAnalysisToolSelection,
) *analysisStepFixture {
	t.Helper()
	var metadataSelected, selectSHA bool
	if err := database.NewRaw(`SELECT EXISTS (SELECT 1 FROM source_analysis_step WHERE work_id=? AND step='sha256' AND state='pending')`, work.ID).Scan(ctx, &selectSHA); err != nil {
		t.Fatal(err)
	}
	if mode == persistence.SourceAnalysisModeBatch {
		if err := database.NewRaw(`SELECT EXISTS (SELECT 1 FROM source_analysis_step WHERE work_id=? AND step='metadata' AND state='pending')`, work.ID).Scan(ctx, &metadataSelected); err != nil {
			t.Fatalf("read pending metadata selection: %v", err)
		}
	}
	operation := normalizedOperation(t, root, location, work, mode, targetWorkID, targetStep, selectSHA, rerun, selectedTools, metadataSelected)
	admitAndRunNormalizedAnalysis(t, ctx, database, repository, client, operation)
	return &analysisStepFixture{t: t, repository: repository, ctx: ctx, work: work, operation: operation}
}

func (fixture *analysisStepFixture) claim(step persistence.SourceStepName) int {
	fixture.t.Helper()
	attempt, err := fixture.repository.ClaimSourceAnalysisStep(fixture.ctx, persistence.SourceStepClaim{
		WorkID: fixture.work.ID, OperationID: fixture.operation.ID, OperationAttempt: fixture.operation.Attempt,
		JobID: *fixture.operation.RiverJobID, Step: step,
	})
	if err != nil {
		fixture.t.Fatalf("claim normalized test step %s: %v", step, err)
	}
	return attempt
}

func insertVerifiedAnalysisTool(t *testing.T, ctx context.Context, database *bun.DB, packageKind, executable, version, banner string) persistence.SourceAnalysisToolSelection {
	t.Helper()
	kind := tools.PackageKind(packageKind)
	releaseIdentity := packageKind + "-test-" + uuid.NewString()
	relativePath := testManagedRelativePath(t, kind, "darwin", releaseIdentity)
	installation := &persistence.ToolInstallation{
		ID: uuid.New(), PackageKind: packageKind, PlatformGOOS: "darwin", PlatformGOARCH: "arm64",
		SourceName: "analysis-test", ReleaseIdentity: releaseIdentity, RelativePath: relativePath,
		State: "ready", ExecutableVerificationOutput: verifiedExecutableVersionMetadata(t, kind, "darwin", version),
		Version:            canonicalVerifiedFixtureVersion(t, kind, version),
		ArtifactIdentities: json.RawMessage(`{}`),
	}
	var versions map[string]string
	if err := json.Unmarshal(installation.ExecutableVerificationOutput, &versions); err != nil {
		t.Fatalf("decode verified executable metadata: %v", err)
	}
	versions[executable] = banner
	executableVersions, err := json.Marshal(versions)
	if err != nil {
		t.Fatalf("encode verified executable metadata: %v", err)
	}
	installation.ExecutableVerificationOutput = executableVersions
	verifiedAt := time.Now().UTC()
	installation.VerifiedAt = &verifiedAt
	if _, err := database.NewInsert().Model(installation).Exec(ctx); err != nil {
		t.Fatalf("insert verified %s installation: %v", packageKind, err)
	}
	return persistence.SourceAnalysisToolSelection{
		PackageKind: packageKind, InstallationID: installation.ID, RelativePath: installation.RelativePath,
		Executable: executable, Version: installation.Version, VersionBanner: banner,
	}
}

func admitAndRunNormalizedAnalysis(t *testing.T, ctx context.Context, database *bun.DB, repository *persistence.SourceInventoryRepository, client persistence.RiverInserter, operation *persistence.Operation) {
	t.Helper()
	if err := repository.CreateNormalizedSourceAnalysisOperationAndEnqueue(ctx, operation, client, service.SourceAnalysisJobArgs{OperationID: operation.ID}, nil); err != nil {
		t.Fatalf("admit normalized source analysis: %v", err)
	}
	operations := service.NewOperations(persistence.NewSetupManagerRepository(database))
	if err := operations.Running(ctx, operation.ID, "probing"); err != nil {
		t.Fatalf("start normalized source analysis: %v", err)
	}
}
