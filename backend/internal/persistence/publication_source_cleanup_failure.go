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
		if err := lockSourceMutationCompatibility(ctx, tx); err != nil {
			return fmt.Errorf("fail publication source cleanup delivery: lock source mutation compatibility: %w", err)
		}
		var epoch uuid.UUID
		if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &epoch); err != nil {
			return fmt.Errorf("fail publication source cleanup delivery: read output epoch: %w", err)
		}
		if epoch != guard.Epoch {
			return nil
		}
		var positionID uuid.UUID
		if err := tx.NewRaw(`SELECT id FROM release_track WHERE id=? FOR UPDATE`, guard.PositionID).Scan(ctx, &positionID); err != nil {
			if err == sql.ErrNoRows {
				return nil
			}
			return fmt.Errorf("fail publication source cleanup delivery: lock position: %w", err)
		}

		var operation Operation
		if err := tx.NewSelect().Model(&operation).Where("id=?", guard.OperationID).For("UPDATE").Scan(ctx); err != nil {
			if err == sql.ErrNoRows {
				return nil
			}
			return fmt.Errorf("fail publication source cleanup delivery: lock operation: %w", err)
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

		var items []SourceCleanupItem
		if err := tx.NewSelect().Model(&items).Where("operation_id=?", guard.OperationID).Order("id ASC").For("UPDATE").Scan(ctx); err != nil && err != sql.ErrNoRows {
			return fmt.Errorf("fail publication source cleanup delivery: lock items: %w", err)
		}
		if len(items) == 0 {
			return nil
		}
		var owners []SourceCleanupOwner
		if err := tx.NewSelect().Model(&owners).Where("operation_id=?", guard.OperationID).Order("item_id ASC").For("UPDATE").Scan(ctx); err != nil && err != sql.ErrNoRows {
			return fmt.Errorf("fail publication source cleanup delivery: lock owners: %w", err)
		}
		if len(owners) != len(items) {
			return nil
		}
		startedIncomplete := make([]uuid.UUID, 0, len(items))
		completedCount := 0
		matchedProof, clearStart := false, false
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
				if proof != nil && proof.itemID == item.ID && proof.startUnacknowledged {
					matchedProof = true
				}
			case wantItemState == "claimed" && item.MutationClaimUUID != nil && *item.MutationClaimUUID == guard.ClaimUUID && item.MutationStartedAt != nil && !item.MutationStartedAt.IsZero() && item.MutationCompletedAt == nil:
				if proof != nil && proof.itemID == item.ID && item.MutationStartedAt.Equal(proof.start) {
					matchedProof, clearStart = true, true
				} else {
					startedIncomplete = append(startedIncomplete, item.ID)
				}
			case wantItemState == "claimed" && item.MutationClaimUUID != nil && *item.MutationClaimUUID == guard.ClaimUUID && item.MutationStartedAt != nil && !item.MutationStartedAt.IsZero() && item.MutationCompletedAt != nil && !item.MutationCompletedAt.Before(*item.MutationStartedAt):
				// A completed start is not uncertain; its durable completion remains.
				if retry {
					recorded, err := matchesSourceCleanupCompletion(ctx, tx, frozen)
					if err != nil || !recorded {
						return err
					}
					completedCount++
				}
			default:
				return nil
			}
		}
		if proof != nil && !matchedProof || retry && (len(startedIncomplete) != 0 || completedCount == len(items)) ||
			!retry && !matchedProof && len(startedIncomplete) == 0 {
			return nil
		}

		var riverKind, riverState string
		var riverAttempt int
		var riverArgs []byte
		if err := tx.NewRaw(`SELECT kind,state,attempt,args FROM river_job WHERE id=? FOR UPDATE`, guard.RiverJobID).Scan(ctx, &riverKind, &riverState, &riverAttempt, &riverArgs); err != nil {
			if err == sql.ErrNoRows {
				return nil
			}
			return fmt.Errorf("fail publication source cleanup delivery: lock River job: %w", err)
		}
		var args publicationSourceCleanupJobArgs
		if err := decodeStrictJSON(riverArgs, &args); err != nil {
			return fmt.Errorf("fail publication source cleanup delivery: decode River args: %w", err)
		}
		if riverKind != args.Kind() || riverState != "running" || riverAttempt != guard.RiverAttempt || args.OperationID != guard.OperationID {
			return nil
		}
		var claims []PublicationExecutionClaim
		if err := tx.NewSelect().Model(&claims).Where("operation_id=?", guard.OperationID).Order("application_attempt ASC").For("UPDATE").Scan(ctx); err != nil && err != sql.ErrNoRows {
			return fmt.Errorf("fail publication source cleanup delivery: lock execution claims: %w", err)
		}
		if len(claims) != 1 || claims[0].State != "executing" || !publicationSourceCleanupClaimMatches(claims[0], guard) {
			return nil
		}

		if clearStart {
			result, err := tx.NewRaw(`UPDATE source_cleanup_item SET mutation_claim_uuid=NULL,mutation_started_at=NULL
				WHERE id=? AND operation_id=? AND state='claimed' AND mutation_claim_uuid=? AND mutation_started_at=? AND mutation_completed_at IS NULL`,
				proof.itemID, guard.OperationID, guard.ClaimUUID, proof.start).Exec(ctx)
			if err != nil {
				return fmt.Errorf("fail publication source cleanup delivery: clear non-mutation start: %w", err)
			}
			if err := requireRowsAffected(result, 1, "clear publication source cleanup non-mutation start"); err != nil {
				return err
			}
		}

		if retry {
			if err := requeuePublicationSourceCleanupDeliveryTx(ctx, tx, guard, operation.State, len(items), completedCount); err != nil {
				return err
			}
			outcome = publicationSourceCleanupDeliveryReturned
			return nil
		}

		stage := "finished"
		if len(startedIncomplete) == 0 {
			if err := releasePublicationSourceCleanupDeliveryTx(ctx, tx, guard, len(owners), len(items), true); err != nil {
				return err
			}
			outcome = PublicationSourceCleanupFailureKnown
		} else {
			stage = "cleanup_recovery_required"
			if err := requirePublicationSourceCleanupRecoveryTx(ctx, tx, guard, startedIncomplete, safeError); err != nil {
				return err
			}
			outcome = PublicationSourceCleanupFailureRecoveryRequired
		}
		operationResult, err := tx.NewRaw(operationWriteSQL(`UPDATE operation SET state='failed',stage=?,finished_at=now(),updated_at=now(),safe_error=?
			WHERE id=? AND kind='cleanup_publication_sources_v1' AND state='running' AND attempt=? AND river_job_id=?`), stage, safeError, guard.OperationID, guard.ApplicationAttempt, guard.RiverJobID).Exec(ctx)
		if err != nil {
			return fmt.Errorf("fail publication source cleanup delivery: fail operation: %w", err)
		}
		if err := requireRowsAffected(operationResult, 1, "fail publication source cleanup operation"); err != nil {
			return err
		}
		diagnosticWritten, err = writeTerminalOperationDiagnosticTx(ctx, tx.Tx, OperationDiagnosticOwner{
			OperationID: guard.OperationID, OperationAttempt: guard.ApplicationAttempt,
		}, guard.RiverJobID, facts)
		if err != nil {
			return fmt.Errorf("fail publication source cleanup delivery: save diagnostic: %w", err)
		}
		return nil
	})
	if err != nil {
		return blocked, err
	}
	if diagnosticWritten {
		deliverydiagnostic.ReportCommittedFailure(ctx, facts)
	}
	return outcome, nil
}

