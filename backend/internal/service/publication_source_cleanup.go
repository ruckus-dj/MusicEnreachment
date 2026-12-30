package service

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/filedecision"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type publicationSourceCleanupRepository interface {
	LoadPublicationSourceCleanupDelivery(context.Context, uuid.UUID) (persistence.PublicationSourceCleanupDeliveryInput, error)
	ClaimPublicationSourceCleanupDelivery(context.Context, persistence.PublicationSourceCleanupDeliveryGuard) (persistence.PublicationDeliveryClaimOutcome, error)
	StartPublicationSourceCleanupExecution(context.Context, persistence.PublicationSourceCleanupDeliveryGuard) (bool, error)
	CancelUnstartedPublicationSourceCleanupDelivery(context.Context, persistence.PublicationSourceCleanupDeliveryGuard, string) (bool, error)
	FailUnstartedPublicationSourceCleanupDelivery(context.Context, persistence.PublicationSourceCleanupDeliveryGuard, string) (bool, error)
	RemovePublicationSourceCleanupItem(context.Context, persistence.PublicationSourceCleanupDeliveryGuard, uuid.UUID, func(context.Context, persistence.PublicationSourceCleanupRemovalRequest) (persistence.PublicationSourceCleanupNativeOutcome, error)) (persistence.PublicationSourceCleanupRemovalOutcome, *persistence.PublicationSourceCleanupNoMutationProof, error)
	SettlePublicationSourceCleanup(context.Context, persistence.PublicationSourceCleanupDeliveryGuard) (bool, error)
	FailPublicationSourceCleanupDelivery(context.Context, persistence.PublicationSourceCleanupDeliveryGuard, string, *persistence.PublicationSourceCleanupNoMutationProof) (persistence.PublicationSourceCleanupFailureOutcome, error)
	ReturnPublicationSourceCleanupDelivery(context.Context, persistence.PublicationSourceCleanupDeliveryGuard, *persistence.PublicationSourceCleanupNoMutationProof) (bool, error)
}

type publicationSourceCleanupRemover interface {
	RemoveWithOutcome(context.Context, string, string, int64, time.Time) (sourcefs.SourceRemovalOutcome, error)
}

type PublicationSourceCleanupRunOutcome string

const (
	PublicationSourceCleanupBlocked          PublicationSourceCleanupRunOutcome = "blocked"
	PublicationSourceCleanupCancelled        PublicationSourceCleanupRunOutcome = "cancelled"
	PublicationSourceCleanupCompleted        PublicationSourceCleanupRunOutcome = "completed"
	PublicationSourceCleanupRecoveryRequired PublicationSourceCleanupRunOutcome = "recovery_required"
	PublicationSourceCleanupFailed           PublicationSourceCleanupRunOutcome = "failed"
)

const publicationSourceCleanupSafeError = "One or more publication source files could not be safely removed."

// PublicationSourceCleanupRunner performs one exact River delivery. It is
// deliberately dormant unless explicitly invoked by a caller.
type PublicationSourceCleanupRunner struct {
	repository publicationSourceCleanupRepository
	remover    publicationSourceCleanupRemover
	bootUUID   uuid.UUID
}

func NewPublicationSourceCleanupRunner(repository publicationSourceCleanupRepository, remover publicationSourceCleanupRemover, bootUUID uuid.UUID) (*PublicationSourceCleanupRunner, error) {
	if repository == nil || remover == nil || bootUUID == uuid.Nil {
		return nil, fmt.Errorf("publication source cleanup runner requires repository, remover, and boot identity")
	}
	return &PublicationSourceCleanupRunner{repository: repository, remover: remover, bootUUID: bootUUID}, nil
}

