package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/filedecision"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/provideractivity"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

type installRepository interface {
	GetOperation(context.Context, uuid.UUID) (*persistence.Operation, error)
	GetInstallation(context.Context, uuid.UUID) (*persistence.ToolInstallation, error)
	FinalizeInstallation(context.Context, uuid.UUID, int, int64, uuid.UUID, string, string, string, string, tools.VerificationResult, time.Time) (bool, error)
	FailInstallationDelivery(context.Context, uuid.UUID, int, int64, uuid.UUID, string, string) (bool, error)
}

type installFailureDiagnosticRepository interface {
	FailInstallationDeliveryWithDiagnostic(context.Context, uuid.UUID, int, int64, uuid.UUID, string, string, deliverydiagnostic.Facts) (bool, bool, error)
}

type installCatalog interface {
	Resolve(context.Context, tools.PackageKind, tools.Platform, string) (tools.Release, error)
	Download(context.Context, tools.PackageKind, tools.Platform, string, string, io.Writer, func(int64)) (tools.Artifact, int64, error)
	Checksum(context.Context, tools.PackageKind, tools.Platform, string, string) (string, error)
}

type setupSettings interface {
	GetToolsDirectory(context.Context) (string, bool, error)
}

type toolsExecutionInputsReader interface {
	ReadToolsExecutionInputs(context.Context, *uuid.UUID, string, string) (persistence.ToolsExecutionInputs, error)
}

type toolsExecutionLeaser interface {
	WithToolsExecutionLease(context.Context, uuid.UUID, func(context.Context) error) error
}

type InstallationWorker struct {
	river.WorkerDefaults[service.OperationJobArgs]
	repository installRepository
	operations *service.Operations
	catalog    installCatalog
	settings   setupSettings
	platform   tools.Platform
	lifecycle  *tools.Lifecycle
	moveWorker *MoveWorker
	inputs     toolsExecutionInputsReader
}

func NewInstallationWorker(repository installRepository, operations *service.Operations, catalog installCatalog, runtimeSettings setupSettings, platform tools.Platform, lifecycle *tools.Lifecycle) *InstallationWorker {
	if lifecycle == nil {
		lifecycle = tools.NewLifecycle(nil)
	}
	return &InstallationWorker{
		repository: repository, operations: operations, catalog: catalog,
		settings: runtimeSettings, platform: platform, lifecycle: lifecycle,
	}
}

func (worker *InstallationWorker) SetMoveWorker(moveWorker *MoveWorker) {
	worker.moveWorker = moveWorker
}

// SetExecutionInputsReader binds the consistent database read at composition.
func (worker *InstallationWorker) SetExecutionInputsReader(reader toolsExecutionInputsReader) {
	worker.inputs = reader
}

// Managed archives can take longer to download than River's default minute.
// Leave room for the catalog's download timeout and for verification/extraction.
func (*InstallationWorker) Timeout(*river.Job[service.OperationJobArgs]) time.Duration {
	return 40 * time.Minute
}

func (worker *InstallationWorker) Work(ctx context.Context, job *river.Job[service.OperationJobArgs]) (result error) {
	if job == nil || job.JobRow == nil || job.Args.OperationID == uuid.Nil || job.ID < 1 {
		return errors.New("tools execution delivery identity is incomplete")
	}
	operationID := job.Args.OperationID
	started := time.Now()
	defer func() {
		logMaintenanceStage(ctx, "tools operation", operationID, job.ID, job.Attempt, "delivery", started, result)
		if result != nil {
			safe := "tools operation delivery did not finish"
			switch {
			case errors.Is(result, errMissingMoveRestoreLease):
				safe = errMissingMoveRestoreLease.Error()
			case errors.Is(result, errAmbiguousToolTarget):
				safe = errAmbiguousToolTarget.Error()
			case errors.Is(result, context.DeadlineExceeded):
				safe = "tools operation timed out"
			case errors.Is(result, context.Canceled):
				safe = "tools operation was cancelled"
			}
			result = maintenanceDeliveryError{safe, result}
		}
	}()
	if repository, ok := worker.repository.(toolsExecutionLeaser); ok {
		return repository.WithToolsExecutionLease(ctx, operationID, func(ctx context.Context) error {
			return worker.workDelivery(ctx, job)
		})
	}
	return worker.workDelivery(ctx, job)
}

