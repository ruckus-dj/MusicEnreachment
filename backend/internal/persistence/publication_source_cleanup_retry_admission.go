package persistence

import (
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

// PublicationSourceCleanupExplicitRetryResult contains an admitted recovery
// operation or blockers. This repository method is the explicit-retry boundary;
// no automatic cleanup delivery invokes it.
type PublicationSourceCleanupExplicitRetryResult struct {
	OperationID uuid.UUID
	Blockers    []string
}

type publicationSourceCleanupRetryJobArgs struct {
	OperationID uuid.UUID `json:"operation_id"`
}

func (publicationSourceCleanupRetryJobArgs) Kind() string { return "retry_publication_sources_v1" }

// InsertOpts routes explicit source cleanup retries to the maintenance pool
// alongside the cleanup deliveries they recover.
func (publicationSourceCleanupRetryJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: MaintenanceQueue}
}

type publicationSourceCleanupRetryOperationSnapshot struct {
	Version             int       `json:"version"`
	PositionID          uuid.UUID `json:"position_id"`
	OutputEpoch         uuid.UUID `json:"output_epoch"`
	OriginalOperationID uuid.UUID `json:"original_operation_id"`
	OriginalClaimUUID   uuid.UUID `json:"original_claim_uuid"`
}

type publicationSourceCleanupRetryBinding struct {
	Version                    int                                        `json:"version"`
	OriginalOperationID        uuid.UUID                                  `json:"original_operation_id"`
	OriginalApplicationAttempt int                                        `json:"original_application_attempt"`
	OriginalRiverJobID         int64                                      `json:"original_river_job_id"`
	OriginalRiverAttempt       int                                        `json:"original_river_attempt"`
	OriginalRiverKind          string                                     `json:"original_river_kind"`
	OriginalClaimUUID          uuid.UUID                                  `json:"original_claim_uuid"`
	OriginalBootUUID           uuid.UUID                                  `json:"original_boot_uuid"`
	OriginalDeliveryToken      string                                     `json:"original_delivery_token"`
	OriginalClaimState         string                                     `json:"original_claim_state"`
	Epoch                      uuid.UUID                                  `json:"epoch"`
	PositionID                 uuid.UUID                                  `json:"position_id"`
	PublicationGeneration      uuid.UUID                                  `json:"publication_generation"`
	Items                      []publicationSourceCleanupRetryItemBinding `json:"items"`
}

type publicationSourceCleanupRetryItemBinding struct {
	ItemID              uuid.UUID       `json:"item_id"`
	State               string          `json:"state"`
	SafeError           *string         `json:"safe_error"`
	SourceSnapshot      json.RawMessage `json:"source_snapshot"`
	BorrowerRevision    uuid.UUID       `json:"borrower_revision"`
	MutationClaimUUID   *uuid.UUID      `json:"mutation_claim_uuid"`
	MutationStartedAt   *string         `json:"mutation_started_at"`
	MutationCompletedAt *string         `json:"mutation_completed_at"`
	OwnerUUID           uuid.UUID       `json:"owner_uuid"`
	SourceRootID        uuid.UUID       `json:"source_root_id"`
	SourceLocationID    uuid.UUID       `json:"source_location_id"`
	WorkID              uuid.UUID       `json:"work_id"`
}

func (binding publicationSourceCleanupRetryBinding) valid() bool {
	if binding.Version != 1 || binding.OriginalOperationID == uuid.Nil || binding.OriginalApplicationAttempt <= 0 ||
		binding.OriginalRiverJobID <= 0 || binding.OriginalRiverAttempt <= 0 ||
		binding.OriginalRiverKind != (publicationSourceCleanupJobArgs{}).Kind() ||
		binding.OriginalClaimUUID == uuid.Nil || binding.OriginalBootUUID == uuid.Nil ||
		binding.OriginalDeliveryToken == "" || binding.OriginalClaimState != "recovery_required" ||
		binding.Epoch == uuid.Nil || binding.PositionID == uuid.Nil || binding.PublicationGeneration == uuid.Nil || len(binding.Items) == 0 {
		return false
	}
	for _, item := range binding.Items {
		var snapshot map[string]json.RawMessage
		if item.ItemID == uuid.Nil || item.BorrowerRevision == uuid.Nil || item.OwnerUUID == uuid.Nil ||
			item.SourceRootID == uuid.Nil || item.SourceLocationID == uuid.Nil || item.WorkID == uuid.Nil ||
			(item.State != "claimed" && item.State != "recovery_required") ||
			json.Unmarshal(item.SourceSnapshot, &snapshot) != nil || len(snapshot) == 0 {
			return false
		}
	}
	return true
}

