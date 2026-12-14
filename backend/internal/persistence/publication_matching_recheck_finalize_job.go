package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/uptrace/bun"
)

const MatchingRecheckMovedFinalizeJobKind = "matching_recheck_moved_finalize_v1"

// MatchingRecheckMovedFinalizeArgs identifies a receipt set, not cleanup authority.
type MatchingRecheckMovedFinalizeArgs struct {
	RecheckID   uuid.UUID `json:"recheck_id"`
	OutputEpoch uuid.UUID `json:"output_epoch"`
}

func (MatchingRecheckMovedFinalizeArgs) Kind() string {
	return MatchingRecheckMovedFinalizeJobKind
}

func (MatchingRecheckMovedFinalizeArgs) InsertOpts() river.InsertOpts {
	// Complete-success settlement and recovery both advance publication progress.
	// A terminal job is not delivery authority and must not suppress recovery.
	return river.InsertOpts{Queue: MaintenanceQueue}
}

const missingMatchingRecheckMovedFinalizeDelivery = `r.state='publishing'
	AND NOT EXISTS (SELECT 1 FROM output_reset_journal WHERE state<>'finished')
	AND EXISTS (SELECT 1 FROM matching_local_recheck_publication p
		WHERE p.recheck_id=r.id AND p.output_epoch=ns.output_epoch AND NOT p.same_path AND p.committed_at IS NOT NULL)
	AND NOT EXISTS (SELECT 1 FROM matching_local_recheck_publication p
		WHERE p.recheck_id=r.id AND (p.output_epoch<>ns.output_epoch OR p.committed_at IS NULL))
	AND NOT EXISTS (SELECT 1 FROM river_job job WHERE job.kind=?
		AND job.args->>'recheck_id'=r.id::text AND job.args->>'output_epoch'=ns.output_epoch::text
		AND job.state IN ('available','pending','running','retryable','scheduled'))`

// RecoverMissingMatchingRecheckMovedFinalizeDeliveries restores delivery from
// the complete receipt ledger, which remains authoritative when River has no
// live job. It never performs filesystem work or authorizes cleanup itself.
func (repository *SetupManagerRepository) RecoverMissingMatchingRecheckMovedFinalizeDeliveries(ctx context.Context) error {
	const page = 128
	cursor := uuid.Nil
	var result error
	for {
		var ids []uuid.UUID
		err := repository.db.NewRaw(`SELECT r.id FROM matching_local_recheck r
			CROSS JOIN publication_namespace_state ns WHERE ns.singleton=true AND r.id>? AND `+
			missingMatchingRecheckMovedFinalizeDelivery+` ORDER BY r.id LIMIT ?`, cursor, MatchingRecheckMovedFinalizeJobKind, page).Scan(ctx, &ids)
		if err != nil {
			return errors.Join(result, fmt.Errorf("find missing matching recheck finalizer deliveries: %w", err))
		}
		for _, id := range ids {
			if err := repository.recoverMatchingRecheckMovedFinalizeDelivery(ctx, id); err != nil {
				result = errors.Join(result, fmt.Errorf("recover matching recheck finalizer %s: %w", id, err))
			}
		}
		if len(ids) < page {
			return result
		}
		cursor = ids[len(ids)-1]
	}
}

func (repository *SetupManagerRepository) recoverMatchingRecheckMovedFinalizeDelivery(ctx context.Context, id uuid.UUID) error {
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var epoch uuid.UUID
		var progress int64
		err := tx.NewRaw(`SELECT r.publication_progress,ns.output_epoch FROM matching_local_recheck r
			CROSS JOIN publication_namespace_state ns WHERE ns.singleton AND r.id=? AND `+
			missingMatchingRecheckMovedFinalizeDelivery, id, MatchingRecheckMovedFinalizeJobKind).Scan(ctx, &progress, &epoch)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		// Record real delivery progress on the exact set. If another recovery
		// inserts a live job while this waits, its revision change loses this CAS.
		var changed uuid.UUID
		err = tx.NewRaw(`UPDATE matching_local_recheck r SET publication_progress=publication_progress+1
			FROM publication_namespace_state ns WHERE ns.singleton AND ns.output_epoch=?
				AND r.id=? AND r.publication_progress=? AND `+missingMatchingRecheckMovedFinalizeDelivery+`
			RETURNING r.id`, epoch, id, progress, MatchingRecheckMovedFinalizeJobKind).Scan(ctx, &changed)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if repository.riverInserter == nil {
			return errors.New("matching recheck finalizer inserter is unavailable")
		}
		delivery, err := repository.riverInserter.InsertTx(ctx, tx.Tx, MatchingRecheckMovedFinalizeArgs{RecheckID: id, OutputEpoch: epoch}, nil)
		if err != nil {
			return err
		}
		if delivery == nil || delivery.Job == nil || delivery.Job.ID <= 0 {
			return errors.New("matching recheck finalizer job is missing")
		}
		return nil
	})
}