func (worker *InstallationWorker) workDelivery(ctx context.Context, job *river.Job[service.OperationJobArgs]) (result error) {
	operationID := job.Args.OperationID
	operation, err := worker.repository.GetOperation(ctx, operationID)
	if err != nil {
		return err
	}
	if operation.Kind != "install" && operation.Kind != "move_tools_root" {
		return fmt.Errorf("operation is not a tools operation")
	}
	admissionState, admissionStage := operation.State, operation.Stage
	claimed, err := worker.operations.ClaimToolsExecutionDelivery(ctx, operation, job.ID)
	if err != nil || !claimed {
		return err
	}
	claimedOperation := operation
	unlock := lockInstallationExecution(operationID)
	defer unlock()
	defer func() {
		if result == nil {
			result = worker.operations.ReleaseToolsExecutionDelivery(context.WithoutCancel(ctx), claimedOperation, job.ID)
			return
		}
		var recoveryIssue error
		switch {
		case errors.Is(result, errAmbiguousToolTarget):
			recoveryIssue = errAmbiguousToolTarget
		case errors.Is(result, errMissingMoveRestoreLease):
			recoveryIssue = errMissingMoveRestoreLease
		}
		if recoveryIssue != nil {
			if repository, ok := worker.repository.(interface {
				RecordToolsExecutionIssue(context.Context, uuid.UUID, int, int64, string, string) error
			}); ok {
				result = errors.Join(result, repository.RecordToolsExecutionIssue(context.WithoutCancel(ctx),
					claimedOperation.ID, claimedOperation.Attempt, job.ID, claimedOperation.Kind, recoveryIssue.Error()))
			}
		}
		if repository, ok := worker.repository.(interface {
			AbandonToolsExecutionDelivery(context.Context, uuid.UUID, int, int64, string) error
		}); ok {
			result = errors.Join(result, repository.AbandonToolsExecutionDelivery(context.WithoutCancel(ctx), claimedOperation.ID, claimedOperation.Attempt, job.ID, claimedOperation.Kind))
		}
	}()
	operation, err = worker.repository.GetOperation(ctx, operationID)
	if err != nil {
		return err
	}
	if operation.Kind == "move_tools_root" {
		if worker.moveWorker == nil {
			return fmt.Errorf("tools root move worker is unavailable")
		}
		operation.State, operation.Stage = admissionState, admissionStage
		stopMove := provideractivity.ObserveExecution(ctx, provideractivity.StageMovingTools)
		defer func() { stopMove(result) }()
		return worker.moveWorker.Work(ctx, operation)
	}
	if operation.Kind != "install" {
		return fmt.Errorf("operation is not an installation")
	}
	if operation.State == "succeeded" || operation.State == "failed" {
		stopCleanup := provideractivity.ObserveExecution(ctx, provideractivity.StageCleaningUp)
		defer func() { stopCleanup(result) }()
		return worker.cleanupTerminalInstallation(ctx, operation)
	}
	if operation.TargetInstallationID == nil {
		return fmt.Errorf("operation is not an installation")
	}
	if admissionState == "queued" {
		// The claim has durably moved the row to running. Retain the pre-claim
		// state locally because queued-retry publication recovery differs from
		// recovery of an interrupted running delivery.
		operation.State, operation.Stage = admissionState, admissionStage
	}
	readStarted := time.Now()
	stopRead := provideractivity.ObserveExecution(ctx, provideractivity.StageReadingState)
	installation, root, exists, err := worker.readCurrentInputs(ctx, *operation.TargetInstallationID)
	stopRead(err)
	logMaintenanceStage(ctx, "tool installation", operation.ID, job.ID, job.Attempt, "read_state", readStarted, err)
	if err != nil {
		return err
	}
	stopInstall := provideractivity.ObserveExecution(ctx, provideractivity.StageInstallingTool)
	defer func() { stopInstall(result) }()
	var snapshot service.InstallInputSnapshot
	if err := json.Unmarshal(operation.InputSnapshot, &snapshot); err != nil {
		return worker.fail(ctx, operation, installation, "resolve", err)
	}
	if !validInstallSnapshot(snapshot, installation, worker.platform) {
		return worker.fail(ctx, operation, installation, "resolve", fmt.Errorf("installation snapshot does not match target"))
	}
	if _, err := validatedInstallToolsRoot(snapshot); err != nil {
		return worker.fail(ctx, operation, installation, "resolve", err)
	}
	if !exists || root == "" {
		return worker.failWithStaleRoot(ctx, operation, installation, snapshot.ToolsRoot, "The configured tools directory is unavailable.")
	}
	if root != snapshot.ToolsRoot {
		return worker.failWithStaleRoot(ctx, operation, installation, snapshot.ToolsRoot, "The tools directory changed since this installation was queued. Start a new installation.")
	}

	if installation.State == "ready" {
		verified, err := confirmReadyInstallation(ctx, worker.lifecycle, root, installation, worker.platform.GOOS)
		if err != nil {
			return worker.failWithStaging(ctx, operation, installation, "verify", err, snapshot.ToolsRoot)
		}
		if installation.Version != verified.Version {
			return worker.failWithStaging(ctx, operation, installation, "verify", fmt.Errorf("ready installation canonical version changed"), snapshot.ToolsRoot)
		}
		return worker.finish(ctx, operation, installation, root, snapshot, verified)
	}
	staging, err := tools.EnsureOperationStaging(root, operation.ID)
	if err != nil {
		return err
	}
	publication, err := loadInstallPublication(staging, operation, installation, snapshot, root, worker.platform.GOOS)
	if err != nil {
		return err
	}
	if publication != nil {
		if operation.State == "queued" {
			if err := worker.retireQueuedInstallStaging(ctx, operation, installation, root, staging, publication); err != nil {
				return err
			}
			staging, err = tools.EnsureOperationStaging(root, operation.ID)
			if err != nil {
				return err
			}
		} else {
			return worker.resumeInstallPublication(ctx, operation, installation, snapshot, root, staging, publication)
		}
	}
	if operation.State == "queued" {
		if err := refuseUnjournaledInstallBackups(staging); err != nil {
			return err
		}
		if err := tools.CleanupOperationStaging(root, operation.ID); err != nil {
			return err
		}
	}
	if installation.State == "failed" && operation.State == "running" {
		return worker.fail(ctx, operation, installation, operation.Stage, fmt.Errorf("installation target is failed"))
	}
	if err := worker.operations.RunningForDelivery(ctx, operation, "resolve"); err != nil {
		return err
	}
	resolveStarted := time.Now()
	release, err := worker.catalog.Resolve(ctx, snapshot.PackageKind, worker.platform, snapshot.ReleaseIdentity)
	logMaintenanceStage(ctx, "tool installation", operation.ID, job.ID, job.Attempt, "resolve", resolveStarted, err)
	if err != nil {
		return worker.failWithStaging(ctx, operation, installation, "resolve", err, snapshot.ToolsRoot)
	}
	if !artifactIdentitiesMatch(snapshot.ArtifactIdentities, release.Artifacts) {
		return worker.failWithStaging(ctx, operation, installation, "resolve", fmt.Errorf("upstream artifact identity changed"), snapshot.ToolsRoot)
	}

	staging, err = tools.ResetOperationStaging(root, operation.ID)
	if err != nil {
		return worker.failWithStaging(ctx, operation, installation, "download", err, snapshot.ToolsRoot)
	}
	archivePaths := make([]string, 0, len(snapshot.ArtifactIdentities))
	var downloadedBytes int64
	for index, identity := range snapshot.ArtifactIdentities {
		if err := worker.operations.RunningForDelivery(ctx, operation, "download"); err != nil {
			return err
		}
		archivePath := filepath.Join(staging, fmt.Sprintf("artifact-%d", index))
		archive, err := os.OpenFile(archivePath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return worker.failWithStaging(ctx, operation, installation, "download", err, snapshot.ToolsRoot)
		}
		lastProgress := int64(0)
		downloadStarted := time.Now()
		artifact, count, downloadErr := worker.catalog.Download(ctx, snapshot.PackageKind, worker.platform, snapshot.ReleaseIdentity, identity.Name, archive, func(current int64) {
			if current-lastProgress >= 1<<20 {
				lastProgress = current
				_ = worker.operations.ProgressForDelivery(ctx, operation, "download", downloadedBytes+current, nil)
			}
		})
		reason := "ok"
		switch {
		case errors.Is(downloadErr, context.DeadlineExceeded):
			reason = "download_deadline"
		case errors.Is(downloadErr, context.Canceled):
			reason = "cancelled"
		case downloadErr != nil:
			reason = "download_failed"
		}
		slog.DebugContext(ctx, "tool installation download completed", "operation_id", operation.ID,
			"installation_id", installation.ID, "job_id", job.ID, "attempt", job.Attempt,
			"stage", "download", "reason", reason, "duration_ms", time.Since(downloadStarted).Milliseconds())
		closeErr := archive.Close()
		if downloadErr != nil {
			return worker.failWithStaging(ctx, operation, installation, "download", downloadErr, snapshot.ToolsRoot)
		}
		if closeErr != nil {
			return worker.failWithStaging(ctx, operation, installation, "download", closeErr, snapshot.ToolsRoot)
		}
		if artifact.Name != identity.Name {
			return worker.failWithStaging(ctx, operation, installation, "resolve", fmt.Errorf("resolved artifact identity changed"), snapshot.ToolsRoot)
		}
		checksumStarted := time.Now()
		checksum, err := worker.catalog.Checksum(ctx, snapshot.PackageKind, worker.platform, snapshot.ReleaseIdentity, identity.Name)
		logMaintenanceStage(ctx, "tool installation", operation.ID, job.ID, job.Attempt, "read_checksum", checksumStarted, err)
		if err != nil {
			return worker.failWithStaging(ctx, operation, installation, "verify", err, snapshot.ToolsRoot)
		}
		if identity.ChecksumSHA256 != "" && checksum != identity.ChecksumSHA256 {
			return worker.failWithStaging(ctx, operation, installation, "verify", fmt.Errorf("published checksum identity changed"), snapshot.ToolsRoot)
		}
		if identity.ChecksumAvailable && checksum == "" {
			return worker.failWithStaging(ctx, operation, installation, "verify", fmt.Errorf("published checksum is unavailable"), snapshot.ToolsRoot)
		}
		verifyStarted := time.Now()
		err = tools.VerifySHA256(archivePath, checksum)
		logMaintenanceStage(ctx, "tool installation", operation.ID, job.ID, job.Attempt, "verify_checksum", verifyStarted, err)
		if err != nil {
			return worker.failWithStaging(ctx, operation, installation, "verify", err, snapshot.ToolsRoot)
		}
		downloadedBytes += count
		_ = worker.operations.ProgressForDelivery(ctx, operation, "download", downloadedBytes, nil)
		archivePaths = append(archivePaths, archivePath)
	}

	if err := worker.operations.RunningForDelivery(ctx, operation, "extract"); err != nil {
		return err
	}
	extracted := filepath.Join(staging, "extracted")
	if err := os.Mkdir(extracted, 0o700); err != nil {
		return worker.failWithStaging(ctx, operation, installation, "extract", err, snapshot.ToolsRoot)
	}
	extractStarted := time.Now()
	for index, archivePath := range archivePaths {
		name := snapshot.ArtifactIdentities[index].Name
		switch {
		case strings.HasSuffix(name, ".zip"):
			err = tools.ExtractZip(archivePath, extracted)
		case strings.HasSuffix(name, ".tar.xz"):
			err = tools.ExtractTarXz(archivePath, extracted)
		case strings.HasSuffix(name, ".tar.gz"):
			err = tools.ExtractTarGzip(archivePath, extracted)
		default:
			err = fmt.Errorf("unsupported archive format")
		}
		if err != nil {
			logMaintenanceStage(ctx, "tool installation", operation.ID, job.ID, job.Attempt, "extract", extractStarted, err)
			return worker.failWithStaging(ctx, operation, installation, "extract", err, snapshot.ToolsRoot)
		}
	}
	logMaintenanceStage(ctx, "tool installation", operation.ID, job.ID, job.Attempt, "extract", extractStarted, nil)

	if err := worker.operations.RunningForDelivery(ctx, operation, "materialize"); err != nil {
		return err
	}
	candidateRoot := filepath.Join(staging, "candidate")
	materializeStarted := time.Now()
	_, _, err = worker.lifecycle.MaterializeVerified(ctx, extracted, candidateRoot, snapshot.PackageKind, snapshot.ReleaseIdentity, tools.MaterializeOptions{
		GOOS: worker.platform.GOOS, GOARCH: worker.platform.GOARCH,
		Progress: func(copied int64) {
			_ = worker.operations.ProgressForDelivery(ctx, operation, "materialize", downloadedBytes+copied, nil)
		},
	})
	logMaintenanceStage(ctx, "tool installation", operation.ID, job.ID, job.Attempt, "materialize", materializeStarted, err)
	if err != nil {
		return worker.failWithStaging(ctx, operation, installation, "materialize", err, snapshot.ToolsRoot)
	}
	publication, err = prepareInstallPublication(staging, operation, installation, snapshot, root, worker.platform.GOOS)
	if err != nil {
		return worker.failWithStaging(ctx, operation, installation, "materialize", err, snapshot.ToolsRoot)
	}
	return worker.resumeInstallPublication(ctx, operation, installation, snapshot, root, staging, publication)
}

