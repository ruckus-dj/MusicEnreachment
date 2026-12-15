package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/uptrace/bun"
)

// FailPublicationSourceCleanupExplicitRetryDelivery persists the owner-returned
// fence after the sequential retry runner has stopped all further callbacks.
// SQL identity checks cannot prove callback exit; watchdogs must not call this.
func (repository *SetupManagerRepository) FailPublicationSourceCleanupExplicitRetryDelivery(ctx context.Context, guard PublicationSourceCleanupDeliveryGuard, safeError string) (bool, error) {
	if guard.OperationID == uuid.Nil || guard.ApplicationAttempt <= 0 || guard.RiverJobID <= 0 || guard.RiverAttempt <= 0 || guard.ClaimUUID == uuid.Nil || guard.BootUUID == uuid.Nil || guard.DeliveryToken == "" || guard.Epoch == uuid.Nil || guard.PositionID == uuid.Nil || strings.TrimSpace(safeError) == "" {
		return false, fmt.Errorf("fail explicit publication source cleanup retry delivery: valid guard and safe error are required")
	}
	safeError = strings.TrimSpace(safeError)
	facts := publicationSourceCleanupFailureFacts(ctx)
	var failed, diagnosticWritten bool
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var retry Operation
		if err := tx.NewSelect().Model(&retry).Where("id=?", guard.OperationID).Scan(ctx); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("fail explicit publication source cleanup retry delivery: read operation: %w", err)
		}
		var summary publicationSourceCleanupRetryOperationSnapshot
		if err := decodeStrictJSON(retry.InputSnapshot, &summary); err != nil {
			return fmt.Errorf("fail explicit publication source cleanup retry delivery: decode operation snapshot: %w", err)
		}
		if retry.Kind != "retry_publication_sources_v1" || retry.State != "running" || retry.Stage != "cleanup_retry_running" || retry.Attempt != guard.ApplicationAttempt || retry.RiverJobID == nil || *retry.RiverJobID != guard.RiverJobID || summary.Version != 1 || summary.PositionID != guard.PositionID || summary.OutputEpoch != guard.Epoch || summary.OriginalOperationID == uuid.Nil || summary.OriginalClaimUUID == uuid.Nil {
			return nil
		}
		var claims []PublicationExecutionClaim
		if err := tx.NewSelect().Model(&claims).Where("operation_id=?", guard.OperationID).Order("application_attempt ASC").Scan(ctx); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("fail explicit publication source cleanup retry delivery: read claim: %w", err)
		}
		if len(claims) != 1 || claims[0].State != "executing" || !cleanupRetryClaimMatchesContext(ctx, claims[0], guard) {
			return nil
		}

		var grants []SourceCleanupExplicitRetry
		if err := tx.NewSelect().Model(&grants).Where("recovery_operation_id=?", guard.OperationID).Scan(ctx); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("fail explicit publication source cleanup retry delivery: read grant: %w", err)
		}
		if len(grants) != 1 {
			return nil
		}
		grant := grants[0]
		if grant.ConsumedApplicationAttempt == nil || *grant.ConsumedApplicationAttempt != guard.ApplicationAttempt || grant.ConsumedRiverJobID == nil || *grant.ConsumedRiverJobID != guard.RiverJobID || grant.ConsumedClaimUUID == nil || *grant.ConsumedClaimUUID != guard.ClaimUUID || grant.RecoveryOperationID != guard.OperationID || grant.PositionID != guard.PositionID || grant.Epoch != guard.Epoch || grant.OriginalOperationID != summary.OriginalOperationID || grant.OriginalClaimUUID != summary.OriginalClaimUUID {
			return nil
		}
		if exact, err := publicationSourceCleanupRetryOwnershipMatches(ctx, tx, guard.OperationID, grant.OriginalOperationID); err != nil || !exact {
			return err
		}

		var original Operation
		if err := tx.NewSelect().Model(&original).Where("id=?", summary.OriginalOperationID).Scan(ctx); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("fail explicit publication source cleanup retry delivery: read original operation: %w", err)
		}
		var originalSummary publicationSourceCleanupOperationSnapshot
		if decodeStrictJSON(original.InputSnapshot, &originalSummary) != nil || original.Kind != "cleanup_publication_sources_v1" || original.State != "failed" || original.Stage != "cleanup_recovery_required" || original.Attempt != grant.OriginalApplicationAttempt || original.RiverJobID == nil || *original.RiverJobID != grant.OriginalRiverJobID || originalSummary.Version != 1 || originalSummary.PositionID != guard.PositionID || originalSummary.OutputEpoch != guard.Epoch {
			return nil
		}
		var oldClaim PublicationExecutionClaim
		if err := tx.NewSelect().Model(&oldClaim).Where("operation_id=?", original.ID).Scan(ctx); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("fail explicit publication source cleanup retry delivery: read original claim: %w", err)
		}
		oldGuard := PublicationSourceCleanupDeliveryGuard{OperationID: original.ID, ApplicationAttempt: original.Attempt, RiverJobID: *original.RiverJobID, RiverAttempt: oldClaim.RiverAttempt, ClaimUUID: oldClaim.ClaimUUID, BootUUID: oldClaim.BootUUID, DeliveryToken: oldClaim.DeliveryToken, Epoch: guard.Epoch, PositionID: guard.PositionID}
		if oldGuard.ClaimUUID != grant.OriginalClaimUUID || oldGuard.ClaimUUID != summary.OriginalClaimUUID || oldClaim.State != grantBindingOriginalClaimState(grant.Binding) {
			return nil
		}
		binding, err := readPublicationSourceCleanupRetryBinding(ctx, tx, oldGuard, oldClaim, originalSummary)
		if err != nil {
			return fmt.Errorf("fail explicit publication source cleanup retry delivery: read retained binding: %w", err)
		}
		matches, err := publicationSourceCleanupRetryBindingMatches(ctx, tx, binding, grant)
		if err != nil {
			return fmt.Errorf("fail explicit publication source cleanup retry delivery: compare retained binding: %w", err)
		}
		if !matches {
			return nil
		}
		referencesMatch, err := retryItemReferencesMatch(ctx, tx, binding, grant.ID, original.ID)
		if err != nil {
			return fmt.Errorf("fail explicit publication source cleanup retry delivery: verify retained references: %w", err)
		}
		if !referencesMatch {
			return nil
		}
		var resolutions []SourceCleanupExplicitRetryResolution
		if err := tx.NewSelect().Model(&resolutions).Where("retry_id=?", grant.ID).Scan(ctx); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("fail explicit publication source cleanup retry delivery: read resolutions: %w", err)
		}
		if len(resolutions) > len(binding.Items) {
			return nil
		}
		for _, resolution := range resolutions {
			if resolution.RetryID != grant.ID || resolution.RecoveryOperationID != guard.OperationID || resolution.ApplicationAttempt != guard.ApplicationAttempt || resolution.RiverJobID != guard.RiverJobID || resolution.ClaimUUID != guard.ClaimUUID {
				return nil
			}
			found := false
			for _, item := range binding.Items {
				if item.ItemID == resolution.ItemID {
					found = true
					break
				}
			}
			if !found || resolution.StartedAt.IsZero() || (resolution.CompletedAt == nil) != (resolution.ResolutionKind == nil) {
				return nil
			}
		}

		args := []any{safeError, guard.OperationID, guard.ApplicationAttempt, guard.RiverJobID, string(retry.InputSnapshot)}
		args = append(args, cleanupRetryOwnerArguments(ctx, guard, grant.ID)...)
		args = append(args, cleanupRetryGrantArguments(grant)...)
		operationResult, err := tx.NewRaw(operationWriteSQL(`UPDATE operation
			SET state='failed',stage='cleanup_retry_recovery_required',finished_at=now(),updated_at=now(),safe_error=?
			WHERE id=? AND kind='retry_publication_sources_v1' AND state='running' AND stage='cleanup_retry_running'
			AND attempt=? AND river_job_id=? AND input_snapshot=?::jsonb AND `+cleanupRetryExecutingOwner+`
			AND EXISTS (SELECT 1 FROM source_cleanup_explicit_retry g WHERE `+cleanupRetryGrantIdentity+`)`), args...).Exec(ctx)
		if err != nil {
			return fmt.Errorf("fail explicit publication source cleanup retry delivery: fail operation: %w", err)
		}
		if err := requireCleanupRetryWrite(operationResult, 1, "fail explicit publication source cleanup retry operation"); err != nil {
			return err
		}
		claimArgs := append(cleanupRetryClaimArguments(guard, "executing"), claims[0].RiverAttemptedAt)
		claimResult, err := tx.NewRaw(`UPDATE publication_execution_claim SET state='recovery_required' WHERE `+
			cleanupRetryClaimIdentity+` AND river_attempted_at IS NOT DISTINCT FROM ?`, claimArgs...).Exec(ctx)
		if err != nil {
			return fmt.Errorf("fail explicit publication source cleanup retry delivery: mark claim recovery required: %w", err)
		}
		if err := requireCleanupRetryWrite(claimResult, 1, "fail explicit publication source cleanup retry claim"); err != nil {
			return err
		}
		diagnosticWritten, err = writeExplicitRetryFailureDiagnosticTx(ctx, tx, guard, facts)
		if err != nil {
			return fmt.Errorf("fail explicit publication source cleanup retry delivery: save diagnostic: %w", err)
		}
		failed = true
		return nil
	})
	if errors.Is(err, errPublicationSourceCleanupRetryChanged) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if diagnosticWritten {
		deliverydiagnostic.ReportCommittedRiverFailure(ctx, facts)
	}
	return failed, nil
}

