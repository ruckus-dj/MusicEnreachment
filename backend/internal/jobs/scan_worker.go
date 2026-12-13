package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/provideractivity"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

// The safe reasons a failed source scan reports. An operator reads one of them
// on the operation, and none of them carries a path, an ffprobe diagnostic or
// any other internal detail.
const (
	scanSafeInvalidInput = "The source scan input is invalid. Start a new scan."
	scanSafeRootGone     = "The source root no longer exists."
	scanSafePath         = service.SourceScanDirectoryUnavailableReason
	scanSafeUnsupported  = "Windows UNC source roots are not supported yet. Configure a local drive path."
	scanSafeTool         = "The managed ffprobe is unavailable or failed verification. Repair the managed tools and retry the scan."
	scanSafeTraversal    = "The source directory could not be read completely. The previous inventory is unchanged."
	scanSafeApply        = "The verified scan could not be applied. The previous inventory is unchanged."
	// scanSafeInterrupted is the reason startup recovery records for a scan whose
	// process stopped before its generation was applied: the operation stays
	// retryable and the previous inventory is unchanged.
	scanSafeInterrupted = "The source scan was interrupted. Retry the scan."
)

// scanSucceededStage is the terminal stage of a scan whose generation is
// installed. The worker and startup recovery both report it, so a finished scan
// reads the same whether the process that applied it survived to say so.
const scanSucceededStage = "succeeded"

// scanWorkerRepository is the persistence contract of a scan worker: the
// traversal contract of the scan itself, plus the operation, the active tool
// installation and the atomic apply the worker drives after the traversal.
type scanWorkerRepository interface {
	service.SourceScanRepository
	scanDeliveryRepository
	GetOperation(context.Context, uuid.UUID) (*persistence.Operation, error)
	ReadSourceScanInputs(context.Context, persistence.SourceScanIdentityFence) (*persistence.SourceRoot, bool, error)
	ApplySourceEnumeration(context.Context, persistence.SourceEnumerationApply) error
	MarkSourceRootUnavailable(context.Context, persistence.SourceScanUnavailable) error
}

type scanDeliveryRepository interface {
	StartSourceScanDelivery(context.Context, uuid.UUID, int, int64) error
	SetSourceScanDeliveryStage(context.Context, uuid.UUID, int, int64, string) error
	FinishSourceScanDelivery(context.Context, uuid.UUID, int, int64, string, string, string) error
	FailSourceScanDelivery(context.Context, uuid.UUID, int, int64, string, string, deliverydiagnostic.Facts) error
}

type scanAnalysisDeliveryRepository interface {
	FinishSourceScanDeliveryWithAnalysis(context.Context, uuid.UUID, int, int64, string, persistence.RiverBatchInserter) error
}

// SourceScanWorker runs one queued scan of a source root. The River job carries
// only the durable operation ID; the worker reloads the snapshot and the root
// because the root can be edited between enqueue and execution.
type SourceScanWorker struct {
	river.WorkerDefaults[service.ScanSourceJobArgs]
	repository scanWorkerRepository
	analysis   persistence.RiverBatchInserter
}

// SetAnalysisBatchInserter wires transactional per-file enqueue at scan completion.
func (worker *SourceScanWorker) SetAnalysisBatchInserter(client persistence.RiverBatchInserter) {
	worker.analysis = client
}

func NewSourceScanWorker(repository scanWorkerRepository) *SourceScanWorker {
	return &SourceScanWorker{repository: repository}
}

