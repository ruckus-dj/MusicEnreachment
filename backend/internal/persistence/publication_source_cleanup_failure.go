package persistence

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/uptrace/bun"
)

type publicationSourceCleanupFailureFactsKey struct{}

// WithPublicationSourceCleanupFailureFacts carries bounded primary facts to the
// guarded failure transaction without passing the original error to storage.
func WithPublicationSourceCleanupFailureFacts(ctx context.Context, facts deliverydiagnostic.Facts) context.Context {
	return context.WithValue(ctx, publicationSourceCleanupFailureFactsKey{}, facts.Safe())
}

func publicationSourceCleanupFailureFacts(ctx context.Context) deliverydiagnostic.Facts {
	facts, _ := ctx.Value(publicationSourceCleanupFailureFactsKey{}).(deliverydiagnostic.Facts)
	facts.FillMissing(deliverydiagnostic.Facts{
		Reason: "reason_unknown", Stage: deliverydiagnostic.StageCleaningUp,
		Action: deliverydiagnostic.ActionCleanup, Role: deliverydiagnostic.RoleSourceFile,
		Impact: deliverydiagnostic.ImpactFailed,
	})
	return facts
}

type PublicationSourceCleanupFailureOutcome string

const (
	PublicationSourceCleanupFailureBlocked          PublicationSourceCleanupFailureOutcome = "blocked"
	PublicationSourceCleanupFailureKnown            PublicationSourceCleanupFailureOutcome = "failed"
	PublicationSourceCleanupFailureRecoveryRequired PublicationSourceCleanupFailureOutcome = "recovery_required"
	publicationSourceCleanupDeliveryReturned        PublicationSourceCleanupFailureOutcome = "returned"
)

// FailPublicationSourceCleanupDelivery records a cleanup failure without
// retrying or performing filesystem work. An unresolved start retains recovery
// authority; a matching no-mutation proof can release an otherwise resolved delivery.
// Only the owning sequential runner may call this after its synchronous remover
// has returned, and that runner must not start another item afterward. Recovery
// relies on this owner-returned fence; gate acquisition alone cannot prove callback
// exit after a database connection loss. Watchdogs must not manufacture this state.
func (repository *SetupManagerRepository) FailPublicationSourceCleanupDelivery(ctx context.Context, guard PublicationSourceCleanupDeliveryGuard, safeError string, proof *PublicationSourceCleanupNoMutationProof) (PublicationSourceCleanupFailureOutcome, error) {
	return repository.finishPublicationSourceCleanupDelivery(ctx, guard, safeError, proof, false)
}

// ReturnPublicationSourceCleanupDelivery gives back an exact owning delivery
// after its runner has stopped, without retiring the unfinished reservation.
// It refuses to release a claim with any unexplained native start.
func (repository *SetupManagerRepository) ReturnPublicationSourceCleanupDelivery(ctx context.Context, guard PublicationSourceCleanupDeliveryGuard, proof *PublicationSourceCleanupNoMutationProof) (bool, error) {
	outcome, err := repository.finishPublicationSourceCleanupDelivery(ctx, guard, "", proof, true)
	return outcome == publicationSourceCleanupDeliveryReturned, err
}

