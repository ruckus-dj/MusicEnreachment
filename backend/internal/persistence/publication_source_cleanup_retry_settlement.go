package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// SettlePublicationSourceCleanupExplicitRetry retires a fully resolved explicit
// retry and its retained cleanup evidence without changing source inventory.
func (repository *SetupManagerRepository) SettlePublicationSourceCleanupExplicitRetry(ctx context.Context, guard PublicationSourceCleanupDeliveryGuard) (bool, error) {
	if guard.OperationID == uuid.Nil || guard.ApplicationAttempt <= 0 || guard.RiverJobID <= 0 || guard.RiverAttempt <= 0 || guard.ClaimUUID == uuid.Nil || guard.BootUUID == uuid.Nil || guard.DeliveryToken == "" || guard.Epoch == uuid.Nil || guard.PositionID == uuid.Nil {
		return false, fmt.Errorf("settle explicit publication source cleanup retry: invalid delivery guard")
	}
	settled := false
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var grants []SourceCleanupExplicitRetry
		if err := tx.NewSelect().Model(&grants).Where("recovery_operation_id=?", guard.OperationID).Scan(ctx); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("settle explicit publication source cleanup retry: read grant: %w", err)
		}
		if len(grants) != 1 {
			return nil
		}
		var refs []SourceCleanupExplicitRetryItem
		if err := tx.NewSelect().Model(&refs).Where("retry_id=?", grants[0].ID).Order("item_id ASC").Scan(ctx); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("settle explicit publication source cleanup retry: read item references: %w", err)
		}
		if len(refs) == 0 {
			return nil
		}
		proof, _, valid, err := repository.readPublicationSourceCleanupRetryResolutionProof(ctx, tx, guard, refs[0].ItemID, publicationSourceCleanupExplicitRetryAcknowledgementPhase)
		if err != nil || !valid {
			return err
		}
		grant := proof.grant
		// Rebuild binding from retained evidence using the same
		// identity used by claim and resolution admission.
		var oldClaim PublicationExecutionClaim
		if err := tx.NewSelect().Model(&oldClaim).Where("operation_id=?", proof.oldGuard.OperationID).Scan(ctx); err != nil {
			return fmt.Errorf("settle explicit publication source cleanup retry: read original claim: %w", err)
		}
		var original Operation
		if err := tx.NewSelect().Model(&original).Where("id=?", proof.oldGuard.OperationID).Scan(ctx); err != nil {
			return fmt.Errorf("settle explicit publication source cleanup retry: read original operation: %w", err)
		}
		var originalSummary publicationSourceCleanupOperationSnapshot
		if err := decodeStrictJSON(original.InputSnapshot, &originalSummary); err != nil {
			return fmt.Errorf("settle explicit publication source cleanup retry: decode original snapshot: %w", err)
		}
		binding, err := readPublicationSourceCleanupRetryBinding(ctx, tx, proof.oldGuard, oldClaim, originalSummary)
		if err != nil {
			return fmt.Errorf("settle explicit publication source cleanup retry: reread binding: %w", err)
		}
		same, err := publicationSourceCleanupRetryBindingMatches(ctx, tx, binding, grant)
		if err != nil {
			return fmt.Errorf("settle explicit publication source cleanup retry: compare binding: %w", err)
		}
		if !same || !originalUnsettledCleanupMatches(original, proof.oldGuard) {
			return nil
		}
		if len(refs) != len(binding.Items) {
			return nil
		}
		sort.Slice(refs, func(i, j int) bool { return refs[i].ItemID.String() < refs[j].ItemID.String() })
		items := append([]publicationSourceCleanupRetryItemBinding(nil), binding.Items...)
		sort.Slice(items, func(i, j int) bool { return items[i].ItemID.String() < items[j].ItemID.String() })
		for i, ref := range refs {
			if ref.RetryID != grant.ID || ref.OriginalOperationID != proof.oldGuard.OperationID || ref.ItemID != items[i].ItemID || ref.OwnerUUID != items[i].OwnerUUID {
				return nil
			}
		}
		var resolutions []SourceCleanupExplicitRetryResolution
		if err := tx.NewSelect().Model(&resolutions).Where("retry_id=?", grant.ID).Order("item_id ASC").Scan(ctx); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("settle explicit publication source cleanup retry: read resolutions: %w", err)
		}
		if len(resolutions) != len(items) {
			return nil
		}
		frontierKinds := map[uuid.UUID]SourceCleanupRecoveryItem{}
		if grant.FrontierRevision != nil {
			var revision uuid.UUID
			if err := tx.NewRaw(`SELECT revision FROM source_cleanup_recovery_state WHERE original_operation_id=?`, proof.oldGuard.OperationID).Scan(ctx, &revision); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return nil
				}
				return fmt.Errorf("settle explicit publication source cleanup retry: read pinned frontier revision: %w", err)
			}
			if revision != *grant.FrontierRevision {
				return nil
			}
			var current []SourceCleanupRecoveryItem
			if err := tx.NewSelect().Model(&current).Where("original_operation_id=?", proof.oldGuard.OperationID).Scan(ctx); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return nil
				}
				return fmt.Errorf("settle explicit publication source cleanup retry: read current frontier items: %w", err)
			}
			if len(current) != len(items) {
				return nil
			}
			for _, v := range current {
				frontierKinds[v.ItemID] = v
			}
		}
		for i, resolution := range resolutions {
			item := items[i]
			validKind := false
			if frontier, ok := frontierKinds[item.ItemID]; ok {
				switch frontier.Kind {
				case "never_started":
					validKind = resolution.ResolutionKind != nil && *resolution.ResolutionKind == "native_removed"
				case "uncertain":
					validKind = resolution.ResolutionKind != nil && (*resolution.ResolutionKind == "native_removed" || *resolution.ResolutionKind == "absent_after_explicit_retry")
				case "native_removed", "absent_after_explicit_retry", "original_native_completed":
					validKind = resolution.ResolutionKind != nil && *resolution.ResolutionKind == frontier.Kind
				}
			} else if grant.FrontierRevision == nil {
				validKind = resolution.ResolutionKind != nil && validRetryResolutionKind(*resolution.ResolutionKind, item)
			}
			if resolution.ItemID != item.ItemID || !publicationSourceCleanupRetryResolutionMatches(resolution, grant.ID, item.ItemID, guard) || resolution.NoMutationAt != nil || resolution.CompletedAt == nil || resolution.CompletedAt.IsZero() || !validKind {
				return nil
			}
		}
		var retry Operation
		if err := tx.NewSelect().Model(&retry).Where("id=?", guard.OperationID).Scan(ctx); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("settle explicit publication source cleanup retry: read retry operation: %w", err)
		}
		if retry.Kind != "retry_publication_sources_v1" || retry.State != "running" || retry.Stage != "cleanup_retry_running" || retry.Attempt != guard.ApplicationAttempt || retry.RiverJobID == nil || *retry.RiverJobID != guard.RiverJobID {
			return nil
		}
		if err := terminalizeRetryAndDeleteEvidence(ctx, tx, guard, proof.oldGuard, grant, refs, resolutions, items, frontierKinds,
			original, retry, oldClaim.RiverAttemptedAt, proof.riverAttemptedAt); err != nil {
			return err
		}
		settled = true
		return nil
	})
	if errors.Is(err, errPublicationSourceCleanupRetryChanged) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return settled, nil
}