// Work revalidates every precondition, walks the root, applies the verified
// snapshot in one transaction and marks the operation succeeded only after that
// commit. A delivery of an operation whose generation a previous delivery already
// applied finishes the operation without walking or applying it again. A failure
// before the traversal and a failed traversal or apply both leave the previous
// inventory untouched and fail the operation with a safe reason; the candidates
// of the failed attempt are dropped, so no partial snapshot survives it.
func (worker *SourceScanWorker) Work(ctx context.Context, job *river.Job[service.ScanSourceJobArgs]) (result error) {
	stopRead := provideractivity.ObserveExecution(ctx, provideractivity.StageReadingState)
	defer func() { stopRead(result) }()
	started := time.Now()
	operation, err := worker.repository.GetOperation(ctx, job.Args.OperationID)
	if err != nil {
		return err
	}
	if operation.Kind != service.SourceScanOperationKind {
		return fmt.Errorf("operation %s is not a source scan", operation.ID)
	}
	// A duplicate delivery of a job whose scan already reached a final state must
	// not walk the tree a second time.
	if operation.State == "succeeded" || operation.State == "failed" {
		return nil
	}
	if job.ID < 1 || operation.Attempt < 1 || operation.RiverJobID == nil || *operation.RiverJobID != job.ID {
		return fmt.Errorf("source scan delivery identity changed: %w", persistence.ErrSourceAnalysisStale)
	}
	delivery, ok := worker.repository.(scanDeliveryRepository)
	if !ok {
		return fmt.Errorf("source scan delivery fencing repository is unavailable")
	}
	if err := delivery.StartSourceScanDelivery(ctx, operation.ID, operation.Attempt, job.ID); err != nil {
		return err
	}
	if err := delivery.SetSourceScanDeliveryStage(ctx, operation.ID, operation.Attempt, job.ID, "reading_state"); err != nil {
		return err
	}
	snapshot, err := scanSourceSnapshot(operation)
	if err != nil {
		logSourceScanStage(ctx, operation, job.Attempt, "reading_state", "invalid_intent", started)
		return worker.fail(ctx, operation, service.SourceScanStageQueued, scanSafeInvalidInput, deliverydiagnostic.Facts{
			Reason: "invalid_input", Stage: deliverydiagnostic.StageReadingState, NextStep: deliverydiagnostic.NextCheckInputs,
		})
	}
	root, sha256Enabled, err := worker.repository.ReadSourceScanInputs(ctx, persistence.SourceScanIdentityFence{
		OperationID: operation.ID, RootID: snapshot.SourceRootID, ExpectedAttempt: operation.Attempt, ExpectedJobID: job.ID,
	})
	stopRead(err)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			logSourceScanStage(ctx, operation, job.Attempt, "reading_state", "root_missing", started)
			return worker.fail(ctx, operation, service.SourceScanStageQueued, scanSafeRootGone, deliverydiagnostic.Facts{
				Reason: "inputs_changed", Stage: deliverydiagnostic.StageReadingState, NextStep: deliverydiagnostic.NextCheckInputs,
			})
		}
		if errors.Is(err, persistence.ErrSourceAnalysisStale) {
			return nil
		}
		logSourceScanStage(ctx, operation, job.Attempt, "reading_state", "inputs_read_failed", started)
		return fmt.Errorf("read current source scan inputs: %w", err)
	}
	// The apply of this operation committed before the process stopped. The
	// operation's durable root target is sufficient to finish the delivery.
	if root.LastAppliedOperationID != nil && *root.LastAppliedOperationID == operation.ID {
		logSourceScanStage(ctx, operation, job.Attempt, "reading_state", "inventory_already_applied", started)
		return worker.finishApplied(ctx, operation, deliverydiagnostic.Facts{})
	}
	if errors.Is(sourcefs.ValidateRootPathSupport(root.ConfiguredPath), service.ErrUnsupportedSourceRoot) {
		logSourceScanStage(ctx, operation, job.Attempt, "reading_state", "unsupported_root", started)
		return worker.fail(ctx, operation, service.SourceScanStageQueued, scanSafeUnsupported, unsupportedScanRootFacts(deliverydiagnostic.StageReadingState))
	}
	logSourceScanStage(ctx, operation, job.Attempt, "reading_state", "ok", started)
	if err := delivery.SetSourceScanDeliveryStage(ctx, operation.ID, operation.Attempt, job.ID, service.SourceScanStageTraversing); err != nil {
		return err
	}
	started = time.Now()
	scan := service.NewSourceScan(worker.repository)
	request := service.SourceScanRequest{
		OperationID: operation.ID, RootID: root.ID, ExpectedConfiguredPath: root.ConfiguredPath,
		ExpectedAttempt: operation.Attempt, ExpectedJobID: job.ID,
	}
	stopScan := provideractivity.ObserveExecution(ctx, provideractivity.StageScanningSource)
	var traversalFacts deliverydiagnostic.Facts
	var observedScope string
	scopes, err := scan.EnumerateObserved(ctx, request, func(scope service.SourceEnumerationScope, cause error) {
		// Prefer a root-level observation, matching the scan's availability
		// decision. Otherwise retain the first unreadable scope encountered.
		if observedScope == "" || (scope.Kind == "root" && observedScope != "root") {
			observedScope = scope.Kind
			traversalFacts = describeScanTraversalCause(cause, true)
			if scope.Kind == "file" {
				traversalFacts.Role = deliverydiagnostic.RoleSourceFile
			}
		}
	})
	stopScan(err)
	if err != nil {
		if ctx.Err() != nil {
			logSourceScanStage(ctx, operation, job.Attempt, service.SourceScanStageTraversing, "interrupted", started)
			return ctx.Err()
		}
		if errors.Is(err, service.ErrSourceRootInaccessible) {
			logSourceScanStage(ctx, operation, job.Attempt, service.SourceScanStageTraversing, "root_inaccessible", started)
			if markErr := worker.recordUnavailableRoot(ctx, operation); markErr != nil {
				return markErr
			}
			return worker.fail(ctx, operation, service.SourceScanStageTraversing, scanSafePath, describeScanTraversalCause(err, true))
		}
		if errors.Is(err, service.ErrUnsupportedSourceRoot) {
			logSourceScanStage(ctx, operation, job.Attempt, service.SourceScanStageTraversing, "unsupported_root", started)
			return worker.fail(ctx, operation, service.SourceScanStageTraversing, scanSafeUnsupported, unsupportedScanRootFacts(deliverydiagnostic.StageScanningSource))
		}
		logSourceScanStage(ctx, operation, job.Attempt, service.SourceScanStageTraversing, "enumeration_failed", started)
		return worker.fail(ctx, operation, service.SourceScanStageTraversing, scanSafeTraversal, describeScanTraversalCause(err, false))
	}
	failureSafeError := ""
	reason := "ok"
	if len(scopes) > 0 {
		reason = "incomplete_enumeration"
		failureSafeError = scanSafeTraversal
		for _, scope := range scopes {
			if scope.Kind == "root" {
				reason = "root_inaccessible"
				failureSafeError = scanSafePath
				break
			}
		}
	}
	logSourceScanStage(ctx, operation, job.Attempt, service.SourceScanStageTraversing, reason, started)
	if err := delivery.SetSourceScanDeliveryStage(ctx, operation.ID, operation.Attempt, job.ID, service.SourceScanStageApplying); err != nil {
		return err
	}
	started = time.Now()
	stopApply := provideractivity.ObserveExecution(ctx, provideractivity.StageScanningSource)
	err = worker.repository.ApplySourceEnumeration(ctx, persistence.SourceEnumerationApply{
		OperationID: operation.ID, ExpectedConfiguredPath: root.ConfiguredPath,
		ExpectedAttempt: operation.Attempt, ExpectedJobID: job.ID, SHA256Enabled: sha256Enabled,
		Scopes: scopes, FailureSafeError: failureSafeError,
	})
	stopApply(err)
	if err != nil {
		if ctx.Err() != nil {
			logSourceScanStage(ctx, operation, job.Attempt, service.SourceScanStageApplying, "interrupted", started)
			return ctx.Err()
		}
		logSourceScanStage(ctx, operation, job.Attempt, service.SourceScanStageApplying, "inventory_commit_failed", started)
		facts := describeDeliveryCause(err)
		facts.FillMissing(deliverydiagnostic.Facts{
			Stage: deliverydiagnostic.StageSavingResult, Action: deliverydiagnostic.ActionPersistResult,
		})
		return worker.fail(ctx, operation, service.SourceScanStageApplying, scanSafeApply, facts)
	}
	logSourceScanStage(ctx, operation, job.Attempt, service.SourceScanStageApplying, reason, started)
	return worker.finishApplied(ctx, operation, traversalFacts)
}

