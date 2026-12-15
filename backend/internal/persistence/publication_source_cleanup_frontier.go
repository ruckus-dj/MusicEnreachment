package persistence

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/uptrace/bun"
)

type publicationSourceCleanupFrontierProof struct {
	Version                     int                         `json:"version"`
	Original                    json.RawMessage             `json:"original_binding"`
	IncomingItems               []SourceCleanupRecoveryItem `json:"incoming_items"`
	LatestResolutions           []json.RawMessage           `json:"latest_resolutions"`
	FoldedItems                 []SourceCleanupRecoveryItem `json:"folded_items"`
	ReturnedRecoveryOperationID uuid.UUID                   `json:"returned_recovery_operation_id"`
	ReturnedApplicationAttempt  int                         `json:"returned_application_attempt"`
	ReturnedRiverJobID          int64                       `json:"returned_river_job_id"`
	ReturnedRiverAttempt        int                         `json:"returned_river_attempt"`
	ReturnedClaimUUID           uuid.UUID                   `json:"returned_claim_uuid"`
	ReturnedBootUUID            uuid.UUID                   `json:"returned_boot_uuid"`
	ReturnedDeliveryToken       string                      `json:"returned_delivery_token"`
}

type publicationSourceCleanupFrontierTransfer struct {
	proof           json.RawMessage
	folded          []SourceCleanupRecoveryItem
	incomingJSON    string
	incomingCount   int
	resolutionsJSON string
	resolutionCount int
	previousProof   string
	blocker         string
}

type publicationSourceCleanupFrontierResolution struct {
	RetryID             uuid.UUID  `json:"retry_id"`
	ItemID              uuid.UUID  `json:"item_id"`
	RecoveryOperationID uuid.UUID  `json:"recovery_operation_id"`
	ApplicationAttempt  int        `json:"application_attempt"`
	RiverJobID          int64      `json:"river_job_id"`
	ClaimUUID           uuid.UUID  `json:"claim_uuid"`
	StartedAt           time.Time  `json:"started_at"`
	CompletedAt         *time.Time `json:"completed_at"`
	ResolutionKind      *string    `json:"resolution_kind"`
	NoMutationAt        *time.Time `json:"no_mutation_at"`
}