func (binding publicationSourceCleanupRetryBinding) matchesGrant(grant SourceCleanupExplicitRetry) bool {
	return binding.OriginalOperationID == grant.OriginalOperationID &&
		binding.OriginalApplicationAttempt == grant.OriginalApplicationAttempt &&
		binding.OriginalRiverJobID == grant.OriginalRiverJobID && binding.OriginalClaimUUID == grant.OriginalClaimUUID &&
		binding.PositionID == grant.PositionID && binding.Epoch == grant.Epoch && binding.PublicationGeneration == grant.PublicationGeneration
}

// AdmitPublicationSourceCleanupExplicitRetry grants a new, separately fenced
// operation only after the original delivery's owner has persisted its exact
// recovery_required transition. River state/attempt is not used as an owner-
// return signal: failure persistence occurs after the synchronous callback exits.
func (repository *SetupManagerRepository) AdmitPublicationSourceCleanupExplicitRetry(ctx context.Context, originalOperationID uuid.UUID, client RiverInserter) (PublicationSourceCleanupExplicitRetryResult, error) {
	result := PublicationSourceCleanupExplicitRetryResult{}
	if originalOperationID == uuid.Nil || client == nil {
		return result, fmt.Errorf("admit explicit publication source cleanup retry: original operation and River client are required")
	}
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		// Discover the original tuple and validate current inputs before
		// attempting to publish a grant for that exact retained authority.
		var original Operation
		if err := tx.NewSelect().Model(&original).Where("id=?", originalOperationID).Scan(ctx); err != nil {
			if err == sql.ErrNoRows {
				result.Blockers = []string{"original cleanup operation is unavailable"}
				return nil
			}
			return fmt.Errorf("admit explicit publication source cleanup retry: discover original operation: %w", err)
		}
		var summary publicationSourceCleanupOperationSnapshot
		if err := decodeStrictJSON(original.InputSnapshot, &summary); err != nil {
			result.Blockers = []string{"original cleanup operation snapshot is invalid"}
			return nil
		}
		if original.RiverJobID == nil || original.Attempt <= 0 || summary.Version != 1 || summary.PositionID == uuid.Nil || summary.OutputEpoch == uuid.Nil {
			result.Blockers = []string{"original cleanup operation identity is incomplete"}
			return nil
		}
		var claim PublicationExecutionClaim
		if err := tx.NewSelect().Model(&claim).Where("operation_id=?", originalOperationID).Scan(ctx); err != nil {
			if err == sql.ErrNoRows {
				result.Blockers = []string{"original recovery claim is unavailable"}
				return nil
			}
			return fmt.Errorf("admit explicit publication source cleanup retry: discover original claim: %w", err)
		}
		guard := PublicationSourceCleanupDeliveryGuard{
			OperationID: originalOperationID, ApplicationAttempt: original.Attempt, RiverJobID: *original.RiverJobID,
			RiverAttempt: claim.RiverAttempt, ClaimUUID: claim.ClaimUUID, BootUUID: claim.BootUUID,
			DeliveryToken: claim.DeliveryToken, Epoch: summary.OutputEpoch, PositionID: summary.PositionID,
		}
		valid, err := validatePublicationSourceCleanupExecutionInputsPhaseTx(ctx, tx, guard, publicationSourceCleanupExplicitRetryPhase)
		if err != nil {
			return fmt.Errorf("admit explicit publication source cleanup retry: validate retained evidence: %w", err)
		}
		if !valid {
			result.Blockers = []string{"original cleanup delivery is not owner-returned with unchanged current evidence"}
			return nil
		}
		// A frontier is introduced only by returning a consumed recovery delivery.
		// Never let a first admission overwrite or implicitly reset that authority.
		var frontierExists bool
		if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM source_cleanup_recovery_state WHERE original_operation_id=?)`, originalOperationID).Scan(ctx, &frontierExists); err != nil {
			return fmt.Errorf("admit explicit publication source cleanup retry: read current frontier: %w", err)
		}
		if frontierExists {
			result.Blockers = []string{"original cleanup already has a current recovery frontier"}
			return nil
		}
		var duplicate bool
		if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM source_cleanup_explicit_retry WHERE original_operation_id=? AND original_claim_uuid=?)`, originalOperationID, claim.ClaimUUID).Scan(ctx, &duplicate); err != nil {
			return fmt.Errorf("admit explicit publication source cleanup retry: check existing grant: %w", err)
		}
		if duplicate {
			result.Blockers = []string{"original cleanup delivery already has an explicit retry grant"}
			return nil
		}
		binding, err := readPublicationSourceCleanupRetryBinding(ctx, tx, guard, claim, summary)
		if err != nil {
			return fmt.Errorf("admit explicit publication source cleanup retry: capture binding: %w", err)
		}
		encodedBinding, err := json.Marshal(binding)
		if err != nil {
			return fmt.Errorf("admit explicit publication source cleanup retry: encode binding: %w", err)
		}
		recoveryOperationID, grantID := uuid.New(), uuid.New()
		snapshot, err := json.Marshal(publicationSourceCleanupRetryOperationSnapshot{
			Version: 1, PositionID: summary.PositionID, OutputEpoch: summary.OutputEpoch,
			OriginalOperationID: originalOperationID, OriginalClaimUUID: claim.ClaimUUID,
		})
		if err != nil {
			return fmt.Errorf("admit explicit publication source cleanup retry: encode operation snapshot: %w", err)
		}
		recoveryOperation := &Operation{ID: recoveryOperationID, Kind: "retry_publication_sources_v1", State: "queued", Stage: "queued", Attempt: 1, InputSnapshot: snapshot}
		if err := repository.enqueueOwnedCleanupOperationTx(ctx, tx, recoveryOperation, client, publicationSourceCleanupRetryJobArgs{OperationID: recoveryOperationID}); err != nil {
			return fmt.Errorf("admit explicit publication source cleanup retry: enqueue recovery operation: %w", err)
		}
		args := []any{grantID, recoveryOperationID, originalOperationID, original.Attempt, *original.RiverJobID,
			claim.ClaimUUID, summary.PositionID, summary.OutputEpoch, binding.PublicationGeneration, string(encodedBinding),
			originalOperationID, original.Attempt, *original.RiverJobID, string(original.InputSnapshot)}
		args = append(args, cleanupRetryClaimArguments(guard, "recovery_required")...)
		args = append(args, originalOperationID, summary.PositionID, summary.OutputEpoch, binding.PublicationGeneration)
		inserted, err := tx.NewRaw(`INSERT INTO source_cleanup_explicit_retry
			(id,recovery_operation_id,original_operation_id,original_application_attempt,original_river_job_id,original_claim_uuid,position_id,epoch,publication_generation,binding)
			SELECT ?::uuid,?::uuid,?::uuid,?,?,?::uuid,?::uuid,?::uuid,?::uuid,?::jsonb
			WHERE EXISTS (SELECT 1 FROM operation WHERE id=? AND kind='cleanup_publication_sources_v1'
				AND state='failed' AND stage='cleanup_recovery_required' AND attempt=? AND river_job_id=? AND input_snapshot=?::jsonb)
			AND EXISTS (SELECT 1 FROM publication_execution_claim WHERE `+cleanupRetryClaimIdentity+`)
			AND NOT EXISTS (SELECT 1 FROM source_cleanup_recovery_state WHERE original_operation_id=?)
			AND EXISTS (SELECT 1 FROM track_publication WHERE position_id=? AND epoch=? AND generation=?)
			ON CONFLICT (original_operation_id, original_claim_uuid) DO NOTHING`, args...).Exec(ctx)
		if err != nil {
			return fmt.Errorf("admit explicit publication source cleanup retry: insert grant: %w", err)
		}
		if err := requireCleanupRetryWrite(inserted, 1, "insert explicit publication source cleanup retry grant"); err != nil {
			return err
		}
		for _, item := range binding.Items {
			bound, err := tx.NewRaw(`INSERT INTO source_cleanup_explicit_retry_item(retry_id,original_operation_id,item_id,owner_uuid)
				SELECT ?::uuid, i.operation_id, i.id, owner.owner_uuid FROM source_cleanup_item i
				JOIN source_cleanup_owner owner ON owner.item_id=i.id AND owner.operation_id=i.operation_id
				WHERE i.id=? AND i.operation_id=? AND i.position_id=? AND i.epoch=? AND i.publication_generation=?
				AND i.state=? AND i.source_snapshot=?::jsonb AND i.borrower_revision=?
				AND i.safe_error IS NOT DISTINCT FROM ? AND i.mutation_claim_uuid IS NOT DISTINCT FROM ?
				AND i.mutation_started_at IS NOT DISTINCT FROM ?::timestamptz AND i.mutation_completed_at IS NOT DISTINCT FROM ?::timestamptz
				AND owner.application_attempt=? AND owner.river_job_id=? AND owner.owner_uuid=?
				AND owner.source_root_id=? AND owner.source_location_id=? AND owner.work_id=?`,
				grantID, item.ItemID, originalOperationID, guard.PositionID, guard.Epoch, binding.PublicationGeneration,
				item.State, string(item.SourceSnapshot), item.BorrowerRevision, item.SafeError, item.MutationClaimUUID,
				item.MutationStartedAt, item.MutationCompletedAt, guard.ApplicationAttempt, guard.RiverJobID,
				item.OwnerUUID, item.SourceRootID, item.SourceLocationID, item.WorkID).Exec(ctx)
			if err != nil {
				return fmt.Errorf("admit explicit publication source cleanup retry: bind retained item: %w", err)
			}
			if err := requireCleanupRetryWrite(bound, 1, "bind retained cleanup retry item"); err != nil {
				return err
			}
		}
		if err := requirePublicationSourceCleanupRetryOwnership(ctx, tx, recoveryOperationID, originalOperationID); err != nil {
			return err
		}
		result.OperationID = recoveryOperationID
		return nil
	})
	if errors.Is(err, errPublicationSourceCleanupRetryChanged) {
		return PublicationSourceCleanupExplicitRetryResult{Blockers: []string{"original cleanup delivery or retry grant changed during admission"}}, nil
	}
	if err != nil {
		return PublicationSourceCleanupExplicitRetryResult{}, err
	}
	return result, nil
}