func describeScanTraversalCause(err error, filesystemRead bool) deliverydiagnostic.Facts {
	facts := describeDeliveryCause(err)
	facts.FillMissing(deliverydiagnostic.Facts{Stage: deliverydiagnostic.StageScanningSource})
	switch {
	case errors.Is(err, fs.ErrPermission):
		facts.Reason = deliverydiagnostic.ReasonPermissionDenied
		facts.NextStep = deliverydiagnostic.NextCheckPermissions
	case errors.Is(err, fs.ErrNotExist):
		facts.NextStep = deliverydiagnostic.NextCheckInputs
	}
	if filesystemRead && facts.Reason == "reason_unknown" {
		facts.Reason = "filesystem_error"
	}
	return facts
}

func unsupportedScanRootFacts(stage deliverydiagnostic.Stage) deliverydiagnostic.Facts {
	return deliverydiagnostic.Facts{Reason: "invalid_input", Stage: stage, NextStep: deliverydiagnostic.NextCheckInputs}
}

func logSourceScanStage(ctx context.Context, operation *persistence.Operation, riverAttempt int, stage, reason string, started time.Time) {
	level := slog.LevelDebug
	if reason != "ok" && reason != "inventory_already_applied" {
		level = slog.LevelWarn
	}
	slog.Log(ctx, level, "source scan stage",
		"operation_id", operation.ID, "source_root_id", operation.TargetSourceRootID,
		"application_attempt", operation.Attempt, "job_id", scanOperationJobID(operation), "attempt", riverAttempt,
		"stage", stage, "reason", reason, "duration_ms", time.Since(started).Milliseconds())
}