func requirePublicationSourceCleanupRecoveryTx(ctx context.Context, tx bun.Tx, guard PublicationSourceCleanupDeliveryGuard, startedIncomplete []uuid.UUID, safeError string) error {
	for _, itemID := range startedIncomplete {
		result, err := tx.NewRaw(`UPDATE source_cleanup_item SET state='recovery_required',safe_error=? WHERE id=? AND operation_id=? AND state='claimed' AND mutation_claim_uuid=? AND mutation_started_at IS NOT NULL AND mutation_completed_at IS NULL`, safeError, itemID, guard.OperationID, guard.ClaimUUID).Exec(ctx)
		if err != nil {
			return fmt.Errorf("fail publication source cleanup delivery: mark item recovery required: %w", err)
		}
		if err := requireRowsAffected(result, 1, "fail publication source cleanup item"); err != nil {
			return err
		}
	}
	claimResult, err := tx.NewRaw(`UPDATE publication_execution_claim SET state='recovery_required' WHERE operation_id=? AND application_attempt=? AND river_job_id=? AND river_attempt=? AND claim_uuid=? AND boot_uuid=? AND delivery_token=? AND epoch=? AND state='executing'`, guard.OperationID, guard.ApplicationAttempt, guard.RiverJobID, guard.RiverAttempt, guard.ClaimUUID, guard.BootUUID, guard.DeliveryToken, guard.Epoch).Exec(ctx)
	if err != nil {
		return fmt.Errorf("fail publication source cleanup delivery: mark claim recovery required: %w", err)
	}
	if err := requireRowsAffected(claimResult, 1, "fail publication source cleanup claim"); err != nil {
		return err
	}
	return nil
}