// Check the complete graph in the same transaction that publishes a retry.
// Foreign keys and conditional mutations fence the retained row identities.
func requirePublicationSourceCleanupRetryOwnership(ctx context.Context, tx bun.IDB, retryID, originalID uuid.UUID) error {
	exact, err := publicationSourceCleanupRetryOwnershipMatches(ctx, tx, retryID, originalID)
	if err != nil {
		return err
	}
	if !exact {
		return fmt.Errorf("active source cleanup retry requires an exact grant and frontier")
	}
	return nil
}

func publicationSourceCleanupRetryOwnershipMatches(ctx context.Context, tx bun.IDB, retryID, originalID uuid.UUID) (bool, error) {
	var exact bool
	if err := tx.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM source_cleanup_explicit_retry g
		JOIN operation o ON o.id=g.recovery_operation_id
		LEFT JOIN source_cleanup_recovery_state s ON s.original_operation_id=g.original_operation_id
		WHERE g.recovery_operation_id=? AND g.original_operation_id=?
		  AND o.kind='retry_publication_sources_v1' AND o.state IN ('queued','running')
		  AND o.input_snapshot->>'position_id'=g.position_id::text AND o.input_snapshot->>'output_epoch'=g.epoch::text
		  AND o.input_snapshot->>'original_operation_id'=g.original_operation_id::text
		  AND o.input_snapshot->>'original_claim_uuid'=g.original_claim_uuid::text
		  AND EXISTS (SELECT 1 FROM source_cleanup_item item WHERE item.operation_id=g.original_operation_id)
		  AND (SELECT count(*) FROM source_cleanup_explicit_retry_item ref WHERE ref.retry_id=g.id)
			=(SELECT count(*) FROM source_cleanup_item item WHERE item.operation_id=g.original_operation_id)
		  AND NOT EXISTS (SELECT 1 FROM source_cleanup_item item WHERE item.operation_id=g.original_operation_id AND NOT EXISTS (
			SELECT 1 FROM source_cleanup_owner own JOIN source_cleanup_explicit_retry_item ref
			  ON ref.retry_id=g.id AND ref.original_operation_id=own.operation_id AND ref.item_id=own.item_id AND ref.owner_uuid=own.owner_uuid
			WHERE own.item_id=item.id AND own.operation_id=item.operation_id))
		  AND (g.frontier_revision IS NULL AND s.original_operation_id IS NULL
			OR g.frontier_revision=s.revision AND s.returned_recovery_operation_id<>o.id
			  AND s.proof->'original_binding'=g.binding
			  AND s.proof @> jsonb_build_object('version',1,
				'returned_recovery_operation_id',s.returned_recovery_operation_id,
				'returned_application_attempt',s.returned_application_attempt,'returned_river_job_id',s.returned_river_job_id,
				'returned_river_attempt',s.returned_river_attempt,'returned_claim_uuid',s.returned_claim_uuid,
				'returned_boot_uuid',s.returned_boot_uuid,'returned_delivery_token',s.returned_delivery_token)
			  AND s.proof->'folded_items'=(SELECT jsonb_agg(to_jsonb(i) ORDER BY i.item_id) FROM source_cleanup_recovery_item i
				WHERE i.original_operation_id=g.original_operation_id)
			  AND (SELECT count(*) FROM source_cleanup_recovery_item i WHERE i.original_operation_id=g.original_operation_id)
				=(SELECT count(*) FROM source_cleanup_item i WHERE i.operation_id=g.original_operation_id)))`,
		retryID, originalID).Scan(ctx, &exact); err != nil {
		return false, fmt.Errorf("check source cleanup retry ownership: %w", err)
	}
	return exact, nil
}

func readPublicationSourceCleanupRetryBinding(ctx context.Context, tx bun.IDB, guard PublicationSourceCleanupDeliveryGuard, claim PublicationExecutionClaim, summary publicationSourceCleanupOperationSnapshot) (publicationSourceCleanupRetryBinding, error) {
	binding := publicationSourceCleanupRetryBinding{
		Version: 1, OriginalOperationID: guard.OperationID, OriginalApplicationAttempt: guard.ApplicationAttempt,
		OriginalRiverJobID: guard.RiverJobID, OriginalRiverAttempt: claim.RiverAttempt, OriginalClaimUUID: claim.ClaimUUID,
		OriginalBootUUID: claim.BootUUID, OriginalDeliveryToken: claim.DeliveryToken, OriginalClaimState: claim.State,
		Epoch: guard.Epoch, PositionID: guard.PositionID,
	}
	// The owner-returned operation/claim tuple is retained authority. River may
	// garbage-collect the old job without invalidating that tuple.
	binding.OriginalRiverKind = (publicationSourceCleanupJobArgs{}).Kind()
	if err := tx.NewRaw(`SELECT generation FROM track_publication WHERE position_id=? AND epoch=?`, guard.PositionID, guard.Epoch).Scan(ctx, &binding.PublicationGeneration); err != nil {
		return binding, err
	}
	var items []SourceCleanupItem
	if err := tx.NewSelect().Model(&items).Where("operation_id=?", guard.OperationID).Order("id ASC").Scan(ctx); err != nil {
		return binding, err
	}
	var owners []SourceCleanupOwner
	if err := tx.NewSelect().Model(&owners).Where("operation_id=?", guard.OperationID).Order("item_id ASC").Scan(ctx); err != nil {
		return binding, err
	}
	if len(items) == 0 || len(items) != len(owners) {
		return binding, fmt.Errorf("retained item and owner set changed after validation")
	}
	binding.Items = make([]publicationSourceCleanupRetryItemBinding, len(items))
	for i, item := range items {
		owner := owners[i]
		if owner.ItemID != item.ID || item.BorrowerRevision == nil || *item.BorrowerRevision == uuid.Nil {
			return binding, fmt.Errorf("retained item-owner identity changed after validation")
		}
		var started, completed *string
		if item.MutationStartedAt != nil {
			value := item.MutationStartedAt.UTC().Format(time.RFC3339Nano)
			started = &value
		}
		if item.MutationCompletedAt != nil {
			value := item.MutationCompletedAt.UTC().Format(time.RFC3339Nano)
			completed = &value
		}
		binding.Items[i] = publicationSourceCleanupRetryItemBinding{
			ItemID: item.ID, State: item.State, SafeError: item.SafeError, SourceSnapshot: append(json.RawMessage(nil), item.SourceSnapshot...),
			BorrowerRevision: *item.BorrowerRevision, MutationClaimUUID: item.MutationClaimUUID,
			MutationStartedAt: started, MutationCompletedAt: completed, OwnerUUID: owner.OwnerUUID,
			SourceRootID: owner.SourceRootID, SourceLocationID: owner.SourceLocationID, WorkID: owner.WorkID,
		}
	}
	if !binding.valid() {
		return binding, fmt.Errorf("retained source cleanup retry binding is invalid")
	}
	return binding, nil
}

var _ river.JobArgs = publicationSourceCleanupRetryJobArgs{}