func (runner *PublicationSourceCleanupRunner) ExecutePublicationSourceCleanupDelivery(ctx context.Context, operationID uuid.UUID, riverJobID int64, riverAttempt int) (PublicationSourceCleanupRunOutcome, error) {
	if ctx == nil || operationID == uuid.Nil || riverJobID <= 0 || riverAttempt <= 0 {
		return PublicationSourceCleanupBlocked, fmt.Errorf("execute publication source cleanup: valid context and River delivery identity are required")
	}
	input, err := runner.repository.LoadPublicationSourceCleanupDelivery(ctx, operationID)
	if err != nil {
		return PublicationSourceCleanupBlocked, fmt.Errorf("load publication source cleanup delivery: %w", err)
	}
	if input.OperationID != operationID || input.ApplicationAttempt <= 0 || input.Epoch == uuid.Nil || input.PositionID == uuid.Nil || len(input.ItemIDs) == 0 {
		return PublicationSourceCleanupBlocked, fmt.Errorf("load publication source cleanup delivery: invalid delivery input")
	}
	claimID, err := uuid.NewRandom()
	if err != nil {
		return PublicationSourceCleanupBlocked, fmt.Errorf("create publication source cleanup claim identity: %w", err)
	}
	tokenID, err := uuid.NewRandom()
	if err != nil {
		return PublicationSourceCleanupBlocked, fmt.Errorf("create publication source cleanup delivery token: %w", err)
	}
	guard := persistence.PublicationSourceCleanupDeliveryGuard{
		OperationID: operationID, ApplicationAttempt: input.ApplicationAttempt, RiverJobID: riverJobID,
		RiverAttempt: riverAttempt, ClaimUUID: claimID, BootUUID: runner.bootUUID,
		DeliveryToken: tokenID.String(), Epoch: input.Epoch, PositionID: input.PositionID,
	}
	if !input.RemovalEnabled {
		return runner.cancelIfUnstarted(ctx, guard)
	}
	claim, err := runner.repository.ClaimPublicationSourceCleanupDelivery(ctx, guard)
	if err != nil {
		if isPublicationSourceCleanupInterruption(err) {
			// A claim commit can have succeeded without an acknowledgement.
			return runner.returnInterrupted(ctx, guard, nil, fmt.Errorf("claim publication source cleanup delivery: %w", err))
		}
		return PublicationSourceCleanupBlocked, fmt.Errorf("claim publication source cleanup delivery: %w", err)
	}
	if claim != persistence.PublicationDeliveryAcquired {
		return PublicationSourceCleanupBlocked, nil
	}
	started, err := runner.repository.StartPublicationSourceCleanupExecution(ctx, guard)
	if err != nil {
		if isPublicationSourceCleanupInterruption(err) {
			return runner.returnInterrupted(ctx, guard, nil, fmt.Errorf("start publication source cleanup execution: %w", err))
		}
		return PublicationSourceCleanupBlocked, fmt.Errorf("start publication source cleanup execution: %w", err)
	}
	if !started {
		if err := ctx.Err(); err != nil {
			return runner.returnInterrupted(ctx, guard, nil, err)
		}
		return runner.retireIfUnstarted(ctx, guard, "Source cleanup inputs changed before source removal could start.", deliverydiagnostic.Facts{
			Reason: "reason_unknown", Stage: deliverydiagnostic.StageReadingState,
			Action: deliverydiagnostic.ActionRemoveSourceFile, Role: deliverydiagnostic.RoleSourceFile,
			NextStep: deliverydiagnostic.NextCheckInputs,
		})
	}
	for _, itemID := range input.ItemIDs {
		var nativeInvoked, nativeMayHaveRemoved bool
		result, proof, removeErr := runner.repository.RemovePublicationSourceCleanupItem(ctx, guard, itemID, func(ctx context.Context, request persistence.PublicationSourceCleanupRemovalRequest) (persistence.PublicationSourceCleanupNativeOutcome, error) {
			nativeInvoked = true
			outcome, err := runner.remover.RemoveWithOutcome(ctx, request.ConfiguredRootPath, request.RelativePath, request.SizeBytes, request.MTime)
			if err == nil && outcome != sourcefs.SourceRemovalRemoved {
				err = fmt.Errorf("native source remover reported unsuccessful outcome %d", outcome)
			}
			facts := describeNativePublicationSourceCleanupFailure(ctx, outcome, err)
			native := publicationSourceCleanupNativeOutcome(outcome)
			nativeMayHaveRemoved = native == persistence.PublicationSourceCleanupNativeRemoved || native == persistence.PublicationSourceCleanupNativeUnresolved
			return native, classifyPublicationSourceRemoval(native, deliverydiagnostic.WithFacts(err, facts))
		})
		if nativeMayHaveRemoved {
			removeErr = filedecision.WithKind(removeErr, filedecision.RecoveryRequired)
		}
		if removeErr != nil || result == persistence.PublicationSourceCleanupRemovalBlocked {
			if !nativeInvoked && removeErr == nil {
				removeErr = ctx.Err()
			}
			if !nativeMayHaveRemoved && isPublicationSourceCleanupInterruption(removeErr) {
				return runner.returnInterrupted(ctx, guard, proof, wrapCleanupError("remove publication source cleanup item", removeErr))
			}
			facts := describePublicationSourceCleanupFailure(removeErr)
			if proof != nil && removeErr == nil {
				facts = deliverydiagnostic.Facts{
					Reason: "reason_unknown", Stage: deliverydiagnostic.StageReadingState,
					Action: deliverydiagnostic.ActionRemoveSourceFile, Role: deliverydiagnostic.RoleSourceFile,
					NextStep: deliverydiagnostic.NextCheckInputs,
				}
			}
			// This runner has stopped invoking native removal. A cancellation
			// must not prevent it from recording that fact before River returns.
			settlementCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			failure, failErr := runner.repository.FailPublicationSourceCleanupDelivery(
				persistence.WithPublicationSourceCleanupFailureFacts(settlementCtx, facts), guard, publicationSourceCleanupSafeError, proof)
			cancel()
			if failErr != nil {
				err := errors.Join(wrapCleanupError("record publication source cleanup failure", failErr), wrapCleanupError("remove publication source cleanup item", removeErr))
				kind := filedecision.KindOf(removeErr)
				if nativeMayHaveRemoved {
					kind = filedecision.RecoveryRequired
				}
				// The mutation decision describes the file action only. A
				// refusal here does not acknowledge the failure-state write.
				return PublicationSourceCleanupBlocked, filedecision.WithKind(err, kind)
			}
			switch failure {
			case persistence.PublicationSourceCleanupFailureKnown:
				if !deliverydiagnostic.FailureWasPersisted(ctx) {
					deliverydiagnostic.ReportFailure(ctx, facts)
				}
				return PublicationSourceCleanupFailed, wrapCleanupError("remove publication source cleanup item", removeErr)
			case persistence.PublicationSourceCleanupFailureRecoveryRequired:
				return PublicationSourceCleanupRecoveryRequired, filedecision.WithKind(wrapCleanupError("remove publication source cleanup item", removeErr), filedecision.RecoveryRequired)
			case persistence.PublicationSourceCleanupFailureBlocked:
				if proof != nil || nativeMayHaveRemoved {
					return PublicationSourceCleanupBlocked, wrapCleanupError("remove publication source cleanup item", removeErr)
				}
				outcome, retireErr := runner.retireIfUnstarted(ctx, guard, publicationSourceCleanupSafeError, facts)
				if retireErr != nil {
					return PublicationSourceCleanupBlocked, errors.Join(wrapCleanupError("remove publication source cleanup item", removeErr), retireErr)
				}
				return outcome, wrapCleanupError("remove publication source cleanup item", removeErr)
			default:
				return PublicationSourceCleanupBlocked, fmt.Errorf("record publication source cleanup failure: unknown result %q", failure)
			}
		}
		if result != persistence.PublicationSourceCleanupRemovalCompleted && result != persistence.PublicationSourceCleanupRemovalAlreadyCompleted {
			return PublicationSourceCleanupBlocked, fmt.Errorf("remove publication source cleanup item: unknown result %q", result)
		}
	}
	settlementCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	settled, err := runner.repository.SettlePublicationSourceCleanup(settlementCtx, guard)
	if err != nil {
		return PublicationSourceCleanupBlocked, filedecision.WithKind(fmt.Errorf("settle publication source cleanup delivery: %w", err), filedecision.RecoveryRequired)
	}
	if !settled {
		return PublicationSourceCleanupBlocked, nil
	}
	return PublicationSourceCleanupCompleted, nil
}

