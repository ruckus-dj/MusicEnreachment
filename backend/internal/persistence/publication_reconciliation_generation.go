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
	return acknowledgePublicationGeneration(ctx, tx, guard, uuid.Nil, uuid.Nil)
}

func acknowledgePublicationGeneration(ctx context.Context, tx bun.Tx, guard PendingPublicationUpdate, release, current uuid.UUID) (bool, error) {
	if tx.Tx == nil {
		return false, fmt.Errorf("acknowledge publication reconciliation: transaction is required")
	}
	if !guard.validPendingUpdate() {
		return false, fmt.Errorf("publication reconciliation requires a valid pending generation fence")
	}
	var proof string
	args := []any{guard.OutputEpoch, guard.PositionID, guard.ObservedGeneration}
	if release != uuid.Nil {
		proof = ` AND EXISTS (SELECT 1 FROM release_track WHERE id=r.position_id AND release_id=?)`
		args = append(args, release)
		if current == uuid.Nil {
			proof += ` AND NOT EXISTS (SELECT 1 FROM track_publication WHERE position_id=r.position_id)`
		} else {
			proof += ` AND EXISTS (SELECT 1 FROM track_publication WHERE position_id=r.position_id AND epoch=r.output_epoch AND generation=?)`
			args = append(args, current)
		}
	}
	result, err := tx.NewRaw(`UPDATE publication_reconciliation_request r
		SET reconciled_generation=r.requested_generation
		WHERE r.output_epoch=? AND r.position_id=? AND r.requested_generation=?
		  AND r.reconciled_generation<r.requested_generation
		  AND EXISTS (SELECT 1 FROM publication_namespace_state ns
			WHERE ns.singleton=true AND ns.output_epoch=r.output_epoch)
		  AND `+publicationReconciliationCurrentSatisfied+`
		  AND NOT EXISTS (SELECT 1 FROM track_publication_attempt a WHERE a.position_id=r.position_id)`+proof,
		args...).Exec(ctx)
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

// Each committed change of CURRENT or attempt ownership advances this
// position's revision, independently of demand. An absent row can only be
// created, never overwritten. A losing demand CAS rolls back this proof too.
func (repository *SetupManagerRepository) acknowledgeObservedPublication(ctx context.Context, guard PendingPublicationUpdate, release, current uuid.UUID, revision int64) (bool, error) {
	stale := errors.New("publication ownership changed")
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var result sql.Result
		var err error
		if revision == 0 {
			result, err = tx.ExecContext(ctx, `INSERT INTO publication_owner_revision(position_id,revision,acknowledged_revision)
				SELECT id,1,1 FROM release_track WHERE id=? AND release_id=?
				ON CONFLICT (position_id) DO NOTHING`, guard.PositionID, release)
		} else {
			result, err = tx.ExecContext(ctx, `UPDATE publication_owner_revision SET acknowledged_revision=revision
				WHERE position_id=? AND revision=?`, guard.PositionID, revision)
		}
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return stale
		}
		ok, err := acknowledgePublicationGeneration(ctx, tx, guard, release, current)
		if err == nil && !ok {
			return stale
		}
		return err
	})
	if errors.Is(err, stale) {
		return false, nil
	}
	return err == nil, err
}

// AcknowledgePublicationReconciliationUnpublished records that no publication
// exists yet. Reconciliation is not authority to create the first publication;
// the user must confirm its preview explicitly.
func (repository *SetupManagerRepository) AcknowledgePublicationReconciliationUnpublished(ctx context.Context, releaseID uuid.UUID, guard PendingPublicationUpdate) (bool, error) {
	if releaseID == uuid.Nil {
		return false, fmt.Errorf("acknowledge unpublished publication reconciliation: release is required")
	}
	var revision int64
	err := repository.db.NewRaw(`SELECT COALESCE((SELECT revision FROM publication_owner_revision WHERE position_id=?),0)
		WHERE NOT EXISTS (SELECT 1 FROM track_publication_attempt WHERE position_id=?)
		AND NOT EXISTS (SELECT 1 FROM track_publication WHERE position_id=?)`,
		guard.PositionID, guard.PositionID, guard.PositionID).Scan(ctx, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return repository.acknowledgeObservedPublication(ctx, guard, releaseID, uuid.Nil, revision)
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