// finishApplied reloads the outcome committed with the enumeration. An
// incomplete traversal records its failure without publishing inventory, so
// recovery must not infer success from that outcome alone.
func (worker *SourceScanWorker) finishApplied(ctx context.Context, delivery *persistence.Operation, traversalFacts deliverydiagnostic.Facts) error {
	operation, err := worker.repository.GetOperation(ctx, delivery.ID)
	if err != nil {
		return err
	}
	if operation.Attempt != delivery.Attempt || scanOperationJobID(operation) != scanOperationJobID(delivery) {
		return fmt.Errorf("finish applied source scan: %w", persistence.ErrSourceAnalysisStale)
	}
	if operation.SafeError != nil && *operation.SafeError != "" {
		// Recovery or direct fixtures may have only the durable failure text.
		// That text establishes failure, but cannot classify its cause.
		traversalFacts.FillMissing(deliverydiagnostic.Facts{Stage: deliverydiagnostic.StageScanningSource})
		return worker.fail(ctx, operation, service.SourceScanStageTraversing, *operation.SafeError, traversalFacts)
	}
	if worker.analysis == nil {
		return worker.repository.FinishSourceScanDelivery(
			ctx, operation.ID, operation.Attempt, scanOperationJobID(operation), "succeeded", scanSucceededStage, "",
		)
	}
	batch, ok := worker.repository.(scanAnalysisDeliveryRepository)
	if !ok {
		return fmt.Errorf("source scan batch admission repository is unavailable")
	}
	return batch.FinishSourceScanDeliveryWithAnalysis(
		ctx, operation.ID, operation.Attempt, scanOperationJobID(operation), scanSucceededStage, worker.analysis,
	)
}

// scanSourceSnapshot decodes the durable snapshot and confirms it describes the
// operation itself, so a job whose snapshot does not match its row fails instead
// of scanning a root the operation does not own.
func scanSourceSnapshot(operation *persistence.Operation) (service.ScanSourceSnapshot, error) {
	var snapshot service.ScanSourceSnapshot
	if operation.TargetSourceRootID == nil {
		return snapshot, fmt.Errorf("scan operation has no target source root")
	}
	if err := json.Unmarshal(operation.InputSnapshot, &snapshot); err != nil {
		return snapshot, fmt.Errorf("decode scan snapshot: %w", err)
	}
	if snapshot.SchemaVersion != service.SourceScanSnapshotVersion || snapshot.SourceRootID != *operation.TargetSourceRootID {
		return snapshot, fmt.Errorf("scan snapshot does not describe its operation")
	}
	return snapshot, nil
}

// fail drops the candidates of the failed attempt and records the safe reason on
// the operation. The cleanup ignores a cancellation that outlived the failure;
// the operation transition needs a live context, so a canceled scan leaves the
// operation for the River retry instead of marking it failed.
func (worker *SourceScanWorker) fail(ctx context.Context, operation *persistence.Operation, stage, safe string, facts deliverydiagnostic.Facts) error {
	facts.FillMissing(deliverydiagnostic.Facts{
		Reason: "reason_unknown", Role: deliverydiagnostic.RoleSource,
		Impact: deliverydiagnostic.ImpactFailed, NextStep: deliverydiagnostic.NextInspectLogs,
	})
	return worker.repository.FailSourceScanDelivery(context.WithoutCancel(ctx), operation.ID, operation.Attempt, scanOperationJobID(operation), stage, safe, facts)
}

// recordUnavailableRoot records a root-level traversal observation without
// allowing a stale delivery to overwrite a newer successful scan.
func (worker *SourceScanWorker) recordUnavailableRoot(ctx context.Context, operation *persistence.Operation) error {
	if err := worker.repository.MarkSourceRootUnavailable(ctx, persistence.SourceScanUnavailable{
		OperationID: operation.ID, SafeError: scanSafePath,
		ExpectedAttempt: operation.Attempt, ExpectedJobID: scanOperationJobID(operation),
	}); err != nil {
		return fmt.Errorf("record the unavailable source root: %w", err)
	}
	return nil
}

func scanOperationJobID(operation *persistence.Operation) int64 {
	if operation == nil || operation.RiverJobID == nil {
		return 0
	}
	return *operation.RiverJobID
}

var _ river.Worker[service.ScanSourceJobArgs] = (*SourceScanWorker)(nil)
