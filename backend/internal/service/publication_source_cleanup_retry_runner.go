package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/filedecision"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type publicationSourceCleanupExplicitRetryRepository interface {
	LoadPublicationSourceCleanupExplicitRetryDelivery(context.Context, uuid.UUID) (persistence.PublicationSourceCleanupExplicitRetryDeliveryInput, error)
	ClaimPublicationSourceCleanupExplicitRetryDelivery(context.Context, persistence.PublicationSourceCleanupDeliveryGuard) (persistence.PublicationDeliveryClaimOutcome, error)
	ResolvePublicationSourceCleanupRetryItem(context.Context, persistence.PublicationSourceCleanupDeliveryGuard, uuid.UUID, func(context.Context, persistence.PublicationSourceCleanupRemovalRequest) (persistence.PublicationSourceCleanupNativeOutcome, error)) (persistence.PublicationSourceCleanupRetryResolutionOutcome, error)
	SettlePublicationSourceCleanupExplicitRetry(context.Context, persistence.PublicationSourceCleanupDeliveryGuard) (bool, error)
	FailPublicationSourceCleanupExplicitRetryDelivery(context.Context, persistence.PublicationSourceCleanupDeliveryGuard, string) (bool, error)
}

type publicationSourceCleanupOutcomeRemover interface {
	RemoveWithOutcome(context.Context, string, string, int64, time.Time) (sourcefs.SourceRemovalOutcome, error)
}

// PublicationSourceCleanupExplicitRetryRunner executes only an explicitly
// admitted retry, with a fresh claim unrelated to the original delivery.
type PublicationSourceCleanupExplicitRetryRunner struct {
	repository publicationSourceCleanupExplicitRetryRepository
	remover    publicationSourceCleanupOutcomeRemover
	bootUUID   uuid.UUID
}

func NewPublicationSourceCleanupExplicitRetryRunner(repository publicationSourceCleanupExplicitRetryRepository, remover publicationSourceCleanupOutcomeRemover, bootUUID uuid.UUID) (*PublicationSourceCleanupExplicitRetryRunner, error) {
	if repository == nil || remover == nil || bootUUID == uuid.Nil {
		return nil, fmt.Errorf("explicit publication source cleanup retry runner requires repository, remover, and boot identity")
	}
	return &PublicationSourceCleanupExplicitRetryRunner{repository: repository, remover: remover, bootUUID: bootUUID}, nil
}