func (worker *InstallationWorker) readCurrentInputs(ctx context.Context, installationID uuid.UUID) (*persistence.ToolInstallation, string, bool, error) {
	if worker.inputs != nil {
		inputs, err := worker.inputs.ReadToolsExecutionInputs(ctx, &installationID, worker.platform.GOOS, worker.platform.GOARCH)
		if err != nil {
			return nil, "", false, err
		}
		if len(inputs.Installations) != 1 {
			return nil, "", false, errors.New("confirmed installation target is unavailable")
		}
		return &inputs.Installations[0], inputs.ToolsRoot, inputs.ToolsRoot != "", nil
	}
	installation, err := worker.repository.GetInstallation(ctx, installationID)
	if err != nil {
		return nil, "", false, err
	}
	root, exists, err := worker.settings.GetToolsDirectory(ctx)
	return installation, root, exists, err
}

func (worker *InstallationWorker) failWithStaleRoot(ctx context.Context, operation *persistence.Operation, installation *persistence.ToolInstallation, pinnedRoot, safe string) error {
	staging := filepath.Join(pinnedRoot, ".staging", operation.ID.String())
	_, evidenceErr := os.Lstat(installPublicationPath(staging))
	if operationStageAfterRetries(operation.Stage) == "files_materialized" || !os.IsNotExist(evidenceErr) {
		return filedecision.WithKind(
			errors.New("installation root changed while filesystem recovery is required"),
			filedecision.RecoveryRequired,
		)
	}
	if err := refuseUnjournaledInstallBackups(staging); err != nil {
		return err
	}
	facts := deliverydiagnostic.Facts{
		Reason: "inputs_changed", Action: deliverydiagnostic.ActionInstallTool, Stage: deliverydiagnostic.StageReadingState,
		Role: deliverydiagnostic.RoleTool, Impact: deliverydiagnostic.ImpactFailed,
		RetryCondition: deliverydiagnostic.RetryInputsRefreshed, NextStep: deliverydiagnostic.NextCheckInputs,
	}
	changed, err := worker.failInstallationDelivery(ctx, operation, installation, "read_state", safe, facts)
	if changed {
		worker.operations.Notify(operation.ID)
		return filedecision.WithKind(
			tools.CleanupOperationStaging(pinnedRoot, operation.ID),
			filedecision.RefusedBeforeMutation,
		)
	}
	return filedecision.WithKind(err, filedecision.RefusedBeforeMutation)
}

