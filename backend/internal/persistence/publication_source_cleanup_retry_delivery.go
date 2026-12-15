package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// ClaimPublicationSourceCleanupExplicitRetry claims the new retry delivery and
// consumes its grant atomically. This records database ownership only; it does
// not perform cleanup or grant filesystem authority.
func (repository *SetupManagerRepository) ClaimPublicationSourceCleanupExplicitRetryDelivery(ctx context.Context, guard PublicationSourceCleanupDeliveryGuard) (PublicationDeliveryClaimOutcome, error) {
	if guard.OperationID == uuid.Nil || guard.ApplicationAttempt <= 0 || guard.RiverJobID <= 0 || guard.RiverAttempt <= 0 || guard.ClaimUUID == uuid.Nil || guard.BootUUID == uuid.Nil || guard.DeliveryToken == "" || guard.Epoch == uuid.Nil || guard.PositionID == uuid.Nil {
		return PublicationDeliveryBlocked, errors.New("invalid publication source cleanup explicit retry delivery guard")
	}
	outcome := PublicationDeliveryBlocked
	claimDelivery := func(ctx context.Context, tx bun.Tx) error {
		// Discover the retained identity for current-input validation. Only
		// the conditional operation, claim and grant writes confer ownership.
		var discoveredRetry Operation
		if err := tx.NewSelect().Model(&discoveredRetry).Where("id=?", guard.OperationID).Scan(ctx); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("claim explicit publication source cleanup retry: discover retry operation: %w", err)
		}
		var discoveredSummary publicationSourceCleanupRetryOperationSnapshot
		if decodeStrictJSON(discoveredRetry.InputSnapshot, &discoveredSummary) != nil || discoveredRetry.Kind != "retry_publication_sources_v1" || discoveredRetry.Attempt != guard.ApplicationAttempt || discoveredRetry.RiverJobID == nil || *discoveredRetry.RiverJobID != guard.RiverJobID || discoveredSummary.Version != 1 || discoveredSummary.PositionID != guard.PositionID || discoveredSummary.OutputEpoch != guard.Epoch || discoveredSummary.OriginalOperationID == uuid.Nil || discoveredSummary.OriginalClaimUUID == uuid.Nil {
			return nil
		}
		originalOperationID := discoveredSummary.OriginalOperationID
		var original Operation
		if err := tx.NewSelect().Model(&original).Where("id=?", originalOperationID).Scan(ctx); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("claim explicit publication source cleanup retry: discover original operation: %w", err)
		}
		var originalSummary publicationSourceCleanupOperationSnapshot
		if err := decodeStrictJSON(original.InputSnapshot, &originalSummary); err != nil {
			return nil
		}
		if original.RiverJobID == nil || original.Attempt <= 0 || originalSummary.Version != 1 || originalSummary.PositionID == uuid.Nil || originalSummary.OutputEpoch == uuid.Nil {
			return nil
		}
		var oldClaim PublicationExecutionClaim
		if err := tx.NewSelect().Model(&oldClaim).Where("operation_id=?", original.ID).Scan(ctx); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("claim explicit publication source cleanup retry: discover original claim: %w", err)
		}
		oldGuard := PublicationSourceCleanupDeliveryGuard{OperationID: original.ID, ApplicationAttempt: original.Attempt,
			RiverJobID: *original.RiverJobID, RiverAttempt: oldClaim.RiverAttempt, ClaimUUID: oldClaim.ClaimUUID,
			BootUUID: oldClaim.BootUUID, DeliveryToken: oldClaim.DeliveryToken,
			Epoch: originalSummary.OutputEpoch, PositionID: originalSummary.PositionID}
		if oldGuard.ClaimUUID != discoveredSummary.OriginalClaimUUID || oldGuard.ClaimUUID == guard.ClaimUUID || guard.Epoch != oldGuard.Epoch || guard.PositionID != oldGuard.PositionID {
			return nil
		}
		valid, err := validatePublicationSourceCleanupExecutionInputsPhaseTx(ctx, tx, oldGuard, publicationSourceCleanupExplicitRetryPhase)
		if err != nil {
			return fmt.Errorf("claim explicit publication source cleanup retry: validate returned original delivery: %w", err)
		}
		if !valid {
			return nil
		}

		var newOperation Operation
		if err := tx.NewSelect().Model(&newOperation).Where("id=?", guard.OperationID).Scan(ctx); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("claim explicit publication source cleanup retry: read retry operation: %w", err)
		}
		var newSummary publicationSourceCleanupRetryOperationSnapshot
		if err := decodeStrictJSON(newOperation.InputSnapshot, &newSummary); err != nil {
			return nil
		}
		if newOperation.Kind != "retry_publication_sources_v1" || newOperation.Attempt != guard.ApplicationAttempt || newOperation.RiverJobID == nil || *newOperation.RiverJobID != guard.RiverJobID || newSummary.Version != 1 || newSummary.PositionID != guard.PositionID || newSummary.OutputEpoch != guard.Epoch || newSummary.OriginalOperationID != oldGuard.OperationID || newSummary.OriginalClaimUUID != oldGuard.ClaimUUID {
			return nil
		}
		var grants []SourceCleanupExplicitRetry
		if err := tx.NewSelect().Model(&grants).Where("original_operation_id=? AND original_claim_uuid=?", oldGuard.OperationID, oldGuard.ClaimUUID).Scan(ctx); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("claim explicit publication source cleanup retry: read grant: %w", err)
		}
		if len(grants) != 1 {
			return nil
		}
		grant := grants[0]
		if grant.RecoveryOperationID != guard.OperationID || grant.OriginalOperationID != oldGuard.OperationID || grant.OriginalApplicationAttempt != oldGuard.ApplicationAttempt || grant.OriginalRiverJobID != oldGuard.RiverJobID || grant.OriginalClaimUUID != oldGuard.ClaimUUID || grant.PositionID != guard.PositionID || grant.Epoch != guard.Epoch {
			return nil
		}
		if exact, err := publicationSourceCleanupRetryOwnershipMatches(ctx, tx, guard.OperationID, oldGuard.OperationID); err != nil || !exact {
			return err
		}
		freshBinding, err := readPublicationSourceCleanupRetryBinding(ctx, tx, oldGuard, oldClaim, originalSummary)
		if err != nil {
			return fmt.Errorf("claim explicit publication source cleanup retry: reread original binding: %w", err)
		}
		sameBinding, err := publicationSourceCleanupRetryBindingMatches(ctx, tx, freshBinding, grant)
		if err != nil {
			return fmt.Errorf("claim explicit publication source cleanup retry: compare binding: %w", err)
		}
		if !sameBinding {
			return nil
		}
		referencesMatch, err := retryItemReferencesMatch(ctx, tx, freshBinding, grant.ID, oldGuard.OperationID)
		if err != nil {
			return fmt.Errorf("claim explicit publication source cleanup retry: verify retained item references: %w", err)
		}
		if !referencesMatch {
			return nil
		}

		attemptedAt, current, err := readCleanupRetryRunningJob(ctx, tx, guard)
		if err != nil || !current {
			return err
		}
		var claims []PublicationExecutionClaim
		if err := tx.NewSelect().Model(&claims).Where("operation_id=?", guard.OperationID).Order("application_attempt ASC").Scan(ctx); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("claim explicit publication source cleanup retry: read retry claims: %w", err)
		}
		consumed := grant.ConsumedApplicationAttempt != nil && grant.ConsumedRiverJobID != nil && grant.ConsumedClaimUUID != nil
		if consumed {
			if *grant.ConsumedApplicationAttempt == guard.ApplicationAttempt && *grant.ConsumedRiverJobID == guard.RiverJobID && *grant.ConsumedClaimUUID == guard.ClaimUUID {
				if newOperation.State == "queued" {
					return errPublicationSourceCleanupRetryChanged
				}
				if newOperation.State == "running" && len(claims) == 1 && claims[0].State == "executing" &&
					cleanupRetryClaimMatchesContext(ctx, claims[0], guard) && samePublicationExecutionTime(claims[0].RiverAttemptedAt, attemptedAt) {
					outcome = PublicationDeliveryAlreadyOwned
				}
			}
			return nil
		}
		if newOperation.State == "queued" && len(claims) != 0 {
			return errPublicationSourceCleanupRetryChanged
		}
		if grant.ConsumedApplicationAttempt != nil || grant.ConsumedRiverJobID != nil || grant.ConsumedClaimUUID != nil || newOperation.State != "queued" || newOperation.Stage != "queued" || len(claims) != 0 {
			return nil
		}
		argsForStart := []any{guard.OperationID, guard.ApplicationAttempt, guard.RiverJobID, string(newOperation.InputSnapshot)}
		argsForStart = append(argsForStart, cleanupRetryJobArguments(guard, attemptedAt)...)
		argsForStart = append(argsForStart, cleanupRetryGrantArguments(grant)...)
		started, err := tx.NewRaw(operationWriteSQL(`UPDATE operation
			SET state='running',stage='cleanup_retry_running',started_at=now(),updated_at=now()
			WHERE id=? AND kind='retry_publication_sources_v1' AND state='queued' AND stage='queued'
			AND attempt=? AND river_job_id=? AND input_snapshot=?::jsonb AND `+cleanupRetryRunningJob+`
			AND NOT EXISTS (SELECT 1 FROM publication_execution_claim c WHERE c.operation_id=operation.id)
			AND EXISTS (SELECT 1 FROM source_cleanup_explicit_retry g WHERE `+cleanupRetryGrantIdentity+`)`), argsForStart...).Exec(ctx)
		if err != nil {
			return fmt.Errorf("claim explicit publication source cleanup retry: start retry operation: %w", err)
		}
		if err := requireCleanupRetryWrite(started, 1, "start explicit publication source cleanup retry operation"); err != nil {
			return err
		}
		claim := PublicationExecutionClaim{OperationID: guard.OperationID, ApplicationAttempt: guard.ApplicationAttempt, RiverJobID: guard.RiverJobID, RiverAttempt: guard.RiverAttempt, RiverAttemptedAt: attemptedAt, ClaimUUID: guard.ClaimUUID, BootUUID: guard.BootUUID, DeliveryToken: guard.DeliveryToken, Epoch: guard.Epoch, State: "executing"}
		inserted, err := tx.NewInsert().Model(&claim).On("CONFLICT DO NOTHING").Exec(ctx)
		if err != nil {
			return fmt.Errorf("claim explicit publication source cleanup retry: insert retry claim: %w", err)
		}
		if err := requireCleanupRetryWrite(inserted, 1, "insert explicit publication source cleanup retry claim"); err != nil {
			return err
		}
		argsForGrant := append([]any{guard.ApplicationAttempt, guard.RiverJobID, guard.ClaimUUID}, cleanupRetryGrantArguments(grant)...)
		argsForGrant = append(argsForGrant, cleanupRetryJobArguments(guard, attemptedAt)...)
		consumedResult, err := tx.NewRaw(`UPDATE source_cleanup_explicit_retry g
			SET consumed_application_attempt=?,consumed_river_job_id=?,consumed_claim_uuid=?
			WHERE `+cleanupRetryGrantIdentity+` AND `+cleanupRetryRunningJob, argsForGrant...).Exec(ctx)
		if err != nil {
			return fmt.Errorf("claim explicit publication source cleanup retry: consume grant: %w", err)
		}
		if err := requireCleanupRetryWrite(consumedResult, 1, "consume explicit publication source cleanup retry grant"); err != nil {
			return err
		}
		outcome = PublicationDeliveryAcquired
		return nil
	}
	err := repository.db.RunInTx(ctx, nil, claimDelivery)
	if errors.Is(err, errPublicationSourceCleanupRetryChanged) {
		// A concurrent identical claimant may have won the queued-to-running
		// transition. Re-observe the committed owner before reporting replay.
		err = repository.db.RunInTx(ctx, nil, claimDelivery)
	}
	if errors.Is(err, errPublicationSourceCleanupRetryChanged) {
		return PublicationDeliveryBlocked, nil
	}
	if err != nil {
		return PublicationDeliveryBlocked, err
	}
	return outcome, nil
}