// ReplacePublicationSourceCleanupExplicitRetry consumes an exact, owner-returned
// failed recovery delivery and atomically advances the current item frontier and
// admits its successor. River job state is deliberately not used as return proof.
func (repository *SetupManagerRepository) ReplacePublicationSourceCleanupExplicitRetry(ctx context.Context, originalOperationID, expectedFailedRecoveryID uuid.UUID, client RiverInserter) (PublicationSourceCleanupExplicitRetryResult, error) {
	result := PublicationSourceCleanupExplicitRetryResult{}
	if originalOperationID == uuid.Nil || expectedFailedRecoveryID == uuid.Nil || client == nil {
		return result, fmt.Errorf("replace explicit publication source cleanup retry: original operation, expected failed recovery, and River client are required")
	}
	replaced := errors.New("returned recovery was already replaced")
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		var recovery Operation
		if err := tx.NewSelect().Model(&recovery).Where("id=?", expectedFailedRecoveryID).Scan(ctx); err != nil {
			if err == sql.ErrNoRows {
				result.Blockers = []string{"expected failed recovery is unavailable"}
				return nil
			}
			return fmt.Errorf("replace explicit publication source cleanup retry: read recovery: %w", err)
		}
		var summary publicationSourceCleanupRetryOperationSnapshot
		if decodeStrictJSON(recovery.InputSnapshot, &summary) != nil || recovery.Kind != "retry_publication_sources_v1" || recovery.State != "failed" || recovery.Stage != "cleanup_retry_recovery_required" || recovery.Attempt <= 0 || recovery.RiverJobID == nil || summary.OriginalOperationID != originalOperationID || summary.Version != 1 || summary.PositionID == uuid.Nil || summary.OutputEpoch == uuid.Nil {
			result.Blockers = []string{"expected recovery is not the exact owner-returned failed delivery"}
			return nil
		}
		var claims []PublicationExecutionClaim
		if err := tx.NewSelect().Model(&claims).Where("operation_id=?", expectedFailedRecoveryID).Scan(ctx); err != nil && err != sql.ErrNoRows {
			return fmt.Errorf("replace explicit publication source cleanup retry: read returned claim: %w", err)
		}
		if len(claims) != 1 || claims[0].State != "recovery_required" {
			result.Blockers = []string{"failed recovery has no exact returned claim"}
			return nil
		}
		returned := claims[0]
		if returned.ApplicationAttempt != recovery.Attempt || returned.RiverJobID != *recovery.RiverJobID || returned.RiverJobID <= 0 || returned.RiverAttempt <= 0 || returned.ClaimUUID == uuid.Nil || returned.BootUUID == uuid.Nil || returned.DeliveryToken == "" {
			result.Blockers = []string{"failed recovery claim identity is incomplete"}
			return nil
		}
		var original Operation
		if err := tx.NewSelect().Model(&original).Where("id=?", originalOperationID).Scan(ctx); err != nil {
			return fmt.Errorf("replace explicit publication source cleanup retry: read original operation: %w", err)
		}
		var originalSummary publicationSourceCleanupOperationSnapshot
		if decodeStrictJSON(original.InputSnapshot, &originalSummary) != nil || original.RiverJobID == nil {
			result.Blockers = []string{"original cleanup operation is unavailable"}
			return nil
		}
		var oldClaim PublicationExecutionClaim
		if err := tx.NewSelect().Model(&oldClaim).Where("operation_id=?", originalOperationID).Scan(ctx); err != nil {
			return fmt.Errorf("replace explicit publication source cleanup retry: read original claim: %w", err)
		}
		oldGuard := PublicationSourceCleanupDeliveryGuard{OperationID: originalOperationID, ApplicationAttempt: original.Attempt, RiverJobID: *original.RiverJobID, RiverAttempt: oldClaim.RiverAttempt, ClaimUUID: oldClaim.ClaimUUID, BootUUID: oldClaim.BootUUID, DeliveryToken: oldClaim.DeliveryToken, Epoch: originalSummary.OutputEpoch, PositionID: originalSummary.PositionID}
		valid, err := validatePublicationSourceCleanupExecutionInputsPhaseTx(ctx, tx, oldGuard, publicationSourceCleanupExplicitRetryReplacementPhase)
		if err != nil {
			return fmt.Errorf("replace explicit publication source cleanup retry: validate original evidence: %w", err)
		}
		if !valid {
			result.Blockers = []string{"original cleanup evidence or current facts changed"}
			return nil
		}
		// Re-read the returned delivery after checking current inputs. Guarded
		// deletes below ensure no changed evidence can be retired.
		var currentRecovery Operation
		if err := tx.NewSelect().Model(&currentRecovery).Where("id=?", expectedFailedRecoveryID).Scan(ctx); err != nil {
			if err == sql.ErrNoRows {
				result.Blockers = []string{replaced.Error()}
				return nil
			}
			return fmt.Errorf("replace explicit publication source cleanup retry: reread returned recovery: %w", err)
		}
		if currentRecovery.Kind != recovery.Kind || currentRecovery.Attempt != recovery.Attempt || currentRecovery.RiverJobID == nil || *currentRecovery.RiverJobID != *recovery.RiverJobID || currentRecovery.State != recovery.State || currentRecovery.Stage != recovery.Stage || !bytes.Equal(currentRecovery.InputSnapshot, recovery.InputSnapshot) {
			result.Blockers = []string{"returned recovery changed during current-evidence validation"}
			return nil
		}
		var currentClaims []PublicationExecutionClaim
		if err := tx.NewSelect().Model(&currentClaims).Where("operation_id=?", expectedFailedRecoveryID).Scan(ctx); err != nil && err != sql.ErrNoRows {
			return fmt.Errorf("replace explicit publication source cleanup retry: reread returned claim: %w", err)
		}
		if len(currentClaims) != 1 || !sameReturnedCleanupClaim(currentClaims[0], returned) {
			result.Blockers = []string{"returned recovery claim changed during current-evidence validation"}
			return nil
		}
		var oldGrants []SourceCleanupExplicitRetry
		if err := tx.NewSelect().Model(&oldGrants).Where("original_operation_id=?", originalOperationID).Scan(ctx); err != nil && err != sql.ErrNoRows {
			return err
		}
		if len(oldGrants) != 1 || oldGrants[0].RecoveryOperationID != expectedFailedRecoveryID {
			result.Blockers = []string{"expected recovery is not the currently pinned grant"}
			return nil
		}
		oldGrant := oldGrants[0]
		if oldGrant.ConsumedApplicationAttempt == nil || *oldGrant.ConsumedApplicationAttempt != returned.ApplicationAttempt ||
			oldGrant.ConsumedRiverJobID == nil || *oldGrant.ConsumedRiverJobID != returned.RiverJobID ||
			oldGrant.ConsumedClaimUUID == nil || *oldGrant.ConsumedClaimUUID != returned.ClaimUUID || oldGrant.Epoch != returned.Epoch {
			result.Blockers = []string{"grant is unconsumed or already pinned to another frontier"}
			return nil
		}
		if err := tx.NewSelect().Model(&original).Where("id=?", originalOperationID).Scan(ctx); err != nil {
			return fmt.Errorf("replace explicit publication source cleanup retry: reread original operation: %w", err)
		}
		if !originalUnsettledCleanupMatches(original, oldGuard) || summary.OriginalClaimUUID != oldClaim.ClaimUUID ||
			summary.PositionID != oldGuard.PositionID || summary.OutputEpoch != oldGuard.Epoch {
			result.Blockers = []string{"original cleanup lacks owner-returned failure proof"}
			return nil
		}
		freshBinding, err := readPublicationSourceCleanupRetryBinding(ctx, tx, oldGuard, oldClaim, originalSummary)
		if err != nil {
			return err
		}
		bindingMatches, err := publicationSourceCleanupRetryBindingMatches(ctx, tx, freshBinding, oldGrant)
		if err != nil {
			return err
		}
		refsMatch, err := retryItemReferencesMatch(ctx, tx, freshBinding, oldGrant.ID, originalOperationID)
		if err != nil {
			return err
		}
		if !bindingMatches || !refsMatch {
			result.Blockers = []string{"original frozen binding or owner references changed"}
			return nil
		}
		var bindings []SourceCleanupExplicitRetryItem
		if err := tx.NewSelect().Model(&bindings).Where("retry_id=?", oldGrant.ID).Order("item_id ASC").Scan(ctx); err != nil {
			return err
		}
		// Seed every original item from the frozen original mutation evidence. A
		// recovery_required item is uncertain even when it has no resolution row.
		var items []SourceCleanupItem
		if err := tx.NewSelect().Model(&items).Where("operation_id=?", originalOperationID).Order("id ASC").Scan(ctx); err != nil {
			return err
		}
		if len(items) == 0 || len(bindings) != len(items) {
			result.Blockers = []string{"original item binding is incomplete"}
			return nil
		}
		for i, item := range items {
			b := bindings[i]
			if b.ItemID != item.ID || b.OriginalOperationID != originalOperationID || b.OwnerUUID == uuid.Nil {
				result.Blockers = []string{"original item binding is incomplete"}
				return nil
			}
		}
		frontier, err := readPublicationSourceCleanupFrontierTransfer(ctx, tx, oldGrant, returned, items)
		if err != nil {
			return fmt.Errorf("replace explicit publication source cleanup retry: read frontier transfer: %w", err)
		}
		if frontier.blocker != "" {
			result.Blockers = []string{frontier.blocker}
			return nil
		}
		newRevision, newGrantID, newOperationID := uuid.New(), uuid.New(), uuid.New()
		// Retire precisely the evidence that was folded, in FK order. A lost
		// predicate or unexpected child row rolls back the whole transfer.
		for _, action := range []struct {
			query, label string
			count        int64
			args         []any
		}{
			{`DELETE FROM source_cleanup_explicit_retry_resolution r WHERE retry_id=? AND
				CASE WHEN no_mutation_at IS NULL THEN to_jsonb(r)-'no_mutation_at' ELSE to_jsonb(r) END IN
				(SELECT value FROM jsonb_array_elements(?::jsonb))`,
				"retire outgoing resolutions", int64(frontier.resolutionCount), []any{oldGrant.ID, frontier.resolutionsJSON}},
			{`DELETE FROM source_cleanup_explicit_retry_item WHERE retry_id=? AND original_operation_id=?`,
				"retire outgoing item references", int64(len(bindings)), []any{oldGrant.ID, originalOperationID}},
			{`DELETE FROM source_cleanup_explicit_retry WHERE id=? AND recovery_operation_id=? AND
				consumed_application_attempt=? AND consumed_river_job_id=? AND consumed_claim_uuid=? AND
				frontier_revision IS NOT DISTINCT FROM ?::uuid AND binding=?::jsonb`,
				"retire outgoing grant", 1, []any{oldGrant.ID, expectedFailedRecoveryID, returned.ApplicationAttempt,
					returned.RiverJobID, returned.ClaimUUID, oldGrant.FrontierRevision, string(oldGrant.Binding)}},
			{`DELETE FROM source_cleanup_recovery_item i WHERE original_operation_id=? AND to_jsonb(i) IN
				(SELECT value FROM jsonb_array_elements(?::jsonb))`,
				"retire incoming frontier items", int64(frontier.incomingCount), []any{originalOperationID, frontier.incomingJSON}},
			{`DELETE FROM publication_execution_claim WHERE operation_id=? AND application_attempt=? AND
				river_job_id=? AND river_attempt=? AND claim_uuid=? AND boot_uuid=? AND delivery_token=? AND epoch=? AND state='recovery_required'
				AND river_attempted_at IS NOT DISTINCT FROM ?`,
				"retire returned recovery claim", 1, []any{expectedFailedRecoveryID, returned.ApplicationAttempt, returned.RiverJobID,
					returned.RiverAttempt, returned.ClaimUUID, returned.BootUUID, returned.DeliveryToken, returned.Epoch, returned.RiverAttemptedAt}},
			{operationWriteSQL(`DELETE FROM operation WHERE id=? AND kind='retry_publication_sources_v1' AND state='failed' AND
				stage='cleanup_retry_recovery_required' AND attempt=? AND river_job_id=? AND input_snapshot=?::jsonb`),
				"retire returned recovery operation", 1, []any{expectedFailedRecoveryID, recovery.Attempt, returned.RiverJobID, string(recovery.InputSnapshot)}},
		} {
			deleted, err := tx.NewRaw(action.query, action.args...).Exec(ctx)
			if err != nil {
				return fmt.Errorf("replace explicit publication source cleanup retry: %s: %w", action.label, err)
			}
			count, err := deleted.RowsAffected()
			if err != nil {
				return fmt.Errorf("read %s count: %w", action.label, err)
			}
			if count != action.count {
				// A competing replacement can commit after both callers read
				// the same proof. Check the successor in a fresh statement, but
				// roll back any partial retirement before reporting a blocker.
				var successor bool
				if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM source_cleanup_explicit_retry
					WHERE original_operation_id=? AND recovery_operation_id<>?)`,
					originalOperationID, expectedFailedRecoveryID).Scan(ctx, &successor); err != nil {
					return err
				}
				if successor && count < action.count {
					return replaced
				}
				return fmt.Errorf("%s affected %d rows, expected %d", action.label, count, action.count)
			}
		}
		state := SourceCleanupRecoveryState{OriginalOperationID: originalOperationID, Revision: newRevision, ReturnedRecoveryOperationID: expectedFailedRecoveryID,
			ReturnedApplicationAttempt: returned.ApplicationAttempt, ReturnedRiverJobID: returned.RiverJobID, ReturnedRiverAttempt: returned.RiverAttempt,
			ReturnedClaimUUID: returned.ClaimUUID, ReturnedBootUUID: returned.BootUUID, ReturnedDeliveryToken: returned.DeliveryToken, Proof: frontier.proof}
		if err := writePublicationSourceCleanupFrontier(ctx, tx, &state, oldGrant.FrontierRevision, frontier.previousProof); err != nil {
			return err
		}
		if _, err := tx.NewInsert().Model(&frontier.folded).Exec(ctx); err != nil {
			return fmt.Errorf("replace explicit publication source cleanup retry: write frontier items: %w", err)
		}
		newSnapshot, err := json.Marshal(publicationSourceCleanupRetryOperationSnapshot{Version: 1, PositionID: oldGrant.PositionID, OutputEpoch: oldGrant.Epoch, OriginalOperationID: originalOperationID, OriginalClaimUUID: oldGrant.OriginalClaimUUID})
		if err != nil {
			return err
		}
		op := &Operation{ID: newOperationID, Kind: "retry_publication_sources_v1", State: "queued", Stage: "queued", Attempt: 1, InputSnapshot: newSnapshot}
		if err := repository.enqueueOwnedCleanupOperationTx(ctx, tx, op, client, publicationSourceCleanupRetryJobArgs{OperationID: newOperationID}); err != nil {
			return fmt.Errorf("replace explicit publication source cleanup retry: enqueue successor: %w", err)
		}
		if _, err := tx.NewRaw(`INSERT INTO source_cleanup_explicit_retry(id,recovery_operation_id,original_operation_id,original_application_attempt,original_river_job_id,original_claim_uuid,position_id,epoch,publication_generation,binding,frontier_revision) VALUES (?,?,?,?,?,?,?,?,?,?::jsonb,?)`, newGrantID, newOperationID, originalOperationID, oldGrant.OriginalApplicationAttempt, oldGrant.OriginalRiverJobID, oldGrant.OriginalClaimUUID, oldGrant.PositionID, oldGrant.Epoch, oldGrant.PublicationGeneration, string(oldGrant.Binding), newRevision).Exec(ctx); err != nil {
			return err
		}
		for _, ref := range bindings {
			if _, err := tx.NewRaw(`INSERT INTO source_cleanup_explicit_retry_item(retry_id,original_operation_id,item_id,owner_uuid) VALUES (?,?,?,?)`, newGrantID, originalOperationID, ref.ItemID, ref.OwnerUUID).Exec(ctx); err != nil {
				return err
			}
		}
		if err := requirePublicationSourceCleanupRetryOwnership(ctx, tx, newOperationID, originalOperationID); err != nil {
			return err
		}
		result.OperationID = newOperationID
		return nil
	})
	if err == replaced {
		return PublicationSourceCleanupExplicitRetryResult{Blockers: []string{replaced.Error()}}, nil
	}
	if err != nil {
		return PublicationSourceCleanupExplicitRetryResult{}, err
	}
	return result, nil
}

func sameReturnedCleanupClaim(a, b PublicationExecutionClaim) bool {
	if !samePublicationExecutionTime(a.RiverAttemptedAt, b.RiverAttemptedAt) {
		return false
	}
	a.RiverAttemptedAt, b.RiverAttemptedAt = nil, nil
	return a == b
}

func writePublicationSourceCleanupFrontier(ctx context.Context, tx bun.Tx, state *SourceCleanupRecoveryState, previousRevision *uuid.UUID, previousProof string) error {
	if state.Revision == uuid.Nil || previousRevision != nil && state.Revision == *previousRevision {
		return fmt.Errorf("source cleanup frontier replacement requires a fresh revision and retired outgoing grant")
	}
	var written sql.Result
	var err error
	if previousRevision == nil {
		written, err = tx.NewInsert().Model(state).Exec(ctx)
	} else {
		written, err = tx.NewUpdate().Model(state).
			Column("revision", "returned_recovery_operation_id", "returned_application_attempt", "returned_river_job_id",
				"returned_river_attempt", "returned_claim_uuid", "returned_boot_uuid", "returned_delivery_token", "proof").
			WherePK().Where("revision=? AND proof=?::jsonb", *previousRevision, previousProof).
			Where("NOT EXISTS (SELECT 1 FROM source_cleanup_explicit_retry WHERE original_operation_id=?)", state.OriginalOperationID).Exec(ctx)
	}
	if err != nil {
		return fmt.Errorf("write current source cleanup frontier: %w", err)
	}
	return requireRowsAffected(written, 1, "write current source cleanup frontier")
}

func readPublicationSourceCleanupFrontierTransfer(ctx context.Context, tx bun.IDB, grant SourceCleanupExplicitRetry, returned PublicationExecutionClaim, items []SourceCleanupItem) (publicationSourceCleanupFrontierTransfer, error) {
	var transfer publicationSourceCleanupFrontierTransfer
	var currentRevision *uuid.UUID
	var pinnedItemsMatch bool
	// Match the prior proof's entire ordered frontier against the exact row
	// snapshot, including timestamps and nulls, before folding a successor.
	if err := tx.NewRaw(`WITH incoming AS (
		SELECT COALESCE(jsonb_agg(to_jsonb(i) ORDER BY i.item_id),'[]'::jsonb) AS items
		FROM source_cleanup_recovery_item i WHERE i.original_operation_id=?
	)
	SELECT incoming.items::text, s.revision, COALESCE(s.proof::text,''),
		COALESCE(s.proof->'folded_items'=incoming.items,false)
	FROM incoming LEFT JOIN source_cleanup_recovery_state s ON s.original_operation_id=?`,
		grant.OriginalOperationID, grant.OriginalOperationID).
		Scan(ctx, &transfer.incomingJSON, &currentRevision, &transfer.previousProof, &pinnedItemsMatch); err != nil {
		return transfer, err
	}
	if grant.FrontierRevision == nil && (currentRevision != nil || transfer.incomingJSON != "[]") ||
		grant.FrontierRevision != nil && (currentRevision == nil || *grant.FrontierRevision != *currentRevision || !pinnedItemsMatch) {
		transfer.blocker = "grant frontier revision is stale or does not match the incoming frontier"
		return transfer, nil
	}
	if err := tx.NewRaw(`SELECT COALESCE(jsonb_agg(
			CASE WHEN r.no_mutation_at IS NULL THEN to_jsonb(r)-'no_mutation_at' ELSE to_jsonb(r) END
			ORDER BY r.item_id),'[]'::jsonb)::text
		FROM source_cleanup_explicit_retry_resolution r WHERE r.retry_id=?`, grant.ID).
		Scan(ctx, &transfer.resolutionsJSON); err != nil {
		return transfer, err
	}
	proof := publicationSourceCleanupFrontierProof{
		Version: 1, Original: grant.Binding,
		ReturnedRecoveryOperationID: returned.OperationID, ReturnedApplicationAttempt: returned.ApplicationAttempt,
		ReturnedRiverJobID: returned.RiverJobID, ReturnedRiverAttempt: returned.RiverAttempt,
		ReturnedClaimUUID: returned.ClaimUUID, ReturnedBootUUID: returned.BootUUID, ReturnedDeliveryToken: returned.DeliveryToken,
	}
	if err := decodeStrictJSON([]byte(transfer.incomingJSON), &proof.IncomingItems); err != nil {
		return transfer, fmt.Errorf("decode incoming frontier: %w", err)
	}
	if err := decodeStrictJSON([]byte(transfer.resolutionsJSON), &proof.LatestResolutions); err != nil {
		return transfer, fmt.Errorf("decode outgoing resolutions: %w", err)
	}
	transfer.incomingCount = len(proof.IncomingItems)
	transfer.resolutionCount = len(proof.LatestResolutions)
	if (grant.FrontierRevision != nil && transfer.incomingCount != len(items)) || len(items) == 0 {
		transfer.blocker = "current frontier does not exactly cover original items"
		return transfer, nil
	}

	resolutions := make(map[uuid.UUID]publicationSourceCleanupFrontierResolution, transfer.resolutionCount)
	for _, raw := range proof.LatestResolutions {
		var resolution publicationSourceCleanupFrontierResolution
		if err := decodeStrictJSON(raw, &resolution); err != nil {
			return transfer, fmt.Errorf("decode outgoing resolution: %w", err)
		}
		if resolution.RetryID != grant.ID || resolution.RecoveryOperationID != returned.OperationID ||
			resolution.ApplicationAttempt != returned.ApplicationAttempt || resolution.RiverJobID != returned.RiverJobID ||
			resolution.ClaimUUID != returned.ClaimUUID {
			transfer.blocker = "resolution does not match returned recovery tuple"
			return transfer, nil
		}
		resolutions[resolution.ItemID] = resolution
	}
	proof.FoldedItems = make([]SourceCleanupRecoveryItem, 0, len(items))
	for i, item := range items {
		folded := SourceCleanupRecoveryItem{OriginalOperationID: grant.OriginalOperationID, ItemID: item.ID, Kind: "never_started"}
		if currentRevision != nil {
			folded = proof.IncomingItems[i]
			if folded.OriginalOperationID != grant.OriginalOperationID || folded.ItemID != item.ID || !validPublicationSourceCleanupFrontierItem(folded) {
				transfer.blocker = "current frontier does not exactly cover original items"
				return transfer, nil
			}
		} else if item.MutationClaimUUID != nil && *item.MutationClaimUUID == grant.OriginalClaimUUID && item.MutationStartedAt != nil {
			folded.Kind, folded.StartedAt = "uncertain", item.MutationStartedAt
			if item.MutationCompletedAt != nil {
				folded.Kind, folded.CompletedAt = "original_native_completed", item.MutationCompletedAt
			}
		}
		if resolution, ok := resolutions[item.ID]; ok {
			if !foldPublicationSourceCleanupResolution(&folded, resolution) {
				transfer.blocker = "resolution is incompatible with the incoming frontier"
				return transfer, nil
			}
			delete(resolutions, item.ID)
		}
		if !validPublicationSourceCleanupFrontierItem(folded) {
			transfer.blocker = "invalid folded source cleanup frontier item"
			return transfer, nil
		}
		proof.FoldedItems = append(proof.FoldedItems, folded)
	}
	if len(resolutions) != 0 {
		transfer.blocker = "resolution names an item outside the original cleanup"
		return transfer, nil
	}
	transfer.folded = proof.FoldedItems
	encoded, err := json.Marshal(proof)
	if err != nil {
		return transfer, err
	}
	// PostgreSQL serializes timestamptz as JSON strings (e.g. +00:00 rather
	// than Go's Z). Store row-shaped evidence using the same conversion as
	// the surviving coverage guards and legacy proofs.
	var canonical string
	if err := tx.NewRaw(`WITH proof AS (SELECT ?::jsonb AS value)
		SELECT jsonb_set(proof.value, '{incoming_items}', ?::jsonb) ||
			jsonb_build_object('folded_items', (
				SELECT jsonb_agg(to_jsonb(i) ORDER BY i.item_id)
				FROM jsonb_populate_recordset(NULL::source_cleanup_recovery_item, proof.value->'folded_items') i
			)) FROM proof`, string(encoded), transfer.incomingJSON).Scan(ctx, &canonical); err != nil {
		return transfer, err
	}
	transfer.proof = json.RawMessage(canonical)
	return transfer, nil
}

func foldPublicationSourceCleanupResolution(item *SourceCleanupRecoveryItem, resolution publicationSourceCleanupFrontierResolution) bool {
	if resolution.StartedAt.IsZero() {
		return false
	}
	if resolution.NoMutationAt != nil {
		// A definitive no-op contributes no new mutation evidence.
		return !resolution.NoMutationAt.Before(resolution.StartedAt) && resolution.CompletedAt == nil && resolution.ResolutionKind == nil
	}
	if resolution.CompletedAt == nil {
		if resolution.ResolutionKind != nil {
			return false
		}
		if item.Kind == "never_started" || item.Kind == "uncertain" {
			item.Kind, item.StartedAt, item.CompletedAt = "uncertain", &resolution.StartedAt, nil
		}
		return true
	}
	if resolution.ResolutionKind == nil || resolution.CompletedAt.Before(resolution.StartedAt) {
		return false
	}
	kind := *resolution.ResolutionKind
	switch item.Kind {
	case "original_native_completed", "native_removed", "absent_after_explicit_retry":
		if item.Kind != kind {
			return false
		}
	case "uncertain":
		if kind != "native_removed" && kind != "absent_after_explicit_retry" {
			return false
		}
	case "never_started":
		if kind != "native_removed" {
			return false
		}
	default:
		return false
	}
	item.Kind, item.StartedAt, item.CompletedAt = kind, &resolution.StartedAt, resolution.CompletedAt
	return true
}

func validPublicationSourceCleanupFrontierItem(item SourceCleanupRecoveryItem) bool {
	switch item.Kind {
	case "never_started":
		return item.StartedAt == nil && item.CompletedAt == nil
	case "uncertain":
		return item.StartedAt != nil && !item.StartedAt.IsZero() && item.CompletedAt == nil
	case "original_native_completed", "native_removed", "absent_after_explicit_retry":
		return item.StartedAt != nil && !item.StartedAt.IsZero() && item.CompletedAt != nil && !item.CompletedAt.Before(*item.StartedAt)
	default:
		return false
	}
}

var _ river.JobArgs = publicationSourceCleanupRetryJobArgs{}
