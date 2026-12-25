package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/uptrace/bun"
)

type PublicationSourceCleanupRemovalRequest struct {
	ConfiguredRootPath string
	RelativePath       string
	SizeBytes          int64
	MTime              time.Time
}

type PublicationSourceCleanupRemovalOutcome string

const (
	PublicationSourceCleanupRemovalBlocked          PublicationSourceCleanupRemovalOutcome = "blocked"
	PublicationSourceCleanupRemovalCompleted        PublicationSourceCleanupRemovalOutcome = "completed"
	PublicationSourceCleanupRemovalAlreadyCompleted PublicationSourceCleanupRemovalOutcome = "already_completed"
)

// PublicationSourceCleanupNoMutationProof identifies the exact start written by
// a remover call that did not mutate. Only the synchronous owning call can
// produce it; the durable start alone cannot establish what native code did.
type PublicationSourceCleanupNoMutationProof struct {
	guard  PublicationSourceCleanupDeliveryGuard
	itemID uuid.UUID
	start  time.Time
	// The start transaction returned an error after reading its timestamp.
	// Its exact marker may be present or rolled back; native code never ran.
	startUnacknowledged bool
}

// RemovePublicationSourceCleanupItem performs the durable mutation-start
// fence and invokes remove synchronously after acquiring the exact completion
// transition. Completion is committed only after successful removal. The
// callback must never be deferred to a background mutation.
func (repository *SetupManagerRepository) RemovePublicationSourceCleanupItem(
	ctx context.Context,
	guard PublicationSourceCleanupDeliveryGuard,
	itemID uuid.UUID,
	remove func(context.Context, PublicationSourceCleanupRemovalRequest) (PublicationSourceCleanupNativeOutcome, error),
) (PublicationSourceCleanupRemovalOutcome, *PublicationSourceCleanupNoMutationProof, error) {
	blocked := PublicationSourceCleanupRemovalBlocked
	if itemID == uuid.Nil || remove == nil {
		return blocked, nil, fmt.Errorf("remove publication source cleanup item: item and remover are required")
	}
	var start time.Time
	var existingDone bool
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		witness, err := readPublicationSourceCleanupDeliveryWitness(ctx, tx, guard.OperationID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("remove publication source cleanup item: read delivery witness: %w", err)
		}
		valid, err := validatePublicationSourceCleanupExecutionInputsPhaseTx(ctx, tx, guard, publicationSourceCleanupRemovalPhase)
		if err != nil || !valid {
			return err
		}
		var item SourceCleanupItem
		if err := tx.NewSelect().Model(&item).Where("id=? AND operation_id=?", itemID, guard.OperationID).Scan(ctx); err != nil {
			if err == sql.ErrNoRows {
				return nil
			}
			return fmt.Errorf("remove publication source cleanup item: read item: %w", err)
		}
		if item.State != "claimed" {
			return nil
		}
		if item.MutationClaimUUID != nil {
			if *item.MutationClaimUUID != guard.ClaimUUID || item.MutationStartedAt == nil || item.MutationStartedAt.IsZero() || item.MutationCompletedAt != nil && item.MutationCompletedAt.Before(*item.MutationStartedAt) {
				return nil
			}
			if item.MutationCompletedAt != nil {
				current, err := readPublicationSourceCleanupDeliveryWitness(ctx, tx, guard.OperationID)
				if errors.Is(err, sql.ErrNoRows) || err == nil && current != witness {
					return nil
				}
				if err != nil {
					return fmt.Errorf("remove publication source cleanup item: recheck completed delivery: %w", err)
				}
				var frozen publicationSourceCleanupSnapshot
				if err := decodeStrictJSON(item.SourceSnapshot, &frozen); err != nil {
					return fmt.Errorf("remove publication source cleanup item: decode completed source: %w", err)
				}
				if err := recordSourceCleanupCompletion(ctx, tx, frozen, "native_removed"); err != nil {
					return err
				}
				existingDone = true
				return nil
			}
			return nil
		}
		if item.MutationStartedAt != nil || item.MutationCompletedAt != nil {
			return nil
		}
		if err := tx.NewRaw(`UPDATE source_cleanup_item i SET mutation_claim_uuid=?,mutation_started_at=clock_timestamp()
			WHERE id=? AND operation_id=? AND state='claimed' AND mutation_claim_uuid IS NULL AND mutation_started_at IS NULL AND mutation_completed_at IS NULL`+
			publicationSourceCleanupItemWriteWitnessSQL+` RETURNING mutation_started_at`,
			guard.ClaimUUID, itemID, guard.OperationID, witness, witness).Scan(ctx, &start); err != nil {
			if err == sql.ErrNoRows {
				return nil
			}
			return fmt.Errorf("remove publication source cleanup item: record mutation start: %w", err)
		}
		return nil
	})
	if err != nil {
		if !start.IsZero() {
			return blocked, &PublicationSourceCleanupNoMutationProof{
				guard: guard, itemID: itemID, start: start, startUnacknowledged: true,
			}, err
		}
		return blocked, nil, err
	}
	if existingDone {
		return PublicationSourceCleanupRemovalAlreadyCompleted, nil, nil
	}
	if start.IsZero() {
		return blocked, nil, nil
	}

	var completed, invoked bool
	var native PublicationSourceCleanupNativeOutcome
	// Delivery cancellation must not roll back the completion transition while
	// the synchronous native callback is still executing.
	err = repository.db.RunInTx(context.WithoutCancel(ctx), nil, func(_ context.Context, tx bun.Tx) error {
		witness, err := readPublicationSourceCleanupDeliveryWitness(ctx, tx, guard.OperationID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("remove publication source cleanup item: reread delivery witness: %w", err)
		}
		valid, err := validatePublicationSourceCleanupExecutionInputsPhaseTx(ctx, tx, guard, publicationSourceCleanupRemovalPhase)
		if err != nil || !valid {
			return err
		}
		var item SourceCleanupItem
		if err := tx.NewSelect().Model(&item).Where("id=? AND operation_id=?", itemID, guard.OperationID).Scan(ctx); err != nil {
			if err == sql.ErrNoRows {
				return nil
			}
			return fmt.Errorf("remove publication source cleanup item: reread item: %w", err)
		}
		if item.State != "claimed" || item.MutationClaimUUID == nil || *item.MutationClaimUUID != guard.ClaimUUID || item.MutationStartedAt == nil || !item.MutationStartedAt.Equal(start) || item.MutationCompletedAt != nil {
			return nil
		}
		var frozen publicationSourceCleanupSnapshot
		if err := decodeStrictJSON(item.SourceSnapshot, &frozen); err != nil {
			return fmt.Errorf("remove publication source cleanup item: decode frozen source: %w", err)
		}
		mtime, err := time.Parse(time.RFC3339Nano, frozen.Mtime)
		mtime = fileversion.NormalizeMTime(mtime)
		if err != nil || mtime.IsZero() || frozen.Version != 1 || frozen.ConfiguredPath == "" || frozen.RelativePath == "" || frozen.SizeBytes < 0 {
			return nil
		}
		// Prepare the real completion write before unlink. If authorization is
		// stale or native removal fails, it rolls back to the durable start.
		result, err := tx.NewRaw(`UPDATE source_cleanup_item i SET mutation_completed_at=clock_timestamp()
			WHERE id=? AND operation_id=? AND state='claimed' AND mutation_claim_uuid=? AND mutation_started_at=? AND mutation_completed_at IS NULL`+
			publicationSourceCleanupItemWriteWitnessSQL, itemID, guard.OperationID, guard.ClaimUUID, start, witness, witness).Exec(ctx)
		if err != nil {
			return fmt.Errorf("remove publication source cleanup item: prepare mutation completion: %w", err)
		}
		if err := expectPublicationSourceCleanupWrite(result, 1); err != nil {
			return err
		}
		// Recheck source and delivery facts after any wait on the completion
		// write. The uncommitted completion is valid within the removal phase.
		valid, err = validatePublicationSourceCleanupExecutionInputsPhaseTx(ctx, tx, guard, publicationSourceCleanupRemovalPhase)
		if err != nil {
			return err
		}
		if !valid {
			return errStalePublicationSourceCleanupWrite
		}
		request := PublicationSourceCleanupRemovalRequest{ConfiguredRootPath: frozen.ConfiguredPath, RelativePath: frozen.RelativePath, SizeBytes: frozen.SizeBytes, MTime: mtime}
		if err := ctx.Err(); err != nil {
			return err
		}
		invoked = true
		native, err = remove(ctx, request)
		if err != nil {
			return fmt.Errorf("remove publication source cleanup item: remove source: %w", err)
		}
		if native != PublicationSourceCleanupNativeRemoved {
			return fmt.Errorf("remove publication source cleanup item: native removal did not report success")
		}
		completionCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := recordSourceCleanupCompletion(completionCtx, tx, frozen, "native_removed"); err != nil {
			return err
		}
		completed = true
		return nil
	})
	if !invoked && errors.Is(err, errStalePublicationSourceCleanupWrite) {
		err = nil
	}
	if proof := cleanupNoMutationProof(guard, itemID, start, invoked, native); proof != nil {
		return blocked, proof, err
	}
	if err != nil || !completed {
		return blocked, nil, err
	}
	return PublicationSourceCleanupRemovalCompleted, nil, nil
}

// Only the synchronous call can prove that removal never happened. A
// transaction error after native success cannot establish that fact.
func cleanupNoMutationProof(guard PublicationSourceCleanupDeliveryGuard, itemID uuid.UUID, start time.Time,
	invoked bool, native PublicationSourceCleanupNativeOutcome,
) *PublicationSourceCleanupNoMutationProof {
	if !invoked || native == PublicationSourceCleanupNativeMissingLeaf || native == PublicationSourceCleanupNativeNotRemoved {
		return &PublicationSourceCleanupNoMutationProof{guard: guard, itemID: itemID, start: start}
	}
	return nil
}

const publicationSourceCleanupItemWriteWitnessSQL = `
	AND to_jsonb(i) IN (SELECT value FROM jsonb_array_elements(?::jsonb->'items'))
	AND EXISTS (SELECT 1 FROM operation o WHERE o.id=i.operation_id AND (` + publicationSourceCleanupDeliveryWitnessSQL + `)=?::jsonb)`
