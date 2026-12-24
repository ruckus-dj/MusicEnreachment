//go:build integration

package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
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
		t.Fatalf("media variants after the first analysis = %d, want the canonical SHA/probe identity", variants)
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
	var failedSHA uuid.UUID
	if err := fixture.database.NewRaw(`SELECT success_sha_variant_id FROM source_analysis_step WHERE work_id=? AND step='sha256'`, fixture.work.ID).Scan(ctx, &failedSHA); err != nil {
		t.Fatalf("read SHA identity after failed probe: %v", err)
	}
	if failedVariant != failedSHA || failedVariant == firstVariant {
		t.Fatalf("linked variant after failed probe = %s, want fresh SHA identity %s, not previous %s", failedVariant, failedSHA, firstVariant)
	}
	if variants := fixture.countVariants(t, ctx); variants != 2 {
		t.Fatalf("media variants after the failure = %d, want previous probe and fresh SHA identities", variants)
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
		t.Fatalf("media variants after the retry = %d, want the canonical SHA/probe identity", variants)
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
		t.Fatalf("media variants after the failed apply = %d, want the canonical SHA/probe identity", variants)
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

func requireLinkedCanonicalSHAIdentity(t *testing.T, ctx context.Context, fixture analysisDispatchFixture, linked uuid.UUID) {
	t.Helper()
	var canonical uuid.UUID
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