func (repository *SetupManagerRepository) finishPublicationSourceCleanupDelivery(ctx context.Context, guard PublicationSourceCleanupDeliveryGuard, safeError string, proof *PublicationSourceCleanupNoMutationProof, retry bool) (PublicationSourceCleanupFailureOutcome, error) {
	blocked := PublicationSourceCleanupFailureBlocked
	if guard.OperationID == uuid.Nil || guard.ApplicationAttempt <= 0 || guard.RiverJobID <= 0 || guard.RiverAttempt <= 0 || guard.ClaimUUID == uuid.Nil || guard.BootUUID == uuid.Nil || guard.DeliveryToken == "" || guard.Epoch == uuid.Nil || guard.PositionID == uuid.Nil || !retry && strings.TrimSpace(safeError) == "" {
		return blocked, fmt.Errorf("finish publication source cleanup delivery: valid guard and failure reason are required")
	}
	if proof != nil && (proof.guard != guard || proof.itemID == uuid.Nil || proof.start.IsZero()) {
		return blocked, nil
	}
	safeError = strings.TrimSpace(safeError)
	facts := publicationSourceCleanupFailureFacts(ctx)
	outcome := blocked
	var diagnosticWritten bool
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("fail publication source cleanup delivery: acquire output gate: %w", err)
		}
		var epoch uuid.UUID
		if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &epoch); err != nil {
			return fmt.Errorf("fail publication source cleanup delivery: read output epoch: %w", err)
		}
		if epoch != guard.Epoch {
			return nil
		}
		var positionID uuid.UUID
		if err := tx.NewRaw(`SELECT id FROM release_track WHERE id=?`, guard.PositionID).Scan(ctx, &positionID); err != nil {
			if err == sql.ErrNoRows {
				return nil
			}
			return fmt.Errorf("fail publication source cleanup delivery: read position: %w", err)
		}

		var operation cleanupDeliveryOperation
		if err := tx.NewRaw(readCleanupDeliveryOperationSQL, guard.OperationID).Scan(ctx, &operation); err != nil {
			if err == sql.ErrNoRows {
				return nil
			}
			return fmt.Errorf("fail publication source cleanup delivery: read operation: %w", err)
		}
		var summary publicationSourceCleanupOperationSnapshot
		if err := decodeStrictJSON(operation.InputSnapshot, &summary); err != nil {
			return fmt.Errorf("fail publication source cleanup delivery: decode operation snapshot: %w", err)
		}
		active := operation.State == "running" || retry && operation.State == "queued"
		if operation.Kind != "cleanup_publication_sources_v1" || !active || operation.Attempt != guard.ApplicationAttempt || operation.RiverJobID == nil || *operation.RiverJobID != guard.RiverJobID || summary.Version != 1 || summary.PositionID != guard.PositionID || summary.OutputEpoch != guard.Epoch {
			return nil
		}
		wantItemState := "claimed"
		if operation.State == "queued" {
			wantItemState = "queued"
		}

		var items []cleanupDeliveryItem
		if err := tx.NewRaw(readCleanupDeliveryItemsSQL, guard.OperationID).Scan(ctx, &items); err != nil && err != sql.ErrNoRows {
			return fmt.Errorf("fail publication source cleanup delivery: read items: %w", err)
		}
		if len(items) == 0 {
			return nil
		}
		var owners []cleanupDeliveryOwner
		if err := tx.NewRaw(readCleanupDeliveryOwnersSQL, guard.OperationID).Scan(ctx, &owners); err != nil && err != sql.ErrNoRows {
			return fmt.Errorf("fail publication source cleanup delivery: read owners: %w", err)
		}
		if len(owners) != len(items) {
			return nil
		}
		var startedIncomplete, completedItems, remainingItems []cleanupDeliveryItem
		var completedOwners []cleanupDeliveryOwner
		var proofWitness string
		matchedProof := false
		for i, item := range items {
			owner := owners[i]
			if item.ID == uuid.Nil || item.OperationID != guard.OperationID || item.PositionID != guard.PositionID || item.Epoch != guard.Epoch || item.PublicationGeneration == uuid.Nil || item.State != wantItemState || len(item.SourceSnapshot) == 0 || item.BorrowerRevision == nil || *item.BorrowerRevision == uuid.Nil {
				return nil
			}
			var frozen publicationSourceCleanupSnapshot
			if err := decodeStrictJSON(item.SourceSnapshot, &frozen); err != nil {
				return fmt.Errorf("fail publication source cleanup delivery: decode frozen source identity: %w", err)
			}
			if frozen.Version != 1 || frozen.WorkID == uuid.Nil || frozen.SourceRootID == uuid.Nil || frozen.SourceLocationID == uuid.Nil || frozen.MediaVariantID == uuid.Nil || frozen.ConfiguredPath == "" || frozen.RelativePath == "" {
				return nil
			}
			if owner.ItemID != item.ID || owner.OperationID != guard.OperationID || owner.ApplicationAttempt != guard.ApplicationAttempt || owner.RiverJobID != guard.RiverJobID || owner.OwnerUUID == uuid.Nil || owner.SourceRootID != frozen.SourceRootID || owner.SourceLocationID != frozen.SourceLocationID || owner.WorkID != frozen.WorkID {
				return nil
			}
			switch {
			case item.MutationClaimUUID == nil && item.MutationStartedAt == nil && item.MutationCompletedAt == nil:
				remainingItems = append(remainingItems, item)
				if proof != nil && proof.itemID == item.ID && proof.startUnacknowledged {
					matchedProof = true
				}
			case wantItemState == "claimed" && item.MutationClaimUUID != nil && *item.MutationClaimUUID == guard.ClaimUUID && item.MutationStartedAt != nil && !item.MutationStartedAt.IsZero() && item.MutationCompletedAt == nil:
				if proof != nil && proof.itemID == item.ID && item.MutationStartedAt.Equal(proof.start) {
					matchedProof, proofWitness = true, item.Witness
					remainingItems = append(remainingItems, item)
				} else {
					startedIncomplete = append(startedIncomplete, item)
				}
			case wantItemState == "claimed" && item.MutationClaimUUID != nil && *item.MutationClaimUUID == guard.ClaimUUID && item.MutationStartedAt != nil && !item.MutationStartedAt.IsZero() && item.MutationCompletedAt != nil && !item.MutationCompletedAt.Before(*item.MutationStartedAt):
				// A completed start is not uncertain; its durable completion remains.
				if retry {
					recorded, err := matchesSourceCleanupCompletion(ctx, tx, frozen)
					if err != nil || !recorded {
						return err
					}
					completedItems = append(completedItems, item)
					completedOwners = append(completedOwners, owner)
				}
			default:
				return nil
			}
		}
		if proof != nil && !matchedProof || retry && (len(startedIncomplete) != 0 || len(remainingItems) == 0) ||
			!retry && !matchedProof && len(startedIncomplete) == 0 {
			return nil
		}

		var riverKind, riverState string
		var riverAttempt int
		var riverArgs []byte
		if err := tx.NewRaw(readCleanupDeliveryRiverSQL, guard.RiverJobID).Scan(ctx, &riverKind, &riverState, &riverAttempt, &riverArgs); err != nil {
			if err == sql.ErrNoRows {
				return nil
			}
			return fmt.Errorf("fail publication source cleanup delivery: read River job: %w", err)
		}
		var args publicationSourceCleanupJobArgs
		if err := decodeStrictJSON(riverArgs, &args); err != nil {
			return fmt.Errorf("fail publication source cleanup delivery: decode River args: %w", err)
		}
		if riverKind != args.Kind() || riverState != "running" || riverAttempt != guard.RiverAttempt || args.OperationID != guard.OperationID {
			return nil
		}
		var claims []PublicationExecutionClaim
		if err := tx.NewSelect().Model(&claims).Where("operation_id=?", guard.OperationID).Order("application_attempt ASC").Scan(ctx); err != nil && err != sql.ErrNoRows {
			return fmt.Errorf("fail publication source cleanup delivery: read execution claims: %w", err)
		}
		if len(claims) != 1 || claims[0].State != "executing" || !publicationSourceCleanupClaimMatches(claims[0], guard) {
			return nil
		}

		if retry {
			if err := transitionCleanupDeliveryTx(ctx, tx, guard, operation, riverArgs, items, owners, 1, `state='queued',stage='queued',started_at=NULL,updated_at=now()`); err != nil {
				return err
			}
			if err := requeuePublicationSourceCleanupDeliveryTx(ctx, tx, guard, operation.State, remainingItems, completedItems, completedOwners); err != nil {
				return err
			}
			if err := verifyCleanupDeliveryRiverTx(ctx, tx, guard, riverArgs); err != nil {
				return err
			}
			outcome = publicationSourceCleanupDeliveryReturned
			return nil
		}

		stage := "finished"
		if len(startedIncomplete) != 0 {
			stage = "cleanup_recovery_required"
		}
		if err := transitionCleanupDeliveryTx(ctx, tx, guard, operation, riverArgs, items, owners, 1,
			`state='failed',stage=?,finished_at=now(),updated_at=now(),safe_error=?`, stage, safeError); err != nil {
			return err
		}
		if len(startedIncomplete) == 0 {
			if err := deleteCleanupDeliveryItemsTx(ctx, tx, guard.OperationID, items, owners); err != nil {
				return err
			}
			if err := releaseCleanupDeliveryClaimTx(ctx, tx, guard, 1); err != nil {
				return err
			}
			outcome = PublicationSourceCleanupFailureKnown
		} else {
			if proofWitness != "" {
				result, err := tx.NewRaw(`UPDATE source_cleanup_item i SET mutation_claim_uuid=NULL,mutation_started_at=NULL
					WHERE id=? AND operation_id=? AND to_jsonb(i)=?::jsonb`, proof.itemID, guard.OperationID, proofWitness).Exec(ctx)
				if err != nil {
					return fmt.Errorf("fail publication source cleanup delivery: clear non-mutation start: %w", err)
				}
				if err := requireRowsAffected(result, 1, "clear publication source cleanup non-mutation start"); err != nil {
					return err
				}
			}
			if err := requirePublicationSourceCleanupRecoveryTx(ctx, tx, guard, startedIncomplete, safeError); err != nil {
				return err
			}
			outcome = PublicationSourceCleanupFailureRecoveryRequired
		}
		var err error
		diagnosticWritten, err = writeTerminalOperationDiagnosticTx(ctx, tx.Tx, OperationDiagnosticOwner{
			OperationID: guard.OperationID, OperationAttempt: guard.ApplicationAttempt,
		}, guard.RiverJobID, facts)
		if err != nil {
			return fmt.Errorf("fail publication source cleanup delivery: save diagnostic: %w", err)
		}
		return verifyCleanupDeliveryRiverTx(ctx, tx, guard, riverArgs)
	})
	if err != nil {
		return blocked, err
	}
	if diagnosticWritten {
		deliverydiagnostic.ReportCommittedFailure(ctx, facts)
	}
	return outcome, nil
}

