package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type PublicationReconciliationContext struct {
	ReleaseID             uuid.UUID
	RequestedGeneration   int64
	DirtyScopes           []PublicationReconciliationDirtyScope
	HasCurrentPublication bool
}

type PublicationReconciliationDirtyScope struct {
	Scope      string
	Generation int64
}

func (repository *SetupManagerRepository) retireSupersededPublicationRefresh(ctx context.Context, guard PendingPublicationUpdate) (bool, error) {
	if guard.SupersededRefreshID == uuid.Nil {
		return true, nil
	}
	var released bool
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var err error
		released, err = releaseSupersededPublicationRefresh(ctx, tx, guard)
		return err
	})
	return released && err == nil, err
}

func readPublicationReconciliationContextTx(ctx context.Context, tx bun.Tx, guard PendingPublicationUpdate) (*PublicationReconciliationContext, error) {
	if !guard.validPendingUpdate() {
		return nil, fmt.Errorf("publication reconciliation requires a valid pending generation fence")
	}
	var snapshot PublicationReconciliationContext
	err := tx.NewRaw(`SELECT rt.release_id,r.requested_generation,
		EXISTS (SELECT 1 FROM track_publication p WHERE p.position_id=r.position_id) AS has_current_publication
		FROM publication_reconciliation_request r JOIN release_track rt ON rt.id=r.position_id
		JOIN publication_namespace_state ns ON ns.singleton=true AND ns.output_epoch=r.output_epoch
		WHERE r.output_epoch=? AND r.position_id=? AND r.requested_generation=?
		AND r.requested_generation>r.reconciled_generation
		AND `+publicationReconciliationCurrentSatisfied+`
		AND NOT EXISTS (SELECT 1 FROM track_publication_attempt a WHERE a.position_id=r.position_id)`,
		guard.OutputEpoch, guard.PositionID, guard.ObservedGeneration).Scan(ctx, &snapshot)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read publication reconciliation facts: %w", err)
	}
	if err := tx.NewRaw(`SELECT scope,generation FROM publication_reconciliation_dirty_scope
		WHERE output_epoch=? AND position_id=? AND generation<=? ORDER BY scope`,
		guard.OutputEpoch, guard.PositionID, guard.ObservedGeneration).Scan(ctx, &snapshot.DirtyScopes); err != nil {
		return nil, fmt.Errorf("read publication reconciliation dirty scopes: %w", err)
	}
	return &snapshot, nil
}

// AcknowledgePendingPublicationUpdateWith belongs in the transaction
// which records the successful reconciliation decision. Callers acquire their
// domain/admission resources, including the position fence against concurrent
// attempt admission, before updating the generation.
func (repository *SetupManagerRepository) AcknowledgePendingPublicationUpdateWith(ctx context.Context, tx bun.Tx, guard PendingPublicationUpdate) (bool, error) {
	if tx.Tx == nil {
		return false, fmt.Errorf("acknowledge publication reconciliation: transaction is required")
	}
	if !guard.validPendingUpdate() {
		return false, fmt.Errorf("publication reconciliation requires a valid pending generation fence")
	}
	if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
		return false, fmt.Errorf("acknowledge publication reconciliation: acquire output admission gate: %w", err)
	}
	result, err := tx.NewRaw(`UPDATE publication_reconciliation_request r
		SET reconciled_generation=r.requested_generation
		WHERE r.output_epoch=? AND r.position_id=? AND r.requested_generation=?
		  AND r.reconciled_generation<r.requested_generation
		  AND EXISTS (SELECT 1 FROM publication_namespace_state ns
			WHERE ns.singleton=true AND ns.output_epoch=r.output_epoch)
		  AND `+publicationReconciliationCurrentSatisfied+`
		  AND NOT EXISTS (SELECT 1 FROM track_publication_attempt a WHERE a.position_id=r.position_id)`,
		guard.OutputEpoch, guard.PositionID, guard.ObservedGeneration).Exec(ctx)
	if err != nil {
		return false, fmt.Errorf("acknowledge publication reconciliation generation: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("count acknowledged publication reconciliation requests: %w", err)
	}
	if affected == 0 {
		return false, nil
	}
	if affected != 1 {
		return false, fmt.Errorf("acknowledge publication reconciliation: expected one request, updated %d", affected)
	}

	if _, err := tx.NewRaw(`DELETE FROM publication_reconciliation_dirty_scope
		WHERE output_epoch=? AND position_id=? AND generation<=?`,
		guard.OutputEpoch, guard.PositionID, guard.ObservedGeneration).Exec(ctx); err != nil {
		return false, fmt.Errorf("clear acknowledged publication reconciliation dirty scopes: %w", err)
	}
	err = settleScanPipelinePublicationReconciliation(ctx, tx, guard.OutputEpoch, guard.PositionID, guard.ObservedGeneration)
	return err == nil, err
}

// AcknowledgePublicationReconciliationUnpublished records that no publication
// exists yet. Reconciliation is not authority to create the first publication;
// the user must confirm its preview explicitly.
func (repository *SetupManagerRepository) AcknowledgePublicationReconciliationUnpublished(ctx context.Context, releaseID uuid.UUID, guard PendingPublicationUpdate) (bool, error) {
	if releaseID == uuid.Nil {
		return false, fmt.Errorf("acknowledge unpublished publication reconciliation: release is required")
	}
	var acknowledged bool
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("acknowledge unpublished publication reconciliation: lock output gate: %w", err)
		}
		var epoch uuid.UUID
		if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true FOR SHARE`).Scan(ctx, &epoch); err != nil {
			return fmt.Errorf("acknowledge unpublished publication reconciliation: lock output epoch: %w", err)
		}
		if epoch != guard.OutputEpoch {
			return nil
		}
		var actualRelease uuid.UUID
		if err := tx.NewRaw(`SELECT release_id FROM release_track WHERE id=? FOR SHARE`, guard.PositionID).Scan(ctx, &actualRelease); err != nil {
			return fmt.Errorf("acknowledge unpublished publication reconciliation: lock position: %w", err)
		}
		if actualRelease != releaseID {
			return nil
		}
		// CURRENT and the attempt can both be absent. The exact release_track
		// row above is their shared anchor with admission and settlement; the
		// epoch lock excludes wide namespace changes, not other positions.
		var current, retained bool
		if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM track_publication WHERE position_id=?)`, guard.PositionID).Scan(ctx, &current); err != nil {
			return fmt.Errorf("acknowledge unpublished publication reconciliation: recheck CURRENT: %w", err)
		}
		if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM track_publication_attempt WHERE position_id=?)`, guard.PositionID).Scan(ctx, &retained); err != nil {
			return fmt.Errorf("acknowledge unpublished publication reconciliation: recheck retained attempt: %w", err)
		}
		if current || retained {
			return nil
		}
		var err error
		acknowledged, err = repository.AcknowledgePendingPublicationUpdateWith(ctx, tx, guard)
		return err
	})
	return acknowledged && err == nil, err
}

func lockPublicationReconciliationRequest(ctx context.Context, tx bun.Tx, epoch, position uuid.UUID) (bool, error) {
	if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
		return false, fmt.Errorf("lock publication reconciliation output admission: %w", err)
	}
	var current uuid.UUID
	if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &current); err != nil {
		return false, err
	}
	if current != epoch {
		return false, nil
	}
	var generation int64
	err := tx.NewRaw(`SELECT requested_generation FROM publication_reconciliation_request WHERE output_epoch=? AND position_id=? FOR UPDATE`, epoch, position).Scan(ctx, &generation)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return err == nil, err
}
