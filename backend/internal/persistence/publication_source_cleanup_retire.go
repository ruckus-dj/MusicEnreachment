package persistence

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/uptrace/bun"
)

type publicationSourceCleanupRetirementMode uint8

const (
	retirePublicationSourceCleanupDisabled publicationSourceCleanupRetirementMode = iota + 1
	retirePublicationSourceCleanupUnstartedFailure
)

// FailUnstartedPublicationSourceCleanupDelivery retires an exact claimed delivery
// whose remaining items could not safely start. It never retires an unchecked
// start or drops a completed prefix's receipt.
func (repository *SetupManagerRepository) FailUnstartedPublicationSourceCleanupDelivery(ctx context.Context, guard PublicationSourceCleanupDeliveryGuard, reason string) (bool, error) {
	return repository.retirePublicationSourceCleanupDelivery(ctx, guard, reason, retirePublicationSourceCleanupUnstartedFailure)
}

func (repository *SetupManagerRepository) retirePublicationSourceCleanupDelivery(ctx context.Context, guard PublicationSourceCleanupDeliveryGuard, reason string, mode publicationSourceCleanupRetirementMode) (bool, error) {
	if mode != retirePublicationSourceCleanupDisabled && mode != retirePublicationSourceCleanupUnstartedFailure {
		return false, fmt.Errorf("retire publication source cleanup: invalid retirement mode")
	}
	if guard.OperationID == uuid.Nil || guard.ApplicationAttempt <= 0 || guard.RiverJobID <= 0 || guard.RiverAttempt <= 0 || guard.ClaimUUID == uuid.Nil || guard.BootUUID == uuid.Nil || strings.TrimSpace(guard.DeliveryToken) == "" || guard.Epoch == uuid.Nil || guard.PositionID == uuid.Nil || strings.TrimSpace(reason) == "" {
		return false, fmt.Errorf("retire publication source cleanup: valid delivery guard and reason are required")
	}
	facts := publicationSourceCleanupFailureFacts(ctx)
	var retired, diagnosticWritten bool
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("retire publication source cleanup: acquire output gate: %w", err)
		}
		if mode == retirePublicationSourceCleanupDisabled {
			if err := lockPublicationSourceCleanupPolicy(ctx, tx, true); err != nil {
				return fmt.Errorf("retire publication source cleanup: lock cleanup policy: %w", err)
			}
		}
		if mode == retirePublicationSourceCleanupDisabled {
			var enabledValue string
			err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='publication_remove_sources'`).Scan(ctx, &enabledValue)
			enabled := false
			switch err {
			case nil:
				var parseErr error
				enabled, parseErr = strconv.ParseBool(enabledValue)
				if parseErr != nil {
					return fmt.Errorf("retire publication source cleanup: parse publication_remove_sources: %w", parseErr)
				}
			case sql.ErrNoRows:
			default:
				return fmt.Errorf("retire publication source cleanup: read publication_remove_sources: %w", err)
			}
			if enabled {
				return nil
			}
		}
		var epoch uuid.UUID
		if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &epoch); err != nil {
			return fmt.Errorf("retire publication source cleanup: read output epoch: %w", err)
		}
		if epoch != guard.Epoch {
			return nil
		}
		var positionID uuid.UUID
		if err := tx.NewRaw(`SELECT id FROM release_track WHERE id=?`, guard.PositionID).Scan(ctx, &positionID); err != nil {
			if err == sql.ErrNoRows {
				return nil
			}
			return fmt.Errorf("retire publication source cleanup: read position: %w", err)
		}
		var operation cleanupDeliveryOperation
		if err := tx.NewRaw(readCleanupDeliveryOperationSQL, guard.OperationID).Scan(ctx, &operation); err != nil {
			if err == sql.ErrNoRows {
				return nil
			}
			return fmt.Errorf("retire publication source cleanup: read operation: %w", err)
		}
		var summary publicationSourceCleanupOperationSnapshot
		if err := decodeStrictJSON(operation.InputSnapshot, &summary); err != nil {
			return fmt.Errorf("retire publication source cleanup: decode operation snapshot: %w", err)
		}
		if operation.Kind != "cleanup_publication_sources_v1" || (operation.State != "queued" && operation.State != "running") || operation.Attempt != guard.ApplicationAttempt || operation.RiverJobID == nil || *operation.RiverJobID != guard.RiverJobID || summary.Version != 1 || summary.PositionID != guard.PositionID || summary.OutputEpoch != guard.Epoch {
			return nil
		}
		var items []cleanupDeliveryItem
		if err := tx.NewRaw(readCleanupDeliveryItemsSQL, guard.OperationID).Scan(ctx, &items); err != nil && err != sql.ErrNoRows {
			return fmt.Errorf("retire publication source cleanup: read items: %w", err)
		}
		if len(items) == 0 {
			return nil
		}
		var owners []cleanupDeliveryOwner
		if err := tx.NewRaw(readCleanupDeliveryOwnersSQL, guard.OperationID).Scan(ctx, &owners); err != nil && err != sql.ErrNoRows {
			return fmt.Errorf("retire publication source cleanup: read owners: %w", err)
		}
		if len(owners) != len(items) {
			return nil
		}
		for i, item := range items {
			owner := owners[i]
			unstarted := item.MutationClaimUUID == nil && item.MutationStartedAt == nil && item.MutationCompletedAt == nil
			completed := mode == retirePublicationSourceCleanupUnstartedFailure && operation.State == "running" &&
				item.MutationClaimUUID != nil && *item.MutationClaimUUID == guard.ClaimUUID &&
				item.MutationStartedAt != nil && !item.MutationStartedAt.IsZero() &&
				item.MutationCompletedAt != nil && !item.MutationCompletedAt.Before(*item.MutationStartedAt)
			if item.ID == uuid.Nil || item.OperationID != guard.OperationID || item.PositionID != guard.PositionID || item.Epoch != guard.Epoch || item.PublicationGeneration == uuid.Nil || item.BorrowerRevision == nil || *item.BorrowerRevision == uuid.Nil || !unstarted && !completed {
				return nil
			}
			wantState := "queued"
			if operation.State == "running" {
				wantState = "claimed"
			}
			if item.State != wantState || len(item.SourceSnapshot) == 0 {
				return nil
			}
			var frozen publicationSourceCleanupSnapshot
			if err := decodeStrictJSON(item.SourceSnapshot, &frozen); err != nil {
				return fmt.Errorf("retire publication source cleanup: decode frozen source identity: %w", err)
			}
			if frozen.Version != 1 || frozen.WorkID == uuid.Nil || frozen.SourceRootID == uuid.Nil || frozen.SourceLocationID == uuid.Nil || frozen.MediaVariantID == uuid.Nil || frozen.ConfiguredPath == "" || frozen.RelativePath == "" || owner.ItemID != item.ID || owner.OperationID != guard.OperationID || owner.ApplicationAttempt != guard.ApplicationAttempt || owner.RiverJobID != guard.RiverJobID || owner.OwnerUUID == uuid.Nil || owner.SourceRootID != frozen.SourceRootID || owner.SourceLocationID != frozen.SourceLocationID || owner.WorkID != frozen.WorkID {
				return nil
			}
			if completed {
				recorded, err := matchesSourceCleanupCompletion(ctx, tx, frozen)
				if err != nil || !recorded {
					return err
				}
			}
		}
		var riverKind, riverState string
		var riverAttempt int
		var riverArgs []byte
		if err := tx.NewRaw(readCleanupDeliveryRiverSQL, guard.RiverJobID).Scan(ctx, &riverKind, &riverState, &riverAttempt, &riverArgs); err != nil {
			if err == sql.ErrNoRows {
				return nil
			}
			return fmt.Errorf("retire publication source cleanup: read River job: %w", err)
		}
		var args publicationSourceCleanupJobArgs
		if err := decodeStrictJSON(riverArgs, &args); err != nil {
			return fmt.Errorf("retire publication source cleanup: decode River args: %w", err)
		}
		if riverKind != args.Kind() || riverState != "running" || riverAttempt != guard.RiverAttempt || args.OperationID != guard.OperationID {
			return nil
		}
		var claims []PublicationExecutionClaim
		if err := tx.NewSelect().Model(&claims).Where("operation_id=?", guard.OperationID).Order("application_attempt ASC").Scan(ctx); err != nil && err != sql.ErrNoRows {
			return fmt.Errorf("retire publication source cleanup: read execution claims: %w", err)
		}
		if mode == retirePublicationSourceCleanupDisabled {
			if len(claims) > 1 || (len(claims) == 1 && (claims[0].State != "executing" || !publicationSourceCleanupClaimMatches(claims[0], guard))) || (operation.State == "running" && len(claims) != 1) {
				return nil
			}
		} else if len(claims) != 1 || claims[0].State != "executing" || !publicationSourceCleanupClaimMatches(claims[0], guard) {
			return nil
		}
		if err := transitionCleanupDeliveryTx(ctx, tx, guard, operation, riverArgs, items, owners, len(claims), `state='failed',stage='finished',finished_at=now(),updated_at=now(),safe_error=?`, strings.TrimSpace(reason)); err != nil {
			return err
		}
		if err := deleteCleanupDeliveryItemsTx(ctx, tx, guard.OperationID, items, owners); err != nil {
			return err
		}
		if err := releaseCleanupDeliveryClaimTx(ctx, tx, guard, len(claims)); err != nil {
			return err
		}
		if mode == retirePublicationSourceCleanupUnstartedFailure {
			var err error
			diagnosticWritten, err = writeTerminalOperationDiagnosticTx(ctx, tx.Tx, OperationDiagnosticOwner{
				OperationID: guard.OperationID, OperationAttempt: guard.ApplicationAttempt,
			}, guard.RiverJobID, facts)
			if err != nil {
				return fmt.Errorf("retire publication source cleanup: save diagnostic: %w", err)
			}
		}
		if err := verifyCleanupDeliveryRiverTx(ctx, tx, guard, riverArgs); err != nil {
			return err
		}
		retired = true
		return nil
	})
	if err != nil {
		return false, err
	}
	if retired && diagnosticWritten {
		deliverydiagnostic.ReportCommittedFailure(ctx, facts)
	}
	return retired, nil
}

type cleanupDeliveryOperation struct {
	Operation
	Witness string
}

type cleanupDeliveryItem struct {
	SourceCleanupItem
	Witness string
}

type cleanupDeliveryOwner struct {
	SourceCleanupOwner
	Witness string
}

const (
	readCleanupDeliveryOperationSQL = `SELECT o.*,to_jsonb(o)::text AS witness FROM operation o WHERE id=?`
	readCleanupDeliveryItemsSQL     = `SELECT i.*,to_jsonb(i)::text AS witness FROM source_cleanup_item i WHERE operation_id=? ORDER BY id`
	readCleanupDeliveryOwnersSQL    = `SELECT o.*,to_jsonb(o)::text AS witness FROM source_cleanup_owner o WHERE operation_id=? ORDER BY item_id`
	readCleanupDeliveryRiverSQL     = `SELECT kind,state,attempt,args FROM river_job WHERE id=?`
	cleanupDeliveryRiverMatchesSQL  = `EXISTS (SELECT 1 FROM river_job
		WHERE id=? AND kind='cleanup_publication_sources_v1' AND state='running' AND attempt=? AND args=?::jsonb)`
	cleanupDeliveryClaimPredicate = `operation_id=? AND application_attempt=? AND river_job_id=? AND river_attempt=?
		AND claim_uuid=? AND boot_uuid=? AND delivery_token=? AND epoch=? AND state='executing'`
)

func cleanupDeliveryItemWitnesses(items []cleanupDeliveryItem) []string {
	witnesses := make([]string, len(items))
	for i, item := range items {
		witnesses[i] = item.Witness
	}
	return witnesses
}

func cleanupDeliveryOwnerWitnesses(owners []cleanupDeliveryOwner) []string {
	witnesses := make([]string, len(owners))
	for i, owner := range owners {
		witnesses[i] = owner.Witness
	}
	return witnesses
}

func cleanupDeliveryClaimArgs(guard PublicationSourceCleanupDeliveryGuard) []any {
	return []any{guard.OperationID, guard.ApplicationAttempt, guard.RiverJobID, guard.RiverAttempt,
		guard.ClaimUUID, guard.BootUUID, guard.DeliveryToken, guard.Epoch}
}

// Use the real operation transition first, before touching its child rows, as
// in the start path. Read-only authority stays nonlocking; the child mutations
// below recheck their individual witnesses after any concurrent target write.
func transitionCleanupDeliveryTx(ctx context.Context, tx bun.Tx, guard PublicationSourceCleanupDeliveryGuard, operation cleanupDeliveryOperation, riverArgs []byte, items []cleanupDeliveryItem, owners []cleanupDeliveryOwner, claimCount int, set string, values ...any) error {
	result, err := tx.NewRaw(operationWriteSQL(`UPDATE operation SET `+set+`
		WHERE id=? AND to_jsonb(operation)=?::jsonb
		AND `+cleanupDeliveryRiverMatchesSQL+`
		AND (SELECT count(*) FROM publication_execution_claim c WHERE c.operation_id=operation.id)=?
		AND (SELECT count(*) FROM source_cleanup_item i WHERE i.operation_id=operation.id)=?
		AND NOT EXISTS (SELECT 1 FROM source_cleanup_item i WHERE i.operation_id=operation.id AND to_jsonb(i)::text NOT IN (?))
		AND (SELECT count(*) FROM source_cleanup_owner o WHERE o.operation_id=operation.id)=?
		AND NOT EXISTS (SELECT 1 FROM source_cleanup_owner o WHERE o.operation_id=operation.id AND to_jsonb(o)::text NOT IN (?))`),
		append(values, guard.OperationID, operation.Witness, guard.RiverJobID, guard.RiverAttempt, string(riverArgs),
			claimCount, len(items), bun.List(cleanupDeliveryItemWitnesses(items)), len(owners), bun.List(cleanupDeliveryOwnerWitnesses(owners)))...).Exec(ctx)
	if err != nil {
		return fmt.Errorf("transition publication source cleanup operation: %w", err)
	}
	return requireRowsAffected(result, 1, "transition publication source cleanup operation")
}

// River does not take the application gates. Check the same delivery again
// after the writes in case any of them waited beyond the earlier snapshot.
func verifyCleanupDeliveryRiverTx(ctx context.Context, tx bun.Tx, guard PublicationSourceCleanupDeliveryGuard, args []byte) error {
	var matches bool
	if err := tx.NewRaw(`SELECT `+cleanupDeliveryRiverMatchesSQL, guard.RiverJobID, guard.RiverAttempt, string(args)).Scan(ctx, &matches); err != nil {
		return fmt.Errorf("verify publication source cleanup delivery: %w", err)
	}
	if !matches {
		return fmt.Errorf("publication source cleanup River delivery changed")
	}
	return nil
}

// Durable source_cleanup_completion receipts are independent of these rows.
func deleteCleanupDeliveryItemsTx(ctx context.Context, tx bun.Tx, operationID uuid.UUID, items []cleanupDeliveryItem, owners []cleanupDeliveryOwner) error {
	if len(items) == 0 {
		return nil
	}
	result, err := tx.NewRaw(`DELETE FROM source_cleanup_owner o WHERE operation_id=? AND to_jsonb(o)::text IN (?)`,
		operationID, bun.List(cleanupDeliveryOwnerWitnesses(owners))).Exec(ctx)
	if err != nil {
		return fmt.Errorf("delete publication source cleanup owners: %w", err)
	}
	if err := requireRowsAffected(result, int64(len(owners)), "delete publication source cleanup owners"); err != nil {
		return err
	}
	result, err = tx.NewRaw(`DELETE FROM source_cleanup_item i WHERE operation_id=? AND to_jsonb(i)::text IN (?)`,
		operationID, bun.List(cleanupDeliveryItemWitnesses(items))).Exec(ctx)
	if err != nil {
		return fmt.Errorf("delete publication source cleanup items: %w", err)
	}
	return requireRowsAffected(result, int64(len(items)), "delete publication source cleanup items")
}

func releaseCleanupDeliveryClaimTx(ctx context.Context, tx bun.Tx, guard PublicationSourceCleanupDeliveryGuard, claimCount int) error {
	if claimCount != 0 {
		result, err := tx.NewRaw(`DELETE FROM publication_execution_claim WHERE `+cleanupDeliveryClaimPredicate, cleanupDeliveryClaimArgs(guard)...).Exec(ctx)
		if err != nil {
			return fmt.Errorf("delete publication source cleanup claim: %w", err)
		}
		if err := requireRowsAffected(result, 1, "delete publication source cleanup claim"); err != nil {
			return err
		}
	}
	// A claim may have been inserted while the operation UPDATE waited for its
	// row. Recheck absence in a fresh snapshot after that write.
	var hasClaim bool
	if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM publication_execution_claim WHERE operation_id=?)`, guard.OperationID).Scan(ctx, &hasClaim); err != nil {
		return fmt.Errorf("verify publication source cleanup claim release: %w", err)
	}
	if hasClaim {
		return fmt.Errorf("publication source cleanup claim changed")
	}
	return nil
}
