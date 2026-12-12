package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

type interruptedOperationRepository interface {
	ListOperations(context.Context, ...string) ([]persistence.Operation, error)
	GetOperation(context.Context, uuid.UUID) (*persistence.Operation, error)
	GetInstallation(context.Context, uuid.UUID) (*persistence.ToolInstallation, error)
	FinalizeInstallation(context.Context, uuid.UUID, int, int64, uuid.UUID, string, string, string, string, tools.VerificationResult, time.Time) (bool, error)
	FailInstallationDelivery(context.Context, uuid.UUID, int, int64, uuid.UUID, string, string) (bool, error)
}

type matchingRuntimeScannerOwnership interface {
	IsMatchingRuntimeScannerOwnedOperation(context.Context, uuid.UUID) (bool, error)
}

type interruptedOperationSettings interface {
	GetToolsDirectory(context.Context) (string, bool, error)
	SetupCompleted(context.Context) (bool, error)
}

// RecoverLostToolsDeliveries is the online counterpart of startup recovery for
// missing or terminal tools jobs. Replacement workers reopen current settings
// and reconcile the original operation's journal; this listener performs no IO.
func RecoverLostToolsDeliveries(ctx context.Context, repository *persistence.SetupManagerRepository, operations *service.Operations, jobID int64) error {
	restored, err := repository.RestoreLostToolsDeliveries(ctx, jobID)
	for _, id := range restored {
		operations.Notify(id)
	}
	return err
}

var errInvalidInstallPublicationEvidence = errors.New("invalid installation publication evidence")

// analysisSafeInterrupted is the retryable reason startup recovery records for a
// normalized analysis whose process stopped before its result committed. The
// current recovery fails the orphaned delivery and releases both read holds in
// the same transaction, so the operation can be retried without a partially
// published variant.

type riverJobLiveness func(context.Context, *int64) (bool, error)

// interruptedSourceScanRecovery is the scan-specific half of startup recovery:
// it reports whether the generation of an interrupted scan was already applied
// to its root and drops the private candidates of one that was not. The
// repository the composition root passes implements it; the recovery of an
// install or a tools-root move never asks for it.
type interruptedSourceScanRecovery interface {
	FinishRecoveredSourceScanWithMatchingReconcileEvent(context.Context, uuid.UUID, int, string) (bool, error)
}

// interruptedSourceAnalysisRecovery is the analysis-specific half of startup
// recovery: the successful apply commits the variant, the location link and the
// succeeded state in one transaction, so an analysis still queued or running
// when its delivery is gone never published a result. Recovery fails it with the
// caller's safe reason while releasing both read holds in the same transaction.
type interruptedSourceAnalysisRecovery interface {
	RecoverInterruptedSourceAnalysis(context.Context, uuid.UUID, string) error
}

type interruptedSourceAnalysisArtifactCleanupRecovery interface {
	RestoreMissingSourceAnalysisArtifactCleanupDelivery(context.Context, uuid.UUID, int, *int64) (bool, error)
	RecoverInterruptedSourceAnalysisArtifactCleanupAtStartup(context.Context, uuid.UUID, int, int64) error
}

type interruptedPublicationRecovery interface {
	ListTerminalPublicationCandidates(context.Context, int) ([]persistence.TerminalPublicationCandidate, error)
	FailTerminalPublication(context.Context, persistence.TerminalPublicationCandidate) (bool, error)
}

func withToolsStartupLease(ctx context.Context, repository interruptedOperationRepository, operation *persistence.Operation, run func(context.Context) error) error {
	if operation.Kind == "install" || operation.Kind == "move_tools_root" {
		if leases, ok := repository.(toolsExecutionLeaser); ok {
			err := leases.WithToolsExecutionLease(ctx, operation.ID, run)
			if errors.Is(err, persistence.ErrToolsExecutionClaimHeld) {
				return nil
			}
			if errors.Is(err, persistence.ErrToolsExecutionLeaseUnavailable) {
				slog.WarnContext(ctx, "tools startup recovery deferred", "operation_id", operation.ID, "reason", "native_lease_unavailable")
				return nil
			}
			return err
		}
	}
	return run(ctx)
}

func recoverClaimedToolsAtStartup(ctx context.Context, repository interruptedOperationRepository, operations *service.Operations, operation *persistence.Operation) (bool, error) {
	recovery, ok := repository.(interface {
		RecoverClaimedToolsAtStartup(context.Context, *persistence.Operation) (bool, bool, error)
	})
	if !ok {
		return false, nil
	}
	handled, changed, err := recovery.RecoverClaimedToolsAtStartup(ctx, operation)
	if changed {
		operations.Notify(operation.ID)
	}
	return handled, err
}

