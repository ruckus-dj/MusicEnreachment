//go:build integration

package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/analysisstore"
)

const analysisSafeProbe = "managed ffprobe is unavailable"

// TestSourceAnalysisWorkerRiverDispatchPostgreSQL drives the analysis worker
// through the real River dispatcher and real PostgreSQL: a delivery probes,
// applies and succeeds with its work and tool holds released; a duplicate delivery runs no
// second probe; a pinned installation that is gone fails the analysis with the
// previous variant untouched and both holds released; a failed automatic batch
// retries only its failed probe step and preserves the successful digest; an
// failed terminal update retries settlement without changing the linked variant; and a
// deleted installation refuses a later retry.
func TestSourceAnalysisWorkerRiverDispatchPostgreSQL(t *testing.T) {
	t.Parallel()
	t.Run("variant_analysis", func(t *testing.T) {
		t.Run("shared", func(t *testing.T) { runVariantCopies(t, false) })
		t.Run("missing_owner", func(t *testing.T) { runVariantCopies(t, true) })
		t.Run("recovery", runVariantRecovery)
	})
	t.Run("size conflict", func(t *testing.T) {
		ctx := t.Context()
		f := newAnalysisDispatchFixture(t)
		digest := sha256.Sum256([]byte("audio bytes"))
		if _, err := f.database.ExecContext(ctx, `INSERT INTO media_variant(size_bytes,source_sha256,sha256_calculated_at,sha256_algorithm)
            VALUES (512,?,now(),'sha256')`, digest[:]); err != nil {
			t.Fatal(err)
		}
		op := f.start(t, ctx)
		awaitRiverCompletion(t, ctx, f.events, *op.RiverJobID)
		assertOperationStage(t, ctx, f.setup, op.ID, "failed", service.SourceAnalysisStageApplying)
		saved := f.readOperation(t, ctx, op.ID)
		if saved.SafeError == nil || *saved.SafeError != persistence.ErrSourceDigestSizeConflict.Error() {
			t.Fatalf("size conflict diagnostic lost: %+v", saved.SafeError)
		}
		var reason string
		if err := f.database.NewRaw(`SELECT metadata->'output'->>'delivery_reason' FROM river_job WHERE id=?`, *op.RiverJobID).Scan(ctx, &reason); err != nil || reason != "invalid_input" {
			t.Fatalf("size conflict reason=%q, err=%v", reason, err)
		}
	})
	t.Run("digest failure", func(t *testing.T) {
		ctx := t.Context()
		fixture := newAnalysisDispatchFixtureWithPreparer(t, workerGroupPreparingFunc(func(_ context.Context, request service.SourceAnalysisPrepareRequest) service.SourceAnalysisPreparation {
			if request.Targets != service.SourceAnalysisTargetSHA256 {
				t.Errorf("unexpected analysis targets after digest failure: %v", request.Targets)
			}
			return failedWorkerSHA()
		}))
		op := fixture.start(t, ctx)
		awaitRiverCompletion(t, ctx, fixture.events, *op.RiverJobID)
		assertOperationStage(t, ctx, fixture.setup, op.ID, "failed", service.SourceAnalysisStageApplying)
		requireAnalysisHolds(t, ctx, fixture, op.ID, nil, nil)
		requireAnalysisStepSafeError(t, ctx, fixture, op.ID, persistence.SourceStepSHA256, "Digest read failed.")
		requireAnalysisStepSafeError(t, ctx, fixture, op.ID, persistence.SourceStepProbe, "Analysis requires a source digest.")
		location, err := fixture.inventory.GetSourceLocation(ctx, fixture.root.ID, fixture.track.ID)
		if err != nil {
			t.Fatal(err)
		}
		if location.MediaVariantID != nil || fixture.countVariants(t, ctx) != 0 {
			t.Fatal("digest failure created or linked a variant")
		}
	})

	fixture := newAnalysisDispatchFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	// Given an analyzed file, a successful delivery commits a variant and clears
	// its work and managed-tool read holds.
	first := fixture.start(t, ctx)
	awaitRiverCompletion(t, ctx, fixture.events, *first.RiverJobID)
	assertOperationStage(t, ctx, fixture.setup, first.ID, "succeeded", service.SourceAnalysisStageApplying)
	firstVariant := fixture.requireLinkedVariant(t, ctx)
	requireLinkedCanonicalSHAIdentity(t, ctx, fixture, firstVariant)
	requireAnalysisHolds(t, ctx, fixture, first.ID, nil, nil)
	if variants := fixture.countVariants(t, ctx); variants != 1 {
		t.Fatalf("media variants after the first analysis = %d, want the canonical SHA identity", variants)
	}
	probesAfterFirst := scanDispatchProbeCount(t, fixture.probeLog)

	// A duplicate delivery of the already succeeded operation is a no-op.
	awaitRiverCompletion(t, ctx, fixture.events, fixture.deliver(t, ctx, first.ID))
	assertOperationStage(t, ctx, fixture.setup, first.ID, "succeeded", service.SourceAnalysisStageApplying)
	if variants := fixture.countVariants(t, ctx); variants != 1 || fixture.requireLinkedVariant(t, ctx) != firstVariant {
		t.Fatal("a duplicate delivery rewrote the committed result")
	}
	if probes := scanDispatchProbeCount(t, fixture.probeLog); probes != probesAfterFirst {
		t.Fatalf("probes after the duplicate delivery = %d, want no second probe", probes)
	}

	// A missing managed ffprobe fails the batch while the successful new SHA
	// identity is still committed independently.
	fixture.changeSourceBytes(t, ctx, "fresh bytes without a probe cache")
	fixture.removeFFProbe(t)
	failed := fixture.start(t, ctx)
	awaitRiverCompletion(t, ctx, fixture.events, *failed.RiverJobID)
	assertOperationStage(t, ctx, fixture.setup, failed.ID, "failed", service.SourceAnalysisStageApplying)
	requireAnalysisStepSafeError(t, ctx, fixture, failed.ID, persistence.SourceStepProbe, analysisSafeProbe)
	requireAnalysisHolds(t, ctx, fixture, failed.ID, nil, nil)
	failedVariant := fixture.requireLinkedVariant(t, ctx)
	var failedSHA domain.MediaVariantID
	if err := fixture.database.NewRaw(`SELECT success_sha_variant_id FROM source_analysis_step WHERE work_id=? AND step='sha256'`, fixture.work.ID).Scan(ctx, &failedSHA); err != nil {
		t.Fatalf("read SHA identity after failed probe: %v", err)
	}
	if failedVariant != failedSHA || failedVariant == firstVariant {
		t.Fatalf("linked variant after failed probe = %s, want fresh SHA identity %s, not previous %s", failedVariant, failedSHA, firstVariant)
	}
	if variants := fixture.countVariants(t, ctx); variants != 2 {
		t.Fatalf("media variants after the failure = %d, want previous and fresh SHA identities", variants)
	}
	fixture.restoreFFProbe(t)

	// A failed automatic single-work batch retries only the step that this
	// operation left failed. The successful SHA-256 identity keeps its result.
	analysis := service.NewSourceAnalysisOperations(
		analysisstore.NewSourceAnalysisStartStore(fixture.database), fixture.registry, fixture.registry, fixture.platform, fixture.client,
	)
	retried, err := analysis.RetryOperation(ctx, failed.ID)
	if err != nil {
		t.Fatalf("retry the failed automatic batch: %v", err)
	}
	if retried.ID != failed.ID || retried.RiverJobID == nil || *retried.RiverJobID != *failed.RiverJobID || retried.Attempt != failed.Attempt+1 {
		t.Fatalf("retry identity = %+v, original = %+v", retried, failed)
	}
	awaitRiverCompletion(t, ctx, fixture.events, *retried.RiverJobID)
	assertOperationStage(t, ctx, fixture.setup, retried.ID, "succeeded", service.SourceAnalysisStageApplying)
	finalVariant := fixture.requireLinkedVariant(t, ctx)
	requireLinkedCanonicalSHAIdentity(t, ctx, fixture, finalVariant)
	requireAnalysisHolds(t, ctx, fixture, retried.ID, nil, nil)
	if finalVariant != failedVariant {
		t.Fatalf("linked variant after the retry = %s, want the recovered failed-probe identity %s", finalVariant, failedVariant)
	}
	if variants := fixture.countVariants(t, ctx); variants != 2 {
		t.Fatalf("media variants after the retry = %d, want the canonical SHA identity", variants)
	}

	// A terminal bookkeeping failure is recovered on redelivery. Previously
	// committed results remain linked and both holds are released.
	failedEvents, unsubscribe := fixture.client.Subscribe(river.EventKindJobFailed)
	defer unsubscribe()
	installFailingAnalysisApplyTrigger(t, ctx, fixture.database)
	applyFailure := fixture.start(t, ctx)
waitForApplyFailure:
	for {
		select {
		case event, open := <-failedEvents:
			if !open {
				t.Fatal("River failure subscription closed before the settlement failure")
			}
			if event.Job.ID == *applyFailure.RiverJobID {
				break waitForApplyFailure
			}
		case <-ctx.Done():
			t.Fatalf("wait for analysis settlement failure: %v", ctx.Err())
		}
	}
	if operation := fixture.readOperation(t, ctx, applyFailure.ID); operation.State != "running" {
		t.Fatalf("rejected settlement changed the operation to %s", operation.State)
	}
	dropFailingAnalysisApplyTrigger(t, ctx, fixture.database)
	if _, err := fixture.client.JobRetry(ctx, *applyFailure.RiverJobID); err != nil {
		t.Fatalf("make the same failed delivery immediately eligible: %v", err)
	}
	awaitRiverCompletion(t, ctx, fixture.events, *applyFailure.RiverJobID)
	assertOperationStage(t, ctx, fixture.setup, applyFailure.ID, "succeeded", service.SourceAnalysisStageApplying)
	requireAnalysisHolds(t, ctx, fixture, applyFailure.ID, nil, nil)
	if fixture.requireLinkedVariant(t, ctx) != finalVariant {
		t.Fatal("a failed apply changed the linked variant")
	}
	if variants := fixture.countVariants(t, ctx); variants != 2 {
		t.Fatalf("media variants after the failed apply = %d, want the canonical SHA identity", variants)
	}

	// A deleted active installation makes the failed step impossible to retry; the
	// refusal leaves the failed batch state, its attempt and its holds. The
	// managed tool is removed before the job is queued, so the worker fails on the
	// missing installation instead of racing the delivery.
	fixture.changeSourceBytes(t, ctx, "fresh bytes for deleted-installation refusal")
	fixture.removeFFProbe(t)
	deleted := fixture.start(t, ctx)
	awaitRiverCompletion(t, ctx, fixture.events, *deleted.RiverJobID)
	assertOperationStage(t, ctx, fixture.setup, deleted.ID, "failed", service.SourceAnalysisStageApplying)
	requireAnalysisStepSafeError(t, ctx, fixture, deleted.ID, persistence.SourceStepProbe, analysisSafeProbe)
	beforeAttempt := fixture.readOperation(t, ctx, deleted.ID).Attempt
	jobsBeforeDeleteRetry := fixture.countJobs(t, ctx, deleted.ID)
	if _, err := fixture.database.ExecContext(ctx, "DELETE FROM tool_installation WHERE id = ?", fixture.installationID); err != nil {
		t.Fatalf("delete the pinned installation: %v", err)
	}
	if _, err := analysis.RetryStep(ctx, service.SourceAnalysisStepRequest{
		RootID: fixture.root.ID, LocationID: fixture.track.ID, Step: persistence.SourceStepProbe,
		ExpectedSizeBytes: fixture.track.SizeBytes, ExpectedMtime: fixture.track.Mtime,
	}); !errors.Is(err, service.ErrSourceAnalysisToolUnavailable) {
		t.Fatalf("retry with a deleted installation = %v, want %v", err, service.ErrSourceAnalysisToolUnavailable)
	}
	assertOperationStage(t, ctx, fixture.setup, deleted.ID, "failed", service.SourceAnalysisStageApplying)
	after := fixture.readOperation(t, ctx, deleted.ID)
	requireAnalysisHolds(t, ctx, fixture, deleted.ID, nil, nil)
	if after.Attempt != beforeAttempt {
		t.Fatalf("refused retry attempt = %d, want the unchanged %d", after.Attempt, beforeAttempt)
	}
	if jobs := fixture.countJobs(t, ctx, deleted.ID); jobs != jobsBeforeDeleteRetry {
		t.Fatalf("River jobs for the refused retry = %d, want the unchanged %d", jobs, jobsBeforeDeleteRetry)
	}
}