func (worker *InstallationWorker) finish(ctx context.Context, operation *persistence.Operation, installation *persistence.ToolInstallation, root string, snapshot service.InstallInputSnapshot, verification tools.VerificationResult) error {
	activeSetting := settings.ActiveFFmpegInstallationKey
	if snapshot.PackageKind == tools.PackageFPCalc {
		activeSetting = settings.ActiveFPCalcInstallationKey
	}
	verifiedAt := time.Now().UTC()
	if installation.VerifiedAt != nil {
		verifiedAt = *installation.VerifiedAt
	}
	if operation.RiverJobID == nil {
		return fmt.Errorf("finalize installation: River job identity is unavailable")
	}
	finalized, err := worker.repository.FinalizeInstallation(ctx, operation.ID, operation.Attempt, *operation.RiverJobID,
		installation.ID, string(snapshot.PackageKind), worker.platform.GOOS, worker.platform.GOARCH,
		activeSetting, verification, verifiedAt)
	if err != nil {
		return err
	}
	if !finalized {
		// Staging is shared by retries; a stale delivery cannot safely remove it.
		return nil
	}
	worker.operations.Notify(operation.ID)
	return filedecision.WithKind(tools.CleanupOperationStaging(root, operation.ID), filedecision.CompletedCleanupOutstanding)
}