func writeExplicitRetryFailureDiagnosticTx(ctx context.Context, tx bun.Tx, guard PublicationSourceCleanupDeliveryGuard, facts deliverydiagnostic.Facts) (bool, error) {
	stamp, tracked := deliverydiagnostic.ExecutionStampFromContext(ctx)
	if !tracked || !stamp.Valid() || stamp.JobID != guard.RiverJobID || stamp.Attempt != guard.RiverAttempt {
		return false, nil
	}
	output := deliverydiagnostic.DeliveryOutput{
		Failed: true, Facts: facts, Object: &deliverydiagnostic.WorkObject{Kind: "cleanup_retry", ID: guard.OperationID},
	}
	raw, err := json.Marshal(output.SafeFor(stamp))
	if err != nil {
		return false, fmt.Errorf("encode explicit retry delivery diagnostic: %w", err)
	}
	// Replacement can delete this failed operation before River acknowledges
	// it. Write the detached output first, using the exact delivery CAS to
	// authorize both diagnostics without treating River state as owner return.
	result, err := tx.Tx.ExecContext(ctx, `UPDATE river_job delivery SET metadata=jsonb_set(delivery.metadata,'{output}',$6::jsonb,true)
		FROM operation op WHERE op.id=$1 AND op.attempt=$5 AND `+
		operationDiagnosticDeliveryMatch+` AND `+operationDiagnosticRunningStamp,
		guard.OperationID, stamp.JobID, stamp.Attempt, stamp.AttemptedAt, guard.ApplicationAttempt, string(raw))
	if err != nil {
		return false, fmt.Errorf("write exact explicit retry delivery diagnostic: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("count explicit retry delivery diagnostic writes: %w", err)
	}
	if count == 0 {
		// Owner-returned recovery is also valid after River has rescued or
		// removed the job. That does not authorize either diagnostic write.
		return false, nil
	}
	if count != 1 {
		return false, fmt.Errorf("expected one explicit retry delivery diagnostic write, got %d", count)
	}
	owner := OperationDiagnosticOwner{OperationID: guard.OperationID, OperationAttempt: guard.ApplicationAttempt}
	if _, err := saveOperationDiagnostic(ctx, tx.Tx, owner, stamp, facts, true, true, nil); err != nil {
		return false, err
	}
	return true, nil
}

func grantBindingOriginalClaimState(raw json.RawMessage) string {
	var binding publicationSourceCleanupRetryBinding
	if decodeStrictJSON(raw, &binding) != nil {
		return ""
	}
	return binding.OriginalClaimState
}