func (runner *PublicationSourceCleanupRunner) returnInterrupted(ctx context.Context, guard persistence.PublicationSourceCleanupDeliveryGuard, proof *persistence.PublicationSourceCleanupNoMutationProof, cause error) (PublicationSourceCleanupRunOutcome, error) {
	settlementCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	// Success here is not success of the original job. River still owns
	// retry scheduling (or disposal if it has no attempts left).
	if _, err := runner.repository.ReturnPublicationSourceCleanupDelivery(settlementCtx, guard, proof); err != nil {
		cause = errors.Join(cause, fmt.Errorf("return interrupted publication source cleanup delivery: %w", err))
	}
	return PublicationSourceCleanupBlocked, filedecision.WithKind(cause, filedecision.TemporaryFailure)
}

func isPublicationSourceCleanupInterruption(err error) bool {
	switch filedecision.KindOf(err) {
	case filedecision.TemporaryFailure:
		return true
	case filedecision.RefusedBeforeMutation, filedecision.RecoveryRequired:
		return false
	}
	state := deliverydiagnostic.SQLStateOf(err)
	var netErr net.Error
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) ||
		errors.Is(err, driver.ErrBadConn) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		deliverydiagnostic.IsContentionSQLState(state) || strings.HasPrefix(state, "08") ||
		state == "57014" || state == "57P01" || state == "57P02" || state == "57P03" ||
		errors.As(err, &netErr) && netErr.Timeout()
}