func requirePublicationSourceCleanupRecoveryTx(ctx context.Context, tx bun.Tx, guard PublicationSourceCleanupDeliveryGuard, startedIncomplete []cleanupDeliveryItem, safeError string) error {
	result, err := tx.NewRaw(`UPDATE source_cleanup_item i SET state='recovery_required',safe_error=?
		WHERE operation_id=? AND to_jsonb(i)::text IN (?)`, safeError, guard.OperationID, bun.List(cleanupDeliveryItemWitnesses(startedIncomplete))).Exec(ctx)
	if err != nil {
		return fmt.Errorf("fail publication source cleanup delivery: mark items recovery required: %w", err)
	}
	if err := requireRowsAffected(result, int64(len(startedIncomplete)), "fail publication source cleanup items"); err != nil {
		return err
	}
	claimResult, err := tx.NewRaw(`UPDATE publication_execution_claim SET state='recovery_required' WHERE `+cleanupDeliveryClaimPredicate,
		cleanupDeliveryClaimArgs(guard)...).Exec(ctx)
	if err != nil {
		return fmt.Errorf("fail publication source cleanup delivery: mark claim recovery required: %w", err)
	}
	if err := requireRowsAffected(claimResult, 1, "fail publication source cleanup claim"); err != nil {
		return err
	}
	return nil
}