func originalUnsettledCleanupMatches(operation Operation, guard PublicationSourceCleanupDeliveryGuard) bool {
	return operation.Kind == "cleanup_publication_sources_v1" && operation.State == "failed" && operation.Stage == "cleanup_recovery_required" && operation.Attempt == guard.ApplicationAttempt && operation.RiverJobID != nil && *operation.RiverJobID == guard.RiverJobID && operation.SafeError != nil && *operation.SafeError != "" && operation.FinishedAt != nil && !operation.FinishedAt.IsZero()
}

func validRetryResolutionKind(kind string, item publicationSourceCleanupRetryItemBinding) bool {
	switch kind {
	case "original_native_completed":
		started, startedOK := retryMutationTime(item.MutationStartedAt)
		completed, completedOK := retryMutationTime(item.MutationCompletedAt)
		return item.State == "claimed" && item.MutationClaimUUID != nil && item.MutationCompletedAt != nil && *item.MutationClaimUUID != uuid.Nil && startedOK && completedOK && !completed.Before(started)
	case "absent_after_explicit_retry":
		_, startedOK := retryMutationTime(item.MutationStartedAt)
		return item.State == "recovery_required" && item.MutationClaimUUID != nil && item.MutationCompletedAt == nil && *item.MutationClaimUUID != uuid.Nil && startedOK
	case "native_removed":
		_, startedOK := retryMutationTime(item.MutationStartedAt)
		return item.MutationCompletedAt == nil &&
			(item.State == "claimed" && item.MutationClaimUUID == nil && item.MutationStartedAt == nil ||
				item.State == "recovery_required" && item.MutationClaimUUID != nil && *item.MutationClaimUUID != uuid.Nil && startedOK)
	default:
		return false
	}
}