func (runner *PublicationSourceCleanupExplicitRetryRunner) ExecutePublicationSourceCleanupExplicitRetry(ctx context.Context, operationID uuid.UUID, riverJobID int64, riverAttempt int) (PublicationSourceCleanupRunOutcome, error) {
	if ctx == nil || operationID == uuid.Nil || riverJobID <= 0 || riverAttempt <= 0 {
		return PublicationSourceCleanupBlocked, fmt.Errorf("execute explicit publication source cleanup retry: valid live context and delivery identity are required")
	}
	if err := ctx.Err(); err != nil {
		return PublicationSourceCleanupBlocked, err
	}
	input, err := runner.repository.LoadPublicationSourceCleanupExplicitRetryDelivery(ctx, operationID)
	if err != nil {
		return PublicationSourceCleanupBlocked, fmt.Errorf("load explicit publication source cleanup retry: %w", err)
	}
	if input.OperationID != operationID || input.ApplicationAttempt <= 0 || input.Epoch == uuid.Nil || input.PositionID == uuid.Nil || len(input.ItemIDs) == 0 {
		return PublicationSourceCleanupBlocked, fmt.Errorf("load explicit publication source cleanup retry: invalid delivery input")
	}
	claimID, err := uuid.NewRandom()
	if err != nil {
		return PublicationSourceCleanupBlocked, fmt.Errorf("create explicit publication source cleanup retry claim identity: %w", err)
	}
	tokenID, err := uuid.NewRandom()
	if err != nil {
		return PublicationSourceCleanupBlocked, fmt.Errorf("create explicit publication source cleanup retry delivery token: %w", err)
	}
	guard := persistence.PublicationSourceCleanupDeliveryGuard{
		OperationID: operationID, ApplicationAttempt: input.ApplicationAttempt, RiverJobID: riverJobID,
		RiverAttempt: riverAttempt, ClaimUUID: claimID, BootUUID: runner.bootUUID,
		DeliveryToken: tokenID.String(), Epoch: input.Epoch, PositionID: input.PositionID,
	}
	claim, err := runner.repository.ClaimPublicationSourceCleanupExplicitRetryDelivery(ctx, guard)
	if err != nil {
		cause := fmt.Errorf("claim explicit publication source cleanup retry delivery: %w", err)
		if isPublicationSourceCleanupInterruption(err) {
			// If the claim committed, this exact grant was already consumed.
			// Return it through the explicit recovery protocol, never by
			// making the one-shot grant available to another delivery.
			return runner.failAfterStop(ctx, guard, cause)
		}
		return PublicationSourceCleanupBlocked, cause
	}
	if claim != persistence.PublicationDeliveryAcquired {
		return PublicationSourceCleanupBlocked, nil
	}
	for _, itemID := range input.ItemIDs {
		var nativeDecision filedecision.Kind
		resolution, resolveErr := runner.repository.ResolvePublicationSourceCleanupRetryItem(ctx, guard, itemID, func(ctx context.Context, request persistence.PublicationSourceCleanupRemovalRequest) (persistence.PublicationSourceCleanupNativeOutcome, error) {
			outcome, err := runner.remover.RemoveWithOutcome(ctx, request.ConfiguredRootPath, request.RelativePath, request.SizeBytes, request.MTime)
			native := publicationSourceCleanupNativeOutcome(outcome)
			if native == persistence.PublicationSourceCleanupNativeRemoved && err == nil {
				nativeDecision = filedecision.RecoveryRequired
				return native, nil
			}
			missingLeaf := native == persistence.PublicationSourceCleanupNativeMissingLeaf &&
				errors.Is(err, fs.ErrNotExist) && !errors.Is(err, sourcefs.ErrSourcePathUnavailable)
			if errors.Is(err, sourcefs.ErrSourcePathUnavailable) && native == persistence.PublicationSourceCleanupNativeMissingLeaf {
				native = persistence.PublicationSourceCleanupNativeNotRemoved
			}
			if native != persistence.PublicationSourceCleanupNativeNotRemoved && !missingLeaf {
				native = persistence.PublicationSourceCleanupNativeUnresolved
			}
			if err == nil {
				err = fmt.Errorf("native source remover returned inconsistent outcome %d", outcome)
			}
			if native == persistence.PublicationSourceCleanupNativeUnresolved {
				outcome = sourcefs.SourceRemovalUncertain
			}
			err = classifyPublicationSourceRemoval(native, deliverydiagnostic.WithFacts(err, describeNativePublicationSourceCleanupFailure(ctx, outcome, err)))
			nativeDecision = filedecision.KindOf(err)
			return native, err
		})
		if resolveErr != nil {
			if errors.Is(resolveErr, persistence.ErrPublicationSourceCleanupRetryNoMutationUnrecorded) {
				// Keep the native decision without acknowledging the missing
				// no-mutation journal entry.
				if nativeDecision != filedecision.RecoveryRequired {
					resolveErr = filedecision.WithKind(resolveErr, nativeDecision)
				}
				return PublicationSourceCleanupBlocked, fmt.Errorf("resolve explicit publication source cleanup retry item: %w", resolveErr)
			}
			resolveErr = filedecision.WithKind(resolveErr, nativeDecision)
			// A consumed retry is deliberately one-shot, even when its native
			// no-op was proved. The journal and owner-return fence are the
			// inputs for a separate, explicitly authorized replacement.
			return runner.failAfterStop(ctx, guard, fmt.Errorf("resolve explicit publication source cleanup retry item: %w", resolveErr))
		}
		if resolution != persistence.PublicationSourceCleanupRetryResolutionCompleted && resolution != persistence.PublicationSourceCleanupRetryResolutionAlreadyCompleted {
			return runner.failAfterStop(ctx, guard, fmt.Errorf("resolve explicit publication source cleanup retry item: blocked for item %s", itemID))
		}
	}
	settlementCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	settled, err := runner.repository.SettlePublicationSourceCleanupExplicitRetry(settlementCtx, guard)
	if err != nil {
		return runner.failAfterStop(ctx, guard, filedecision.WithKind(fmt.Errorf("settle explicit publication source cleanup retry: %w", err), filedecision.RecoveryRequired))
	}
	if !settled {
		return runner.failAfterStop(ctx, guard, fmt.Errorf("settle explicit publication source cleanup retry: settlement was not acknowledged"))
	}
	return PublicationSourceCleanupCompleted, nil
}

func (runner *PublicationSourceCleanupExplicitRetryRunner) failAfterStop(ctx context.Context, guard persistence.PublicationSourceCleanupDeliveryGuard, cause error) (PublicationSourceCleanupRunOutcome, error) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	facts := describePublicationSourceCleanupFailure(cause)
	failed, err := runner.repository.FailPublicationSourceCleanupExplicitRetryDelivery(
		persistence.WithPublicationSourceCleanupFailureFacts(cleanupCtx, facts), guard, publicationSourceCleanupSafeError)
	if err != nil {
		return PublicationSourceCleanupBlocked, errors.Join(cause, fmt.Errorf("record explicit publication source cleanup retry failure: %w", err))
	}
	if !failed {
		return PublicationSourceCleanupBlocked, cause
	}
	return PublicationSourceCleanupRecoveryRequired, filedecision.WithKind(cause, filedecision.RecoveryRequired)
}