func requireLinkedCanonicalSHAIdentity(t *testing.T, ctx context.Context, fixture analysisDispatchFixture, linked domain.MediaVariantID) {
	t.Helper()
	var canonical domain.MediaVariantID
	if err := fixture.database.NewRaw(`SELECT success_sha_variant_id FROM source_analysis_step
		WHERE work_id = ? AND step = 'sha256'`, fixture.work.ID).Scan(ctx, &canonical); err != nil {
		t.Fatalf("read canonical SHA identity: %v", err)
	}
	if canonical != linked {
		t.Fatalf("linked variant identity = %s, want canonical SHA identity %s", linked, canonical)
	}
}

func requireAnalysisStepSafeError(t *testing.T, ctx context.Context, fixture analysisDispatchFixture, operationID uuid.UUID, step persistence.SourceStepName, want string) {
	t.Helper()
	operation := fixture.readOperation(t, ctx, operationID)
	var snapshot persistence.SourceAnalysisOperationSnapshot
	if err := json.Unmarshal(operation.InputSnapshot, &snapshot); err != nil {
		t.Fatalf("decode analysis snapshot: %v", err)
	}
	for _, workID := range snapshot.WorkIDs {
		var state string
		var safeError *string
		err := fixture.database.NewRaw("SELECT state, safe_error FROM source_analysis_step WHERE work_id = ? AND step = ?", workID, string(step)).Scan(ctx, &state, &safeError)
		if err != nil {
			t.Fatalf("read %s step result: %v", step, err)
		}
		if state == "failed" {
			if safeError == nil || *safeError != want {
				got := "<nil>"
				if safeError != nil {
					got = *safeError
				}
				t.Fatalf("%s step safe error = %q, want %q", step, got, want)
			}
			return
		}
	}
	t.Fatalf("operation %s has no failed %s step", operationID, step)
}