// publicationSourceCleanupRetryBindingMatches checks both the exact persisted
// JSON (including nullable keys) and its relational grant identity.
func publicationSourceCleanupRetryBindingMatches(ctx context.Context, tx bun.IDB, fresh publicationSourceCleanupRetryBinding, grant SourceCleanupExplicitRetry) (bool, error) {
	if !fresh.matchesGrant(grant) {
		return false, nil
	}
	var retained publicationSourceCleanupRetryBinding
	if decodeStrictJSON(grant.Binding, &retained) != nil {
		return false, nil
	}
	freshJSON, err := json.Marshal(fresh)
	if err != nil {
		return false, fmt.Errorf("encode fresh binding: %w", err)
	}
	var matches bool
	if err := tx.NewRaw(`SELECT ?::jsonb = ?::jsonb`, string(freshJSON), string(grant.Binding)).Scan(ctx, &matches); err != nil {
		return false, err
	}
	return matches, nil
}

func retryItemReferencesMatch(ctx context.Context, tx bun.IDB, binding publicationSourceCleanupRetryBinding, grantID, originalOperationID uuid.UUID) (bool, error) {
	var references []SourceCleanupExplicitRetryItem
	if err := tx.NewSelect().Model(&references).Where("retry_id=?", grantID).Order("item_id ASC").Scan(ctx); err != nil {
		return false, err
	}
	if len(references) != len(binding.Items) {
		return false, nil
	}
	items := append([]publicationSourceCleanupRetryItemBinding(nil), binding.Items...)
	sort.Slice(items, func(i, j int) bool { return items[i].ItemID.String() < items[j].ItemID.String() })
	for i, reference := range references {
		if reference.RetryID != grantID || reference.OriginalOperationID != originalOperationID || reference.ItemID != items[i].ItemID || reference.OwnerUUID != items[i].OwnerUUID {
			return false, nil
		}
	}
	return true, nil
}
