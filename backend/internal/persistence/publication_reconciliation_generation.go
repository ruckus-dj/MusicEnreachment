package persistence

import (
	"context"
	"database/sql"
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

// ResolvePublicationReconciliationContext reads facts for an actionable
// generation, or returns nil if the scheduling hint is no longer actionable.
func (repository *SetupManagerRepository) ResolvePublicationReconciliationContext(ctx context.Context, guard PendingPublicationUpdate) (*PublicationReconciliationContext, error) {
	var result *PublicationReconciliationContext
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		current, err := lockPendingPublicationUpdate(ctx, tx, guard)
		if err != nil || !current {
			return err
		}
		var snapshot PublicationReconciliationContext
		if err := tx.NewRaw(`SELECT rt.release_id,r.requested_generation,
			EXISTS (SELECT 1 FROM track_publication p WHERE p.position_id=r.position_id) AS has_current_publication
			FROM publication_reconciliation_request r JOIN release_track rt ON rt.id=r.position_id
			WHERE r.output_epoch=? AND r.position_id=?`, guard.OutputEpoch, guard.PositionID).Scan(ctx, &snapshot); err != nil {
			return fmt.Errorf("read publication reconciliation facts: %w", err)
		}
		if err := tx.NewRaw(`SELECT scope,generation FROM publication_reconciliation_dirty_scope
			WHERE output_epoch=? AND position_id=? ORDER BY scope`, guard.OutputEpoch, guard.PositionID).Scan(ctx, &snapshot.DirtyScopes); err != nil {
			return fmt.Errorf("read publication reconciliation dirty scopes: %w", err)
		}
		result = &snapshot
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// AcknowledgePendingPublicationUpdateWith belongs in the transaction
// which records the successful reconciliation decision. Callers acquire their
// domain/admission resources before locking the generation.
func (repository *SetupManagerRepository) AcknowledgePendingPublicationUpdateWith(ctx context.Context, tx bun.Tx, guard PendingPublicationUpdate) (bool, error) {
	if tx.Tx == nil {
		return false, fmt.Errorf("acknowledge publication reconciliation: transaction is required")
	}
	current, err := lockPendingPublicationUpdate(ctx, tx, guard)
	if err != nil || !current {
		return false, err
	}
	if _, err := tx.NewRaw(`DELETE FROM publication_reconciliation_dirty_scope
		WHERE output_epoch=? AND position_id=? AND generation<=?`,
		guard.OutputEpoch, guard.PositionID, guard.ObservedGeneration).Exec(ctx); err != nil {
		return false, err
	}
	if _, err := tx.NewRaw(`UPDATE publication_reconciliation_request
		SET reconciled_generation=GREATEST(reconciled_generation,?)
		WHERE output_epoch=? AND position_id=?`,
		guard.ObservedGeneration, guard.OutputEpoch, guard.PositionID).Exec(ctx); err != nil {
		return false, err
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
		if err := lockSourceFingerprintMutations(ctx, tx); err != nil {
			return fmt.Errorf("acknowledge unpublished publication reconciliation: lock source mutations: %w", err)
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
		// Admission and publication settlement take FOR UPDATE on this singleton
		// before changing namespace ownership. Holding FOR SHARE serializes this
		// absence proof with those domain mutations before locking the generation.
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
