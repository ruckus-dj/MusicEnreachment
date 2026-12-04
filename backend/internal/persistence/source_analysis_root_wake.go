package persistence

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/uptrace/bun"
)

const SourceAnalysisRootWakeJobKind = "source_analysis_root_wake_v1"

type SourceAnalysisRootWakeArgs struct {
	RootID uuid.UUID `json:"root_id"`
}

func (SourceAnalysisRootWakeArgs) Kind() string { return SourceAnalysisRootWakeJobKind }

func (SourceAnalysisRootWakeArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: "pipeline-dispatch"}
}

// enqueueSourceAnalysisRootWake checks the same durable eligibility as pending
// root dispatch, after fresh scan work has been admitted in this transaction.
func enqueueSourceAnalysisRootWake(ctx context.Context, tx bun.Tx, rootID uuid.UUID, client RiverInserter) error {
	if rootID == uuid.Nil || client == nil {
		return nil
	}
	var pending bool
	if err := tx.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM source_root root
		JOIN source_analysis_work ON source_analysis_work.source_root_id=root.id
		WHERE root.id=? AND root.inventory_path=root.configured_path
		AND NOT EXISTS (SELECT 1 FROM operation o WHERE o.target_source_root_id=root.id
			AND o.kind='scan_source' AND o.state IN ('queued','running'))
		AND source_analysis_work.configured_path=root.configured_path
		AND source_analysis_work.inventory_path=root.inventory_path
		AND source_analysis_work.current_location_id=source_analysis_work.location_id
		AND source_analysis_work.invalidated_at IS NULL
		AND EXISTS (SELECT 1 FROM source_analysis_step s WHERE s.work_id=source_analysis_work.id AND s.state='pending')
		AND `+unreservedSourceAnalysisWork+`
	)`, rootID).Scan(ctx, &pending); err != nil {
		return fmt.Errorf("check pending source analysis for root wake: %w", err)
	}
	if !pending {
		return nil
	}
	if _, err := client.InsertTx(ctx, tx.Tx, SourceAnalysisRootWakeArgs{RootID: rootID}, nil); err != nil {
		return fmt.Errorf("enqueue source analysis root wake: %w", err)
	}
	return nil
}

// enqueuePendingSourceAnalysisRootWakes targets only roots with current ordinary
// pending work. Each root is rechecked by the individual wake helper.
func enqueuePendingSourceAnalysisRootWakes(ctx context.Context, tx bun.Tx, client RiverInserter) error {
	if client == nil {
		return nil
	}
	var rootIDs []uuid.UUID
	err := tx.NewRaw(`SELECT DISTINCT root.id FROM source_root root
		JOIN source_analysis_work ON source_analysis_work.source_root_id=root.id
		JOIN source_analysis_step s ON s.work_id=source_analysis_work.id
		WHERE root.inventory_path=root.configured_path
		AND NOT EXISTS (SELECT 1 FROM operation o WHERE o.target_source_root_id=root.id
			AND o.kind='scan_source' AND o.state IN ('queued','running'))
		AND source_analysis_work.configured_path=root.configured_path
		AND source_analysis_work.inventory_path=root.inventory_path
		AND source_analysis_work.current_location_id=source_analysis_work.location_id
		AND source_analysis_work.invalidated_at IS NULL AND s.state='pending'
		AND `+unreservedSourceAnalysisWork+` ORDER BY root.id`).Scan(ctx, &rootIDs)
	if err != nil {
		return fmt.Errorf("list pending source analysis roots for wake: %w", err)
	}
	for _, rootID := range rootIDs {
		if err := enqueueSourceAnalysisRootWake(ctx, tx, rootID, client); err != nil {
			return err
		}
	}
	return nil
}