func runVariantRecovery(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	f := newAnalysisDispatchFixture(t)
	op := f.startScheduled(t, ctx)
	delivery := persistence.SourceAnalysisOperationDelivery{Attempt: op.Attempt, JobID: *op.RiverJobID}
	if _, _, _, err := f.inventory.StartNormalizedSourceAnalysisDelivery(ctx, op.ID, delivery, f.platform.Platform.GOOS, f.platform.Platform.GOARCH); err != nil {
		t.Fatal(err)
	}
	complete, err := f.inventory.SourceAnalysisDeliveryStepsComplete(ctx, op.ID, delivery)
	if err != nil || complete {
		t.Fatalf("queued steps considered complete: %t, %v", complete, err)
	}
	foreign := delivery
	foreign.Attempt++
	if _, err := f.inventory.SourceAnalysisDeliveryStepsComplete(ctx, op.ID, foreign); !errors.Is(err, persistence.ErrSourceAnalysisStale) {
		t.Fatalf("foreign attempt error = %v", err)
	}
	claim := func(step persistence.SourceStepName) int {
		t.Helper()
		n, err := f.inventory.ClaimSourceAnalysisStep(ctx, persistence.SourceStepClaim{WorkID: f.work.ID, OperationID: op.ID, OperationAttempt: op.Attempt, JobID: delivery.JobID, Step: step})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	shaAttempt := claim(persistence.SourceStepSHA256)
	probeAttempt := claim(persistence.SourceStepProbe)
	digest := sha256.Sum256([]byte("audio bytes"))
	variant, err := f.inventory.ApplySourceSHA256(ctx, persistence.SourceSHA256Apply{WorkID: f.work.ID, OperationID: op.ID, OperationAttempt: op.Attempt, JobID: delivery.JobID, StepAttempt: shaAttempt, SHA256: digest[:], CalculatedAt: time.Now().UTC(), Algorithm: "sha256"})
	if err != nil {
		t.Fatal(err)
	}
	if countScanDispatchRows(t, ctx, f.database, `SELECT count(*) FROM media_variant_analysis WHERE source_sha256=? AND owner_work_id=? AND operation_id=? AND operation_attempt=? AND job_id=?`, digest[:], f.work.ID, op.ID, op.Attempt, delivery.JobID) != 1 {
		t.Fatal("SHA commit did not register the current analysis owner")
	}
	// The process stops before any probe runs. Only the durable delivery remains.
	if _, err := f.database.ExecContext(ctx, "UPDATE river_job SET state='completed', finalized_at=now() WHERE id=?", delivery.JobID); err != nil {
		t.Fatal(err)
	}
	reconcileAnalysisRecovery(t, ctx, f)
	assertOperationStage(t, ctx, f.setup, op.ID, "failed", "recovered")
	analysis := service.NewSourceAnalysisOperations(analysisstore.NewSourceAnalysisStartStore(f.database), f.registry, f.registry, f.platform, f.client)
	next, err := analysis.AdmitPending(ctx, f.root.ID)
	if err != nil || next == nil || next.RiverJobID == nil {
		t.Fatalf("resume committed digest: %+v, %v", next, err)
	}
	awaitRiverCompletion(t, ctx, f.events, *next.RiverJobID)
	assertOperationStage(t, ctx, f.setup, next.ID, "succeeded", service.SourceAnalysisStageApplying)
	if f.requireLinkedVariant(t, ctx) != variant.ID || scanDispatchProbeCount(t, f.probeLog) != 1 {
		t.Fatal("recovery did not complete the original variant exactly once")
	}
	_, err = f.inventory.ApplySourceProbe(ctx, persistence.SourceProbeApply{WorkID: f.work.ID, OperationID: op.ID, OperationAttempt: op.Attempt, JobID: delivery.JobID, StepAttempt: probeAttempt, SizeBytes: f.work.SizeBytes, AnalysisPolicy: persistence.SourceAnalysisPolicyVersion, FFProbeVersion: "ffprobe version " + analysisDispatchRelease, FFProbeJSON: []byte(`{"late":true}`), ObservedTags: []byte("{}"), InspectedAt: time.Now().UTC(), AudioStreamCount: 1})
	if !errors.Is(err, persistence.ErrSourceAnalysisStale) {
		t.Fatalf("late probe: %v", err)
	}
	if countScanDispatchRows(t, ctx, f.database, `SELECT count(*) FROM media_variant v JOIN media_probe_result p USING(source_sha256)
		WHERE v.source_sha256=? AND v.sha256_applied_operation_id=? AND p.applied_operation_id=? AND p.ffprobe_json->'late' IS NULL
		AND (SELECT count(*) FROM media_probe_result WHERE source_sha256=v.source_sha256)=1`, variant.ID, op.ID, next.ID) != 1 {
		t.Fatal("recovery repeated SHA or late probe replaced the result")
	}
}

// Pause only after the real transaction has committed, with no DB locks held.
type variantDispatchRepository struct {
	analysisDispatchRepository
	owner, copyWork            uuid.UUID
	committed, linked, release chan struct{}
	metadata                   chan struct{}
}

func (r *variantDispatchRepository) ApplySourceSHA256(ctx context.Context, a persistence.SourceSHA256Apply) (*persistence.SourceMediaVariant, error) {
	v, err := r.SourceInventoryRepository.ApplySourceSHA256(ctx, a)
	if err == nil {
		switch a.WorkID {
		case r.owner:
			close(r.committed)
			select {
			case <-r.release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		case r.copyWork:
			close(r.linked)
		}
	}
	return v, err
}

func (r *variantDispatchRepository) ApplySourceMetadata(ctx context.Context, a persistence.SourceMetadataApply) (*persistence.SourceMetadataResult, error) {
	result, err := r.SourceInventoryRepository.ApplySourceMetadata(ctx, a)
	if a.WorkID == r.owner && err == nil {
		close(r.metadata)
	}
	return result, err
}

func runVariantCopies(t *testing.T, missing bool) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	f := newAnalysisDispatchFixtureWithMetadata(t)
	if _, err := f.database.ExecContext(ctx, "INSERT INTO source_analysis_step(work_id,step,state) VALUES (?,'metadata','pending')", f.work.ID); err != nil {
		t.Fatal(err)
	}
	add := func(root service.SourceRoot, path, body string) analysisDispatchFixture {
		t.Helper()
		g := f
		g.root, g.source = root, root.ConfiguredPath
		writeScanDispatchFile(t, filepath.Join(g.source, path), body)
		g.track = registerAnalysisDispatchLocation(t, ctx, g.database, root, path, 1)
		g.work = persistence.SourceAnalysisWork{ID: uuid.New(), LocationID: g.track.ID, SourceRootID: root.ID, ConfiguredPath: g.source, InventoryPath: g.source, RelativePath: path, SizeBytes: g.track.SizeBytes, Mtime: g.track.Mtime, OriginScanOperationID: uuid.New()}
		if err := g.inventory.StoreSourceAnalysisWork(ctx, &g.work, []persistence.SourceAnalysisStepInput{
			{Step: persistence.SourceStepSHA256, State: "pending"}, {Step: persistence.SourceStepProbe, State: "pending"}, {Step: persistence.SourceStepFingerprint, State: "pending"}, {Step: persistence.SourceStepMetadata, State: "pending"},
		}); err != nil {
			t.Fatal(err)
		}
		return g
	}
	root, err := service.NewSourceRoots(f.inventory, f.registry).Create(ctx, "Copy", t.TempDir(), "in_place")
	if err != nil {
		t.Fatal(err)
	}
	duplicate := add(root, "album/track.flac", "audio bytes")
	repo := &variantDispatchRepository{metadata: make(chan struct{}), analysisDispatchRepository: analysisDispatchRepository{f.setup, f.inventory}, owner: f.work.ID, copyWork: duplicate.work.ID, committed: make(chan struct{}), linked: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(repo.release) })
	defer release()
	f.worker.repository = repo
	var mu sync.Mutex
	calls := make(map[service.SourceAnalysisTarget]int)
	runners := make(map[string]service.SourceAnalysisPreparing)
	schedule := func(g analysisDispatchFixture) *persistence.Operation {
		t.Helper()
		op := g.startScheduled(t, ctx)
		snapshot := persistence.SourceAnalysisOperationSnapshot{Tools: []persistence.SourceAnalysisToolSelection{
			{InstallationID: g.installationID, Executable: "ffprobe", RelativePath: testInstallationRelativePath(g.platform.Platform.GOOS, "ffmpeg", analysisDispatchRelease), VersionBanner: "ffprobe version " + analysisDispatchRelease},
			{InstallationID: g.fpcalcID, Executable: "fpcalc", RelativePath: testInstallationRelativePath(g.platform.Platform.GOOS, "fpcalc", analysisDispatchRelease), Version: analysisDispatchRelease, VersionBanner: "fpcalc version " + analysisDispatchRelease},
		}}
		cfg, err := g.worker.preparerConfig(ctx, snapshot, &g.work, op.ID, op.Attempt, *op.RiverJobID, persistence.SourceStepProbe, persistence.SourceStepFingerprint)
		if err != nil {
			t.Fatal(err)
		}

		cfg.MetadataReader = matchingFixtureMetadataReader{}
		cfg.Cache = nil // Count actual computations even if a duplicate would hit the tool cache.
		runners[filepath.Join(g.work.InventoryPath, g.track.RelativePath)] = service.NewSourceAnalysisPreparer(cfg)
		return op
	}
	first, second := schedule(f), schedule(duplicate)
	var independent *persistence.Operation
	var idle analysisDispatchFixture
	if missing {
		// A third, already hashed copy has no delivery to retry when the owner disappears.
		idle = add(root, "idle/track.flac", "audio bytes")
		f.inventory.SetRiverInserter(openCleanupWorkerRiver(t, f.database.DB))
	} else {
		independent = schedule(add(f.root, "other/song.flac", "other audio"))
	}
	removed := make(chan struct{})
	hash := service.NewSourceAnalysisPreparer(service.SourceAnalysisPreparerConfig{})
	shared := sha256.Sum256([]byte("audio bytes"))
	f.worker.WithPreparer(workerGroupPreparingFunc(func(ctx context.Context, r service.SourceAnalysisPrepareRequest) service.SourceAnalysisPreparation {
		if r.Targets == service.SourceAnalysisTargetSHA256 {
			return hash.Prepare(ctx, r)
		}
		if r.ExistingSHA256 != nil && *r.ExistingSHA256 == shared {
			mu.Lock()
			calls[r.Targets]++
			mu.Unlock()
		}
		if missing && r.Targets != service.SourceAnalysisTargetMetadata {
			select {
			case <-removed:
			case <-ctx.Done():
				return service.SourceAnalysisPreparation{}
			}
		}
		runner := runners[filepath.Clean(r.ServerPath)]
		if runner == nil {
			t.Errorf("unexpected analysis input %q", r.ServerPath)
			return service.SourceAnalysisPreparation{}
		}
		return runner.Prepare(ctx, r)
	}))
	start := func(op *persistence.Operation) func() {
		t.Helper()
		// Keep River jobs scheduled and drive their real workers concurrently.
		row, err := f.client.JobGet(ctx, *op.RiverJobID)
		if err != nil {
			t.Fatal(err)
		}
		job := &river.Job[service.SourceAnalysisJobArgs]{JobRow: row, Args: service.SourceAnalysisJobArgs{OperationID: op.ID}}
		done := make(chan error, 1)
		go func() { done <- f.worker.Work(ctx, job) }()
		return func() {
			t.Helper()
			select {
			case err := <-done:
				var snooze *river.JobSnoozeError
				if errors.As(err, &snooze) {
					if _, err := f.database.ExecContext(ctx, "UPDATE source_root SET processing_mode='staged' WHERE id=?", duplicate.root.ID); err != nil {
						t.Fatal(err)
					}
					err = f.worker.Work(ctx, job)
				}
				if err != nil {
					t.Fatalf("analysis job %d: %v", row.ID, err)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
	}
	wait := func(ch <-chan struct{}, stage string) {
		t.Helper()
		select {
		case <-ch:
		case <-ctx.Done():
			t.Fatalf("%s: %v", stage, ctx.Err())
		}
	}
	finishFirst := start(first)
	wait(repo.committed, "owner SHA")
	finishSecond := start(second)
	wait(repo.linked, "copy SHA")
	id := f.requireLinkedVariant(t, ctx)
	if duplicate.requireLinkedVariant(t, ctx) != id || f.countVariants(t, ctx) != 1 {
		t.Fatal("copies did not share the committed variant")
	}
	if missing {
		if _, err := f.database.ExecContext(ctx, `UPDATE source_location SET media_variant_id=? WHERE id=?`, id, idle.track.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := f.database.ExecContext(ctx, `UPDATE source_analysis_step SET
 state=CASE WHEN step='sha256' THEN 'succeeded' ELSE 'not_requested' END,
 success_sha_variant_id=CASE WHEN step='sha256' THEN ?::bytea END,
 success_reuse_origin=CASE WHEN step='sha256' THEN 'executed' END
 WHERE work_id=?`, id, idle.work.ID); err != nil {
			t.Fatal(err)
		}
		release()
		wait(repo.metadata, "owner metadata")
		if err := os.Remove(filepath.Join(f.source, f.track.RelativePath)); err != nil {
			t.Fatal(err)
		}
		close(removed)
	} else {
		start(independent)()
		assertOperationStage(t, ctx, f.setup, independent.ID, "succeeded", service.SourceAnalysisStageApplying)
	}
	release()
	finishFirst()
	if missing {
		if countScanDispatchRows(t, ctx, f.database, `SELECT count(*) FROM source_analysis_step
 WHERE work_id=? AND execution_operation_id IS NULL AND
 ((step='sha256' AND state='succeeded' AND success_sha_variant_id=?) OR
 (step IN ('probe','metadata','fingerprint') AND state='pending'))`, idle.work.ID, id) != 4 {
			t.Fatal("idle copy did not retain SHA and receive the three pending steps")
		}
		if countScanDispatchRows(t, ctx, f.database, `SELECT count(*) FROM river_job WHERE kind=? AND queue=? AND args->>'root_id'=?`, persistence.SourceAnalysisRootWakeJobKind, PipelineDispatchQueue, idle.root.ID.String()) != 1 {
			t.Fatal("expected one analysis wake for the idle copy's root")
		}
	}
	finishSecond()
	assertOperationStage(t, ctx, f.setup, second.ID, "succeeded", service.SourceAnalysisStageApplying)
	if duplicate.requireLinkedVariant(t, ctx) != id {
		t.Fatal("copy lost the shared digest")
	}
	if countScanDispatchRows(t, ctx, f.database, `SELECT count(*) FROM media_variant v JOIN media_probe_result p USING(source_sha256) WHERE v.source_sha256=?`, id) != 1 {
		t.Fatal("expected one probe for both copies")
	}
	if missing {
		if countScanDispatchRows(t, ctx, f.database, "SELECT count(*) FROM source_analysis_work WHERE id=? AND invalidated_at IS NOT NULL", f.work.ID) != 1 {
			t.Fatal("missing owner is still current")
		}
		if countScanDispatchRows(t, ctx, f.database, "SELECT count(*) FROM media_variant v JOIN media_probe_result p USING(source_sha256) WHERE v.source_sha256=? AND p.applied_operation_id=?", id, second.ID) != 1 {
			t.Fatal("surviving copy did not finish the probe")
		}
		return
	}
	assertOperationStage(t, ctx, f.setup, first.ID, "succeeded", service.SourceAnalysisStageApplying)
	mu.Lock()
	defer mu.Unlock()
	for _, target := range []service.SourceAnalysisTarget{service.SourceAnalysisTargetProbe, service.SourceAnalysisTargetMetadata, service.SourceAnalysisTargetFingerprint} {
		if calls[target] != 1 {
			t.Errorf("shared digest target %d computed %d times", target, calls[target])
		}
	}
	if countScanDispatchRows(t, ctx, f.database, `SELECT count(*) FROM source_analysis_step a JOIN source_analysis_step b USING(step)
 WHERE a.work_id=? AND b.work_id=? AND a.state='succeeded' AND b.state='succeeded'
 AND ROW(a.success_sha_variant_id,a.success_probe_result_id,a.success_metadata_result_id,a.success_fingerprint_result_id)
 IS NOT DISTINCT FROM ROW(b.success_sha_variant_id,b.success_probe_result_id,b.success_metadata_result_id,b.success_fingerprint_result_id)`, f.work.ID, duplicate.work.ID) != 4 {
		t.Fatal("copies did not retain the same four successful selections")
	}
}