func retryMutationTime(value *string) (time.Time, bool) {
	if value == nil || *value == "" {
		return time.Time{}, false
	}
	parsed, err := time.Parse(time.RFC3339Nano, *value)
	return parsed, err == nil
}

func terminalizeRetryAndDeleteEvidence(ctx context.Context, tx bun.Tx, guard, oldGuard PublicationSourceCleanupDeliveryGuard,
	grant SourceCleanupExplicitRetry, refs []SourceCleanupExplicitRetryItem, resolutions []SourceCleanupExplicitRetryResolution,
	items []publicationSourceCleanupRetryItemBinding, frontier map[uuid.UUID]SourceCleanupRecoveryItem, original, retry Operation,
	oldAttemptedAt, retryAttemptedAt *time.Time,
) error {
	write := func(action, query string, args ...any) error {
		result, err := tx.NewRaw(query, args...).Exec(ctx)
		if err != nil {
			return fmt.Errorf("settle explicit publication source cleanup retry: %s: %w", action, err)
		}
		return requireCleanupRetryWrite(result, 1, action)
	}
	args := []any{guard.OperationID, guard.ApplicationAttempt, guard.RiverJobID, string(retry.InputSnapshot)}
	args = append(args, cleanupRetryOwnerArguments(ctx, guard, grant.ID)...)
	args = append(args, cleanupRetryJobArguments(guard, retryAttemptedAt)...)
	if err := write("terminalize retry", operationWriteSQL(`UPDATE operation
		SET state='succeeded',stage='finished',finished_at=now(),updated_at=now(),safe_error=NULL
		WHERE id=? AND kind='retry_publication_sources_v1' AND state='running' AND stage='cleanup_retry_running'
		AND attempt=? AND river_job_id=? AND input_snapshot=?::jsonb AND `+cleanupRetryExecutingOwner+`
		AND `+cleanupRetryRunningJob), args...); err != nil {
		return err
	}
	for _, row := range resolutions {
		if err := write("delete retry resolution", `DELETE FROM source_cleanup_explicit_retry_resolution
			WHERE retry_id=? AND item_id=? AND recovery_operation_id=? AND application_attempt=? AND river_job_id=?
			AND claim_uuid=? AND started_at=? AND completed_at=? AND resolution_kind=? AND no_mutation_at IS NULL`,
			row.RetryID, row.ItemID, row.RecoveryOperationID, row.ApplicationAttempt, row.RiverJobID,
			row.ClaimUUID, row.StartedAt, row.CompletedAt, row.ResolutionKind); err != nil {
			return err
		}
	}
	for _, ref := range refs {
		if err := write("delete retry item reference", `DELETE FROM source_cleanup_explicit_retry_item
			WHERE retry_id=? AND original_operation_id=? AND item_id=? AND owner_uuid=?`,
			ref.RetryID, ref.OriginalOperationID, ref.ItemID, ref.OwnerUUID); err != nil {
			return err
		}
	}
	if err := write("delete retry grant", `DELETE FROM source_cleanup_explicit_retry g WHERE `+
		cleanupRetryGrantIdentity, cleanupRetryGrantArguments(grant)...); err != nil {
		return err
	}
	for _, item := range items {
		if err := write("delete original cleanup owner", `DELETE FROM source_cleanup_owner
			WHERE item_id=? AND operation_id=? AND application_attempt=? AND river_job_id=? AND owner_uuid=?
			AND source_root_id=? AND source_location_id=? AND work_id=?`,
			item.ItemID, oldGuard.OperationID, oldGuard.ApplicationAttempt, oldGuard.RiverJobID,
			item.OwnerUUID, item.SourceRootID, item.SourceLocationID, item.WorkID); err != nil {
			return err
		}
		if row, ok := frontier[item.ItemID]; ok {
			if err := write("delete cleanup frontier item", `DELETE FROM source_cleanup_recovery_item
				WHERE original_operation_id=? AND item_id=? AND kind=?
				AND started_at IS NOT DISTINCT FROM ? AND completed_at IS NOT DISTINCT FROM ?`,
				row.OriginalOperationID, row.ItemID, row.Kind, row.StartedAt, row.CompletedAt); err != nil {
				return err
			}
		}
		if err := write("delete original cleanup item", `DELETE FROM source_cleanup_item
			WHERE id=? AND operation_id=? AND position_id=? AND epoch=? AND publication_generation=?
			AND state=? AND source_snapshot=?::jsonb AND borrower_revision=?
			AND safe_error IS NOT DISTINCT FROM ? AND mutation_claim_uuid IS NOT DISTINCT FROM ?
			AND mutation_started_at IS NOT DISTINCT FROM ?::timestamptz AND mutation_completed_at IS NOT DISTINCT FROM ?::timestamptz`,
			item.ItemID, oldGuard.OperationID, oldGuard.PositionID, oldGuard.Epoch, grant.PublicationGeneration,
			item.State, string(item.SourceSnapshot), item.BorrowerRevision, item.SafeError, item.MutationClaimUUID,
			item.MutationStartedAt, item.MutationCompletedAt); err != nil {
			return err
		}
	}
	if grant.FrontierRevision != nil {
		if err := write("delete cleanup frontier", `DELETE FROM source_cleanup_recovery_state WHERE original_operation_id=? AND revision=?`,
			oldGuard.OperationID, *grant.FrontierRevision); err != nil {
			return err
		}
	}
	if err := write("delete original execution claim", `DELETE FROM publication_execution_claim WHERE `+
		cleanupRetryClaimIdentity+` AND river_attempted_at IS NOT DISTINCT FROM ?`,
		append(cleanupRetryClaimArguments(oldGuard, "recovery_required"), oldAttemptedAt)...); err != nil {
		return err
	}
	if err := write("delete retry execution claim", `DELETE FROM publication_execution_claim WHERE `+
		cleanupRetryClaimIdentity+` AND river_attempted_at IS NOT DISTINCT FROM ?`,
		append(cleanupRetryClaimArguments(guard, "executing"), retryAttemptedAt)...); err != nil {
		return err
	}
	if err := write("settle original cleanup operation", operationWriteSQL(`UPDATE operation
		SET state='succeeded',stage='finished',finished_at=now(),updated_at=now(),safe_error=NULL
		WHERE id=? AND kind='cleanup_publication_sources_v1' AND state='failed' AND stage='cleanup_recovery_required'
		AND attempt=? AND river_job_id=? AND input_snapshot=?::jsonb AND safe_error=? AND finished_at=?`),
		original.ID, oldGuard.ApplicationAttempt, oldGuard.RiverJobID, string(original.InputSnapshot), original.SafeError, original.FinishedAt); err != nil {
		return err
	}
	return write("delete settled retry operation", operationHistoryDeleteSQL(`DELETE FROM operation
		WHERE id=? AND kind='retry_publication_sources_v1' AND state='succeeded' AND stage='finished' AND attempt=? AND river_job_id=?
		AND input_snapshot=?::jsonb`), guard.OperationID, guard.ApplicationAttempt, guard.RiverJobID, string(retry.InputSnapshot))
}