func classifyPublicationSourceRemoval(outcome persistence.PublicationSourceCleanupNativeOutcome, err error) error {
	switch outcome {
	case persistence.PublicationSourceCleanupNativeMissingLeaf:
		return filedecision.WithKind(err, filedecision.RefusedBeforeMutation)
	case persistence.PublicationSourceCleanupNativeNotRemoved:
		// Native no-mutation proof is not proof of a deterministic refusal.
		// For example, an unavailable root can just be a missing mount.
		switch {
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded),
			errors.Is(err, syscall.EAGAIN), errors.Is(err, syscall.EBUSY), errors.Is(err, syscall.EINTR), errors.Is(err, syscall.ETIMEDOUT),
			errors.Is(err, sourcefs.ErrSourcePathUnavailable) && errors.Is(err, os.ErrNotExist):
			return filedecision.WithKind(err, filedecision.TemporaryFailure)
		case errors.Is(err, sourcefs.ErrSourceChanged), errors.Is(err, sourcefs.ErrInvalidPath), errors.Is(err, sourcefs.ErrNotDirectory),
			errors.Is(err, sourcefs.ErrNotRegular), errors.Is(err, sourcefs.ErrLink), errors.Is(err, sourcefs.ErrUnsupported), errors.Is(err, os.ErrPermission):
			return filedecision.WithKind(err, filedecision.RefusedBeforeMutation)
		default:
			return err
		}
	default:
		// Native success with an error and unrecognized outcomes cannot
		// establish that the source remained untouched.
		return filedecision.WithKind(err, filedecision.RecoveryRequired)
	}
}

func publicationSourceCleanupNativeOutcome(outcome sourcefs.SourceRemovalOutcome) persistence.PublicationSourceCleanupNativeOutcome {
	switch outcome {
	case sourcefs.SourceRemovalRemoved:
		return persistence.PublicationSourceCleanupNativeRemoved
	case sourcefs.SourceRemovalMissingLeaf:
		return persistence.PublicationSourceCleanupNativeMissingLeaf
	case sourcefs.SourceRemovalNotRemoved:
		return persistence.PublicationSourceCleanupNativeNotRemoved
	default:
		return persistence.PublicationSourceCleanupNativeUnresolved
	}
}