// ReconcileInterruptedOperations marks queued/running operations whose River
// delivery is not live as retryable failures and removes their private staging.
// An interrupted scan is resolved against its root first: a generation the root
// already records as applied is finished as succeeded without being applied
// again, and a scan that never applied drops its private candidates and stays
// retryable, while both leave the previous inventory untouched. The caller runs
// this before starting its River workers. Tools recovery still fences peers
// with a native lease; the caller's startup is not proof of their death.
func ReconcileInterruptedOperations(ctx context.Context, repository interruptedOperationRepository, operations *service.Operations, isLive riverJobLiveness, runtimeSettings interruptedOperationSettings, lifecycles ...*tools.Lifecycle) error {
	lifecycle := tools.NewLifecycle(nil)
	if len(lifecycles) > 0 && lifecycles[0] != nil {
		lifecycle = lifecycles[0]
	}
	active, err := repository.ListOperations(ctx, "queued", "running")
	if err != nil {
		return fmt.Errorf("list active operations for recovery: %w", err)
	}
	for index := range active {
		if err := withToolsStartupLease(ctx, repository, &active[index], func(ctx context.Context) (recoveryErr error) {
			operation := &active[index]
			var unlock func()
			if operation.Kind == "install" || operation.Kind == "move_tools_root" {
				unlock = lockInstallationExecution(operation.ID)
				defer func() {
					if unlock != nil {
						unlock()
					}
				}()
				operation, err = repository.GetOperation(ctx, operation.ID)
				if err != nil {
					return fmt.Errorf("reload tools operation %s for recovery: %w", active[index].ID, err)
				}
				if operation.State != "queued" && operation.State != "running" {
					return nil
				}
				if handled, err := recoverClaimedToolsAtStartup(ctx, repository, operations, operation); handled || err != nil {
					return err
				}
			}
			live := false
			if operation.RiverJobID != nil {
				live, err = isLive(ctx, operation.RiverJobID)
				if err != nil {
					return fmt.Errorf("check River job for operation %s: %w", operation.ID, err)
				}
			}
			if live {
				return nil
			}
			if operation.State == "queued" {
				if recovery, ok := repository.(interface {
					RestoreMissingMaintenanceDelivery(context.Context, *persistence.Operation) (bool, error)
				}); ok {
					restored, restoreErr := recovery.RestoreMissingMaintenanceDelivery(ctx, operation)
					if errors.Is(restoreErr, persistence.ErrWorkBlocksToolInstallation) || errors.Is(restoreErr, persistence.ErrToolInstallationActive) {
						return nil
					}
					if restored || restoreErr != nil {
						return restoreErr
					}
				}
			}
			switch operation.Kind {
			case persistence.LibraryDeletionOperationKind:
				if recovery, ok := repository.(interface {
					RecoverInterruptedLibraryDeletionAtStartup(context.Context, *persistence.Operation) error
				}); ok {
					return recovery.RecoverInterruptedLibraryDeletionAtStartup(ctx, operation)
				}
				return nil
			case PublicationSourceCleanupJobKind, PublicationSourceCleanupRetryJobKind,
				persistence.ObsoletePublicationOutputCleanupOperationKind:
				// Their retained claims and exact file authority require their own
				// settlement protocol. A generic failed state is not recovery.
				slog.WarnContext(ctx, "interrupted cleanup retained its filesystem authority",
					"operation_id", operation.ID, "application_attempt", operation.Attempt,
					"kind", operation.Kind, "reason", "recovery_not_verified")
				return nil
			}
			if operation.RiverJobID != nil && persistence.IsRecoverableProviderTerminalOperation(operation) &&
				!persistence.IsMusicBrainzTTLOperation(operation) {
				// Terminal catch-up checks the job's ownership and settles matching
				// dependents atomically. Liveness alone cannot authorize failure.
				return nil
			}
			if operation.Kind == "publish_track_v1" {
				if recovery, ok := repository.(interruptedPublicationRecovery); ok {
					if err := recoverInterruptedPublication(ctx, recovery, operations, operation); err != nil {
						return err
					}
				}
				// A publication's application state and source hold are owned by its
				// terminal-delivery persistence transaction. Never infer failure from
				// an isLive miss; River may still rescue queued/running deliveries.
				return nil
			}
			if operation.Kind == "matching_evaluation_v1" {
				if scanner, ok := repository.(matchingRuntimeScannerOwnership); ok {
					owned, err := scanner.IsMatchingRuntimeScannerOwnedOperation(ctx, operation.ID)
					if err != nil {
						return fmt.Errorf("check matching runtime recovery ownership for %s: %w", operation.ID, err)
					}
					if owned {
						return nil
					}
				}
			}
			preserveToolsClaim := false
			if (operation.Kind == "install" || operation.Kind == "move_tools_root") && operation.RiverJobID != nil {
				recoveryOperation := *operation
				preserveToolsClaim = operation.Kind == "move_tools_root" && moveNeedsRollbackOnRetry(operation.Stage)
				defer func() {
					if recoveryErr != nil || preserveToolsClaim {
						if claims, ok := repository.(interface {
							AbandonToolsExecutionDelivery(context.Context, uuid.UUID, int, int64, string) error
						}); ok {
							recoveryErr = errors.Join(recoveryErr, claims.AbandonToolsExecutionDelivery(ctx, recoveryOperation.ID, recoveryOperation.Attempt, *recoveryOperation.RiverJobID, recoveryOperation.Kind))
						}
					} else {
						recoveryErr = operations.ReleaseToolsExecutionDelivery(ctx, &recoveryOperation, *recoveryOperation.RiverJobID)
					}
				}()
			}
			if operation.Kind == service.SourceScanOperationKind {
				if err := recoverInterruptedSourceScan(ctx, repository, operations, operation); err != nil {
					return err
				}
				return nil
			}
			if operation.Kind == service.SourceAnalysisOperationKind {
				if err := recoverInterruptedSourceAnalysis(ctx, repository, operation); err != nil {
					return err
				}
				return nil
			}
			if operation.Kind == persistence.SourceAnalysisArtifactCleanupOperationKind {
				recovery, ok := repository.(interruptedSourceAnalysisArtifactCleanupRecovery)
				if !ok {
					return fmt.Errorf("recover source analysis artifact cleanup: exact-fence persistence recovery is unavailable")
				}
				if operation.State == "queued" && operation.Stage == "queued" && operation.StartedAt == nil {
					restored, err := recovery.RestoreMissingSourceAnalysisArtifactCleanupDelivery(
						ctx,
						operation.ID,
						operation.Attempt,
						operation.RiverJobID,
					)
					if restored || errors.Is(err, persistence.ErrToolInstallationActive) {
						return nil
					}
					if err != nil {
						return fmt.Errorf("restore staged cleanup delivery for %s: %w", operation.ID, err)
					}
				}
				if operation.RiverJobID == nil {
					return fmt.Errorf("recover source analysis artifact cleanup: exact delivery identity is unavailable")
				}
				if err := recovery.RecoverInterruptedSourceAnalysisArtifactCleanupAtStartup(ctx, operation.ID, operation.Attempt, *operation.RiverJobID); err != nil {
					return fmt.Errorf("recover source analysis artifact cleanup %s: %w", operation.ID, err)
				}
				return nil
			}
			if operation.Kind == persistence.MatchingApplyOperationKind {
				requeue, ok := repository.(interface {
					RequeueMatchingApplyOperation(context.Context, uuid.UUID, persistence.RiverInserter, river.JobArgs, *river.InsertOpts, bool) (*persistence.Operation, error)
				})
				if !ok {
					return fmt.Errorf("recover matching apply: exact operation requeue is unavailable")
				}
				if _, err := requeue.RequeueMatchingApplyOperation(ctx, operation.ID, nil, persistence.MatchingApplyOperationArgs{OperationID: operation.ID}, nil, true); err != nil {
					return fmt.Errorf("recover matching apply %s: %w", operation.ID, err)
				}
				return nil
			}
			if operation.Kind == "install" {
				var snapshot service.InstallInputSnapshot
				if err := json.Unmarshal(operation.InputSnapshot, &snapshot); err != nil || snapshot.SchemaVersion != 2 || snapshot.ToolsRoot == "" {
					preserveToolsClaim = true
					_, err := failInterruptedInstallation(ctx, repository, operations, operation, "The installation snapshot predates tools-directory pinning and cannot be safely recovered. Start a new installation.")
					if err != nil {
						return fmt.Errorf("fail installation without a pinned tools directory: %w", err)
					}
					return nil
				}
				currentRoot, exists, err := runtimeSettings.GetToolsDirectory(ctx)
				if err != nil {
					return fmt.Errorf("read tools directory while recovering installation %s: %w", operation.ID, err)
				}
				if !exists || currentRoot != snapshot.ToolsRoot {
					// The journal lives under the confirmed root, not the current
					// one. Do not release its claim or inspect another directory.
					preserveToolsClaim = true
					if _, err := failInterruptedInstallation(ctx, repository, operations, operation, "The tools directory changed since this installation was queued. Start a new installation."); err != nil {
						return fmt.Errorf("fail installation with a stale tools directory: %w", err)
					}
					return nil
				}
				publicationExists, err := hasInstallPublicationEvidence(ctx, operation, runtimeSettings)
				if errors.Is(err, errInvalidInstallPublicationEvidence) {
					preserveToolsClaim = true
					if err := failInvalidInstallPublication(ctx, repository, operations, operation); err != nil {
						return fmt.Errorf("fail operation with invalid publication evidence: %w", err)
					}
					return nil
				}
				if err != nil {
					return fmt.Errorf("inspect installation publication for %s: %w", operation.ID, err)
				}
				if publicationExists || operationStageAfterRetries(operation.Stage) == "files_materialized" {
					completed, err := reconcileMaterializedInstallation(ctx, repository, operations, operation, runtimeSettings, lifecycle)
					if errors.Is(err, errInvalidInstallPublicationEvidence) {
						preserveToolsClaim = true
						if err := failInvalidInstallPublication(ctx, repository, operations, operation); err != nil {
							return fmt.Errorf("fail operation with invalid publication evidence: %w", err)
						}
						return nil
					}
					if err != nil {
						return fmt.Errorf("recover published installation %s: %w", operation.ID, err)
					}
					if completed {
						return nil
					}
				}
				if !publicationExists && operationStageAfterRetries(operation.Stage) != "files_materialized" {
					staging := filepath.Join(snapshot.ToolsRoot, ".staging", operation.ID.String())
					if err := refuseUnjournaledInstallBackups(staging); err != nil {
						return fmt.Errorf("refuse unsafe installation staging for %s: %w", operation.ID, err)
					}
					if err := tools.CleanupOperationStaging(snapshot.ToolsRoot, operation.ID); err != nil {
						return fmt.Errorf("clean interrupted installation %s staging: %w", operation.ID, err)
					}
				}
			}
			preserveMoveStaging := operation.Kind == "move_tools_root" && moveNeedsRollbackOnRetry(operation.Stage)
			if operation.Kind == "move_tools_root" && !preserveMoveStaging {
				root, err := interruptedMoveStagingRoot(operation)
				if err != nil {
					return fmt.Errorf("resolve move staging root for operation %s: %w", operation.ID, err)
				}
				if err := tools.CleanupOperationStaging(root, operation.ID); err != nil {
					return fmt.Errorf("clean interrupted operation %s staging: %w", operation.ID, err)
				}
			}
			safeError := "The operation was interrupted. Retry the operation."
			if operation.Kind == "move_tools_root" && moveWasSwitched(operation.Stage) {
				safeError = "The tools directory move was interrupted after switching roots. Retry the move to restore the previous tools directory."
			}
			if operation.Kind == "install" {
				if _, err := failInterruptedInstallation(ctx, repository, operations, operation, safeError); err != nil {
					return fmt.Errorf("mark interrupted installation failed: %w", err)
				}
				return nil
			}
			if persistence.IsMusicBrainzTTLOperation(operation) {
				recovery, ok := repository.(interface {
					FailInterruptedMusicBrainzTTL(context.Context, *persistence.Operation, string) (bool, error)
				})
				if !ok {
					return fmt.Errorf("recover MusicBrainz TTL: exact-fence persistence recovery is unavailable")
				}
				changed, err := recovery.FailInterruptedMusicBrainzTTL(ctx, operation, safeError)
				if err != nil {
					return fmt.Errorf("recover MusicBrainz TTL: %w", err)
				}
				if changed {
					operations.Notify(operation.ID)
				}
				return nil
			}
			if err := operations.Fail(ctx, operation.ID, operation.Stage, safeError); err != nil {
				return fmt.Errorf("mark interrupted operation failed: %w", err)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if err := cleanupTerminalInstallations(ctx, repository, operations, runtimeSettings); err != nil {
		return err
	}
	if err := cleanupTerminalMoves(ctx, repository, operations); err != nil {
		return err
	}
	return nil
}

func recoverInterruptedPublication(ctx context.Context, repository interruptedPublicationRecovery, operations *service.Operations, operation *persistence.Operation) error {
	candidates, err := repository.ListTerminalPublicationCandidates(ctx, 500)
	if err != nil {
		return fmt.Errorf("list terminal publication deliveries: %w", err)
	}
	for _, candidate := range candidates {
		if candidate.OperationID != operation.ID || candidate.ApplicationAttempt != operation.Attempt ||
			operation.RiverJobID == nil || candidate.RiverJobID != *operation.RiverJobID {
			continue
		}
		changed, err := repository.FailTerminalPublication(ctx, candidate)
		if err != nil {
			return fmt.Errorf("fail terminal publication %s: %w", operation.ID, err)
		}
		if changed {
			operations.Notify(operation.ID)
		}
		break
	}
	return nil
}

func cleanupTerminalMoves(ctx context.Context, repository interruptedOperationRepository, operations *service.Operations) error {
	terminal, err := repository.ListOperations(ctx, "succeeded", "failed")
	if err != nil {
		return fmt.Errorf("list terminal tools moves for cleanup: %w", err)
	}
	for index := range terminal {
		listed := &terminal[index]
		if listed.Kind != "move_tools_root" {
			continue
		}
		if err := withToolsStartupLease(ctx, repository, listed, func(ctx context.Context) error {
			return cleanupTerminalMove(ctx, repository, operations, listed.ID)
		}); err != nil {
			return err
		}
	}
	return nil
}

func cleanupTerminalMove(ctx context.Context, repository interruptedOperationRepository, operations *service.Operations, id uuid.UUID) error {
	unlock := lockInstallationExecution(id)
	defer unlock()
	operation, err := repository.GetOperation(ctx, id)
	if err != nil {
		return fmt.Errorf("reload terminal tools move %s: %w", id, err)
	}
	if operation.State != "succeeded" && operation.State != "failed" {
		return nil
	}
	if operation.State == "failed" {
		if handled, err := recoverClaimedToolsAtStartup(ctx, repository, operations, operation); handled || err != nil {
			return err
		}
	}
	var snapshot service.MoveSnapshot
	if err := json.Unmarshal(operation.InputSnapshot, &snapshot); err != nil || snapshot.NewRoot == "" {
		return fmt.Errorf("invalid succeeded move snapshot for cleanup")
	}
	if operation.State == "failed" && moveNeedsRollbackOnRetry(operation.Stage) {
		if operation.RiverJobID != nil {
			if claims, ok := repository.(interface {
				AbandonToolsExecutionDelivery(context.Context, uuid.UUID, int, int64, string) error
			}); ok {
				if err := claims.AbandonToolsExecutionDelivery(ctx, operation.ID, operation.Attempt, *operation.RiverJobID, operation.Kind); err != nil {
					return fmt.Errorf("retain unresolved failed move %s for retry: %w", operation.ID, err)
				}
			}
		}
		return nil
	}
	if err := cleanupOldSourceRestoreStaging(snapshot, operation.ID); err != nil {
		if operation.RiverJobID != nil {
			if claims, ok := repository.(interface {
				AbandonToolsExecutionDelivery(context.Context, uuid.UUID, int, int64, string) error
			}); ok {
				err = errors.Join(err, claims.AbandonToolsExecutionDelivery(ctx, operation.ID, operation.Attempt, *operation.RiverJobID, operation.Kind))
			}
		}
		return fmt.Errorf("clean succeeded move restore staging %s: %w", operation.ID, err)
	}
	if err := tools.CleanupOperationStaging(snapshot.NewRoot, operation.ID); err != nil {
		if operation.RiverJobID != nil {
			if claims, ok := repository.(interface {
				AbandonToolsExecutionDelivery(context.Context, uuid.UUID, int, int64, string) error
			}); ok {
				err = errors.Join(err, claims.AbandonToolsExecutionDelivery(ctx, operation.ID, operation.Attempt, *operation.RiverJobID, operation.Kind))
			}
		}
		return fmt.Errorf("clean succeeded move staging %s: %w", operation.ID, err)
	}
	if operation.RiverJobID != nil {
		if err := operations.ReleaseToolsExecutionDelivery(ctx, operation, *operation.RiverJobID); err != nil {
			return fmt.Errorf("release recovered succeeded move %s: %w", operation.ID, err)
		}
	}
	return nil
}

func cleanupTerminalInstallations(ctx context.Context, repository interruptedOperationRepository, operations *service.Operations, runtimeSettings interruptedOperationSettings) error {
	terminal, err := repository.ListOperations(ctx, "succeeded", "failed")
	if err != nil {
		return fmt.Errorf("list terminal installations for cleanup: %w", err)
	}
	for index := range terminal {
		listed := &terminal[index]
		if listed.Kind != "install" {
			continue
		}
		if err := withToolsStartupLease(ctx, repository, listed, func(ctx context.Context) error {
			return cleanupTerminalInstall(ctx, repository, operations, runtimeSettings, listed.ID)
		}); err != nil {
			return err
		}
	}
	return nil
}

func cleanupTerminalInstall(ctx context.Context, repository interruptedOperationRepository, operations *service.Operations, runtimeSettings interruptedOperationSettings, id uuid.UUID) error {
	unlock := lockInstallationExecution(id)
	defer unlock()
	operation, err := repository.GetOperation(ctx, id)
	if err != nil {
		return fmt.Errorf("reload terminal installation %s: %w", id, err)
	}
	if operation.State != "succeeded" && operation.State != "failed" {
		return nil
	}
	if operation.State == "failed" {
		if handled, err := recoverClaimedToolsAtStartup(ctx, repository, operations, operation); handled || err != nil {
			return err
		}
	}
	worker := &InstallationWorker{repository: repository, platform: tools.Platform{}}
	// Installation metadata determines platform identity during terminal
	// cleanup; no executable is verified or activated here.
	if operation.TargetInstallationID != nil {
		installation, getErr := repository.GetInstallation(ctx, *operation.TargetInstallationID)
		if getErr != nil {
			return fmt.Errorf("load terminal installation target %s: %w", operation.ID, getErr)
		}
		worker.platform = tools.Platform{GOOS: installation.PlatformGOOS, GOARCH: installation.PlatformGOARCH}
	}
	getRoot, exists, rootErr := runtimeSettings.GetToolsDirectory(ctx)
	if rootErr != nil {
		return fmt.Errorf("read tools directory for terminal installation %s: %w", operation.ID, rootErr)
	}
	var snapshot service.InstallInputSnapshot
	if exists && getRoot != "" && json.Unmarshal(operation.InputSnapshot, &snapshot) == nil && snapshot.ToolsRoot == getRoot {
		if cleanupErr := worker.cleanupTerminalInstallation(ctx, operation); cleanupErr != nil {
			if errors.Is(cleanupErr, errInvalidInstallPublicationEvidence) {
				slog.WarnContext(ctx, "terminal installation staging was preserved because its publication evidence is invalid",
					"operation", operation.ID)
				return nil
			}
			return fmt.Errorf("clean terminal installation %s: %w", operation.ID, cleanupErr)
		}
		if operation.RiverJobID != nil {
			if err := operations.ReleaseToolsExecutionDelivery(ctx, operation, *operation.RiverJobID); err != nil {
				return fmt.Errorf("release recovered terminal installation %s: %w", operation.ID, err)
			}
		}
	}
	return nil
}

func failInterruptedInstallation(ctx context.Context, repository interruptedOperationRepository, operations *service.Operations, operation *persistence.Operation, safe string) (bool, error) {
	if operation.RiverJobID == nil || operation.TargetInstallationID == nil {
		return false, fmt.Errorf("installation delivery identity is unavailable")
	}
	changed, err := repository.FailInstallationDelivery(ctx, operation.ID, operation.Attempt, *operation.RiverJobID, *operation.TargetInstallationID, operation.Stage, safe)
	if err != nil {
		return false, err
	}
	if changed {
		operations.Notify(operation.ID)
	}
	return changed, nil
}

// recoverInterruptedSourceScan finishes one orphaned scan. A generation that the
// durable root already records as applied is marked succeeded without applying
// it again and without touching its locations; a scan that never applied is
// failed with a retryable reason after its private candidates were dropped. The
// previous inventory is untouched by either outcome.
func recoverInterruptedSourceScan(ctx context.Context, repository interruptedOperationRepository, operations *service.Operations, operation *persistence.Operation) error {
	recovery, ok := repository.(interruptedSourceScanRecovery)
	if !ok {
		return fmt.Errorf("recover source scan %s: the repository does not support source scan recovery", operation.ID)
	}
	handled, err := recovery.FinishRecoveredSourceScanWithMatchingReconcileEvent(ctx, operation.ID, operation.Attempt, scanSucceededStage)
	if errors.Is(err, persistence.ErrToolInstallationActive) {
		return nil // The terminal catch-up will retry after the installation.
	}
	if err != nil {
		return fmt.Errorf("recover source scan %s: %w", operation.ID, err)
	}
	if handled {
		operations.Notify(operation.ID)
		return nil
	}
	return operations.Fail(ctx, operation.ID, operation.Stage, scanSafeInterrupted)
}

// recoverInterruptedSourceAnalysis resolves one orphaned analysis. The terminal
// failure and the release of both read holds happen inside the persistence
// method, so recovery cannot leave a failed analysis holding a variant or an
// installation; an operation that already succeeded is not in the reconcile set
// and is left untouched.
func recoverInterruptedSourceAnalysis(ctx context.Context, repository interruptedOperationRepository, operation *persistence.Operation) error {
	recovery, ok := repository.(interruptedSourceAnalysisRecovery)
	if !ok {
		return fmt.Errorf("recover source analysis %s: the repository does not support source analysis recovery", operation.ID)
	}
	if err := recovery.RecoverInterruptedSourceAnalysis(ctx, operation.ID, analysisSafeInterrupted); err != nil {
		if errors.Is(err, persistence.ErrToolInstallationActive) {
			return nil // Repair can resume after the installation.
		}
		return fmt.Errorf("recover source analysis %s: %w", operation.ID, err)
	}
	return nil
}

func operationStageAfterRetries(stage string) string {
	for strings.HasPrefix(stage, "retry:") {
		stage = strings.TrimPrefix(stage, "retry:")
	}
	return stage
}

func moveNeedsRollbackOnRetry(stage string) bool {
	switch operationStageAfterRetries(stage) {
	case "commit_targets", "prepare_restore", "switch", "switched", "rollback_pending":
		return true
	default:
		return false
	}
}

func moveWasSwitched(stage string) bool {
	switch operationStageAfterRetries(stage) {
	case "switched", "rollback_pending":
		return true
	default:
		return false
	}
}

func moveNeedsPreSwitchRollbackOnRetry(stage string) bool {
	switch operationStageAfterRetries(stage) {
	case "commit_targets", "prepare_restore", "switch":
		return true
	default:
		return false
	}
}

func hasInstallPublicationEvidence(ctx context.Context, operation *persistence.Operation, runtimeSettings interruptedOperationSettings) (bool, error) {
	root, exists, err := runtimeSettings.GetToolsDirectory(ctx)
	if err != nil || !exists || root == "" {
		return false, err
	}
	path := filepath.Join(root, ".staging", operation.ID.String(), "publication.json")
	_, err = os.Lstat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("%w: %w", errInvalidInstallPublicationEvidence, err)
	}
	return true, nil
}

func failInvalidInstallPublication(ctx context.Context, repository interruptedOperationRepository, operations *service.Operations, operation *persistence.Operation) error {
	_, err := failInterruptedInstallation(ctx, repository, operations, operation,
		"The interrupted tool operation has invalid publication evidence. Resolve the installation before retrying the operation.")
	return err
}

func reconcileMaterializedInstallation(ctx context.Context, repository interruptedOperationRepository, operations *service.Operations, operation *persistence.Operation, runtimeSettings interruptedOperationSettings, lifecycle *tools.Lifecycle) (bool, error) {
	filesMaterialized := operationStageAfterRetries(operation.Stage) == "files_materialized"
	if operation.TargetInstallationID == nil {
		if !filesMaterialized {
			return false, nil
		}
		return false, fmt.Errorf("%w: materialized install operation has no target installation", errInvalidInstallPublicationEvidence)
	}
	installation, err := repository.GetInstallation(ctx, *operation.TargetInstallationID)
	if err != nil {
		return false, err
	}
	root, exists, err := runtimeSettings.GetToolsDirectory(ctx)
	if err != nil {
		return false, err
	}
	if !exists || root == "" {
		if !filesMaterialized {
			return false, nil
		}
		return false, fmt.Errorf("tools directory is not configured")
	}
	var snapshot service.InstallInputSnapshot
	if err := json.Unmarshal(operation.InputSnapshot, &snapshot); err != nil {
		return false, fmt.Errorf("%w: decode installation snapshot: %w", errInvalidInstallPublicationEvidence, err)
	}
	if snapshot.SchemaVersion != 2 || snapshot.ToolsRoot == "" || snapshot.ToolsRoot != root || snapshot.PackageKind != tools.PackageKind(installation.PackageKind) ||
		snapshot.SourceName != installation.SourceName || snapshot.ReleaseIdentity != installation.ReleaseIdentity {
		return false, fmt.Errorf("%w: installation snapshot does not match target", errInvalidInstallPublicationEvidence)
	}
	staging := filepath.Join(root, ".staging", operation.ID.String())
	publication, err := loadInstallPublication(staging, operation, installation, snapshot, root, installation.PlatformGOOS)
	if err != nil {
		return false, fmt.Errorf("%w: %w", errInvalidInstallPublicationEvidence, err)
	}
	if operation.State == "queued" && publication != nil {
		worker := &InstallationWorker{repository: repository, platform: tools.Platform{GOOS: installation.PlatformGOOS, GOARCH: installation.PlatformGOARCH}}
		if err := worker.retireQueuedInstallStaging(ctx, operation, installation, root, staging, publication); err != nil {
			return false, err
		}
		staging, err = tools.EnsureOperationStaging(root, operation.ID)
		if err != nil {
			return false, err
		}
		publication = nil
	}
	if publication == nil && !filesMaterialized {
		return false, nil
	}
	if installation.State != "ready" && publication == nil {
		return false, fmt.Errorf("%w: materialized installation ownership journal is missing", errInvalidInstallPublicationEvidence)
	}
	worker := &InstallationWorker{
		repository: repository, operations: operations, platform: tools.Platform{
			GOOS: installation.PlatformGOOS, GOARCH: installation.PlatformGOARCH,
		}, lifecycle: lifecycle,
	}
	if publication != nil {
		if publication.Mode == "rollback" {
			return true, worker.rollbackInstallPublication(ctx, operation, installation, root, staging, publication)
		}
		if err := worker.publishInstallFiles(ctx, staging, publication); err != nil {
			if ctx.Err() != nil || !errors.Is(err, errInstallConflict) {
				return false, err
			}
			publication.Mode = "rollback"
			if err := saveInstallPublication(staging, publication); err != nil {
				return false, err
			}
			return true, worker.rollbackInstallPublication(ctx, operation, installation, root, staging, publication)
		}
	}
	var verified tools.VerificationResult
	if installation.State == "ready" {
		verified, err = confirmReadyInstallation(ctx, lifecycle, root, installation, installation.PlatformGOOS)
	} else {
		verified, err = lifecycle.VerifyInstallationVerified(ctx, root, installation.RelativePath, tools.PackageKind(installation.PackageKind), installation.ReleaseIdentity, installation.PlatformGOOS)
	}
	if err != nil {
		if ctx.Err() != nil || publication == nil {
			return false, err
		}
		publication.Mode = "rollback"
		if err := saveInstallPublication(staging, publication); err != nil {
			return false, err
		}
		return true, worker.rollbackInstallPublication(ctx, operation, installation, root, staging, publication)
	}
	verifiedAt := time.Now().UTC()
	if installation.VerifiedAt != nil {
		verifiedAt = *installation.VerifiedAt
	}
	activeSetting := settings.ActiveFFmpegInstallationKey
	if snapshot.PackageKind == tools.PackageFPCalc {
		activeSetting = settings.ActiveFPCalcInstallationKey
	}
	if operation.RiverJobID == nil {
		return false, fmt.Errorf("installation recovery: River job identity is unavailable")
	}
	finalized, err := repository.FinalizeInstallation(ctx, operation.ID, operation.Attempt, *operation.RiverJobID,
		installation.ID, string(snapshot.PackageKind), installation.PlatformGOOS, installation.PlatformGOARCH,
		activeSetting, verified, verifiedAt)
	if err != nil {
		return false, err
	}
	if !finalized {
		// A concurrent retry now owns the operation's shared staging directory.
		return true, nil
	}
	operations.Notify(operation.ID)
	if err := tools.CleanupOperationStaging(root, operation.ID); err != nil {
		return false, err
	}
	return true, nil
}

func interruptedMoveStagingRoot(operation *persistence.Operation) (string, error) {
	var snapshot service.MoveSnapshot
	if err := json.Unmarshal(operation.InputSnapshot, &snapshot); err != nil {
		return "", fmt.Errorf("decode tools-root move snapshot: %w", err)
	}
	if snapshot.SchemaVersion != 1 || !filepath.IsAbs(snapshot.NewRoot) || filepath.Clean(snapshot.NewRoot) != snapshot.NewRoot {
		return "", errors.New("tools-root move has no validated destination")
	}
	return snapshot.NewRoot, nil
}