func (worker *InstallationWorker) fail(ctx context.Context, operation *persistence.Operation, installation *persistence.ToolInstallation, stage string, cause error) error {
	return worker.failWithStaging(ctx, operation, installation, stage, cause, "")
}

func (worker *InstallationWorker) failWithStaging(ctx context.Context, operation *persistence.Operation, installation *persistence.ToolInstallation, stage string, cause error, root string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if operation.RiverJobID == nil || operation.TargetInstallationID == nil || *operation.TargetInstallationID != installation.ID {
		return fmt.Errorf("fail installation delivery: immutable delivery target is unavailable")
	}
	reason, safe := "stage_failed", safeInstallationError(stage)
	if errors.Is(cause, context.DeadlineExceeded) {
		reason, safe = "stage_deadline", "The tool installation step timed out. Retry the operation."
	}
	facts := toolOperationFailureFacts(cause, deliverydiagnostic.ActionInstallTool, deliverydiagnostic.StageInstallingTool)
	changed, err := worker.failInstallationDelivery(ctx, operation, installation, stage, safe, facts)
	if err != nil {
		return fmt.Errorf("mark installation delivery failed: %w", err)
	}
	if changed {
		slog.WarnContext(ctx, "tool installation failed", "operation_id", operation.ID, "installation_id", installation.ID,
			"application_attempt", operation.Attempt, "job_id", *operation.RiverJobID, "stage", stage, "reason", reason)
		worker.operations.Notify(operation.ID)
		if root != "" {
			if err := tools.CleanupOperationStaging(root, operation.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

func (worker *InstallationWorker) failInstallationDelivery(ctx context.Context, operation *persistence.Operation, installation *persistence.ToolInstallation, stage, safe string, facts deliverydiagnostic.Facts) (bool, error) {
	if operation.RiverJobID == nil || operation.TargetInstallationID == nil || *operation.TargetInstallationID != installation.ID {
		return false, fmt.Errorf("fail installation delivery: immutable delivery target is unavailable")
	}
	jobID := *operation.RiverJobID
	if _, stamped := deliverydiagnostic.ExecutionStampFromContext(ctx); !stamped {
		return worker.repository.FailInstallationDelivery(ctx, operation.ID, operation.Attempt, jobID, installation.ID, stage, safe)
	}
	repository, ok := worker.repository.(installFailureDiagnosticRepository)
	if !ok {
		return false, fmt.Errorf("terminal installation diagnostic settlement is unavailable")
	}
	changed, diagnosticCommitted, err := repository.FailInstallationDeliveryWithDiagnostic(ctx, operation.ID, operation.Attempt, jobID, installation.ID, stage, safe, facts)
	if err != nil {
		return false, err
	}
	if changed && diagnosticCommitted {
		deliverydiagnostic.ReportCommittedFailure(ctx, facts)
	}
	return changed, nil
}

func toolOperationFailureFacts(cause error, action deliverydiagnostic.Action, stage deliverydiagnostic.Stage) deliverydiagnostic.Facts {
	facts := describeDeliveryCause(cause)
	facts.Impact = deliverydiagnostic.ImpactFailed
	facts.FillMissing(deliverydiagnostic.Facts{
		Action: action, Stage: stage, Role: deliverydiagnostic.RoleTool,
		NextStep: deliverydiagnostic.NextInspectLogs,
	})
	return facts.Safe()
}

func (worker *InstallationWorker) cleanupTerminalInstallation(ctx context.Context, operation *persistence.Operation) (result error) {
	if operation.State == "succeeded" {
		defer func() { result = filedecision.WithKind(result, filedecision.CompletedCleanupOutstanding) }()
	}
	if operation.TargetInstallationID == nil {
		return nil
	}
	installation, err := worker.repository.GetInstallation(ctx, *operation.TargetInstallationID)
	if err != nil {
		return nil
	}
	var snapshot service.InstallInputSnapshot
	if err := json.Unmarshal(operation.InputSnapshot, &snapshot); err != nil || !validInstallSnapshot(snapshot, installation, worker.platform) {
		return nil
	}
	root, err := validatedInstallToolsRoot(snapshot)
	if err != nil {
		return nil
	}
	staging := filepath.Join(root, ".staging", operation.ID.String())
	publication, err := loadInstallPublication(staging, operation, installation, snapshot, root, worker.platform.GOOS)
	if err != nil {
		return err
	}
	if publication != nil {
		if operation.State == "succeeded" {
			return tools.CleanupOperationStaging(root, operation.ID)
		}
		if err := worker.rollbackInstallFiles(ctx, root, staging, publication); err != nil {
			return err
		}
		if err := os.Remove(installPublicationPath(staging)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if err := refuseUnjournaledInstallBackups(staging); err != nil {
		return err
	}
	// A failed operation without a publication journal can own only private
	// archives/candidate files. Backups without their journal are never inferred.
	return tools.CleanupOperationStaging(root, operation.ID)
}

func (worker *InstallationWorker) retireQueuedInstallStaging(ctx context.Context, operation *persistence.Operation, installation *persistence.ToolInstallation, root, staging string, publication *installPublication) error {
	publication.Mode = "rollback"
	if err := saveInstallPublication(staging, publication); err != nil {
		return err
	}
	if err := worker.rollbackInstallFiles(ctx, root, staging, publication); err != nil {
		return err
	}
	if err := os.Remove(installPublicationPath(staging)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return tools.CleanupOperationStaging(root, operation.ID)
}

func validInstallSnapshot(snapshot service.InstallInputSnapshot, installation *persistence.ToolInstallation, platform tools.Platform) bool {
	return snapshot.SchemaVersion == 2 && snapshot.ToolsRoot != "" && snapshot.PackageKind == tools.PackageKind(installation.PackageKind) &&
		snapshot.SourceName == installation.SourceName && snapshot.ReleaseIdentity == installation.ReleaseIdentity &&
		platform.GOOS == installation.PlatformGOOS && platform.GOARCH == installation.PlatformGOARCH
}

func validatedInstallToolsRoot(snapshot service.InstallInputSnapshot) (string, error) {
	if _, err := settings.NormalizePath(snapshot.ToolsRoot); err != nil {
		return "", fmt.Errorf("installation snapshot has an invalid tools root: %w", err)
	}
	return snapshot.ToolsRoot, nil
}

func safeInstallationError(stage string) string {
	stage = strings.TrimPrefix(stage, "retry:")
	switch stage {
	case "resolve":
		return "The selected tool release is no longer available."
	case "download":
		return "The tool download failed. Retry the operation."
	case "verify":
		return "The downloaded tool package failed verification."
	case "extract":
		return "The downloaded tool package could not be safely extracted."
	case "materialize":
		return "The verified tools could not be installed in the tools directory."
	default:
		return "The tool installation failed. Retry the operation."
	}
}

func artifactIdentitiesMatch(expected []service.InstallArtifactIdentity, actual []tools.Artifact) bool {
	if len(expected) != len(actual) {
		return false
	}
	for _, identity := range expected {
		found := false
		for _, artifact := range actual {
			if artifact.Name == identity.Name {
				if identity.ChecksumSHA256 != "" && identity.ChecksumSHA256 != artifact.ChecksumSHA256 {
					return false
				}
				if identity.ChecksumAvailable && artifact.ChecksumSHA256 == "" && artifact.ChecksumURL == "" {
					return false
				}
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

var _ river.Worker[service.OperationJobArgs] = (*InstallationWorker)(nil)