func describeNativePublicationSourceCleanupFailure(ctx context.Context, outcome sourcefs.SourceRemovalOutcome, err error) deliverydiagnostic.Facts {
	facts := deliverydiagnostic.Facts{
		Stage: deliverydiagnostic.StageCleaningUp, Action: deliverydiagnostic.ActionRemoveSourceFile, Role: deliverydiagnostic.RoleSourceFile,
	}
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		// Keep the normal cancellation/deadline classification even when a
		// path lookup was interrupted.
	case errors.Is(err, os.ErrPermission):
		facts.Reason, facts.NextStep = deliverydiagnostic.ReasonPermissionDenied, deliverydiagnostic.NextCheckPermissions
	case errors.Is(err, sourcefs.ErrSourcePathUnavailable):
		facts.Reason, facts.NextStep = deliverydiagnostic.ReasonSourcePathUnavailable, deliverydiagnostic.NextCheckInputs
	case outcome == sourcefs.SourceRemovalMissingLeaf:
		deliverydiagnostic.ReportInputDifference(ctx, "source_file", true, false, true)
		facts.Reason, facts.NextStep = "inputs_changed", deliverydiagnostic.NextCheckInputs
	case errors.Is(err, sourcefs.ErrSourceChanged):
		deliverydiagnostic.ReportInputDifference(ctx, "source_version", true, true, true)
		facts.Reason, facts.NextStep = "inputs_changed", deliverydiagnostic.NextCheckInputs
	}
	return facts
}

func (runner *PublicationSourceCleanupRunner) cancelIfUnstarted(ctx context.Context, guard persistence.PublicationSourceCleanupDeliveryGuard) (PublicationSourceCleanupRunOutcome, error) {
	cancelled, err := runner.repository.CancelUnstartedPublicationSourceCleanupDelivery(ctx, guard, "Publication source removal is disabled.")
	if err != nil {
		return PublicationSourceCleanupBlocked, fmt.Errorf("cancel unstarted publication source cleanup delivery: %w", err)
	}
	if cancelled {
		return PublicationSourceCleanupCancelled, nil
	}
	return PublicationSourceCleanupBlocked, nil
}

func (runner *PublicationSourceCleanupRunner) retireIfUnstarted(ctx context.Context, guard persistence.PublicationSourceCleanupDeliveryGuard, reason string, facts deliverydiagnostic.Facts) (PublicationSourceCleanupRunOutcome, error) {
	cancelled, err := runner.repository.CancelUnstartedPublicationSourceCleanupDelivery(ctx, guard, "Publication source removal is disabled.")
	if err != nil {
		return PublicationSourceCleanupBlocked, fmt.Errorf("cancel unstarted publication source cleanup delivery: %w", err)
	}
	if cancelled {
		return PublicationSourceCleanupCancelled, nil
	}
	failed, failErr := runner.repository.FailUnstartedPublicationSourceCleanupDelivery(
		persistence.WithPublicationSourceCleanupFailureFacts(ctx, facts), guard, reason)
	if failErr != nil {
		return PublicationSourceCleanupBlocked, fmt.Errorf("fail unstarted publication source cleanup delivery: %w", failErr)
	}
	if failed {
		if !deliverydiagnostic.FailureWasPersisted(ctx) {
			deliverydiagnostic.ReportFailure(ctx, facts)
		}
		return PublicationSourceCleanupFailed, nil
	}
	return PublicationSourceCleanupBlocked, nil
}

func describePublicationSourceCleanupFailure(err error) deliverydiagnostic.Facts {
	primary, _ := deliverydiagnostic.SplitCleanup(err)
	facts := deliverydiagnostic.FactsOf(primary)
	facts.FillMissing(deliverydiagnostic.Facts{
		Stage: deliverydiagnostic.StageCleaningUp, Action: deliverydiagnostic.ActionCleanup,
		Role: deliverydiagnostic.RoleSourceFile, OSCode: deliverydiagnostic.OSCodeOf(primary),
		SQLState: deliverydiagnostic.SQLStateOf(primary), DatabaseAction: deliverydiagnostic.DatabaseActionOf(primary),
	})
	if facts.Reason == "" {
		var pathError *os.PathError
		var linkError *os.LinkError
		switch {
		case errors.Is(primary, context.Canceled):
			facts.Reason = "cancelled"
		case errors.Is(primary, context.DeadlineExceeded):
			facts.Reason = "deadline_exceeded"
		case deliverydiagnostic.IsContentionSQLState(facts.SQLState):
			facts.Reason = "database_contention"
		case facts.SQLState != "":
			facts.Reason = "database_error"
		case facts.OSCode != 0, errors.As(primary, &pathError), errors.As(primary, &linkError):
			facts.Reason = "filesystem_error"
		default:
			facts.Reason = "reason_unknown"
		}
	}
	return facts
}

func wrapCleanupError(action string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", action, err)
}
