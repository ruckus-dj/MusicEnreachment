package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type automaticAlbumTerminalJob struct {
	Kind  string          `bun:"kind"`
	Queue string          `bun:"queue"`
	State string          `bun:"state"`
	Args  json.RawMessage `bun:"args"`
}

func automaticAlbumTerminalState(state string) bool {
	return state == "completed" || state == "cancelled" || state == "discarded"
}

// RecoverTerminalAutomaticAlbumPlanner closes a grant only when no cover
// successor took ownership before the exact planner exited.
func (repository *SetupManagerRepository) RecoverTerminalAutomaticAlbumPlanner(ctx context.Context, jobID int64) error {
	var raw []byte
	err := repository.db.NewRaw(`SELECT args FROM river_job WHERE id=? AND kind=? AND queue=?
		AND state IN ('completed','cancelled','discarded')`, jobID, (PublicationAutoAlbumArgs{}).Kind(), PublicationAutoAlbumQueue).Scan(ctx, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read terminal album planner: %w", err)
	}
	var args PublicationAutoAlbumArgs
	if err := json.Unmarshal(raw, &args); err != nil || args.ApplyOperationID == uuid.Nil || args.Delivery == uuid.Nil {
		return nil
	}
	return repository.recoverAutomaticAlbumPlanner(ctx, args, jobID)
}

// RecoverTerminalAutomaticAlbumPlanners covers missed terminal signals and
// pruned deliveries. It does not admit new work.
func (repository *SetupManagerRepository) RecoverTerminalAutomaticAlbumPlanners(ctx context.Context) error {
	var after uuid.UUID
	for {
		var page []struct {
			ApplyID  uuid.UUID `bun:"apply_operation_id"`
			Delivery uuid.UUID `bun:"album_delivery"`
		}
		if err := repository.db.NewRaw(`SELECT a.apply_operation_id,a.album_delivery
			FROM publication_automatic_album a
			WHERE a.apply_operation_id>?
			AND NOT jsonb_path_exists(a.scope,?::jsonpath)
			AND NOT EXISTS (SELECT 1 FROM river_job j WHERE j.kind=? AND j.queue=?
				AND j.args->>'apply_operation_id'=a.apply_operation_id::text AND j.args->>'delivery'=a.album_delivery::text
				AND j.state NOT IN ('completed','cancelled','discarded'))
			ORDER BY a.apply_operation_id LIMIT 128`, after, automaticAlbumActiveCurrentPositionsPath, (PublicationAutoAlbumArgs{}).Kind(), PublicationAutoAlbumQueue).Scan(ctx, &page); err != nil {
			return fmt.Errorf("list terminal album planners: %w", err)
		}
		for _, row := range page {
			if err := repository.recoverAutomaticAlbumPlanner(ctx, PublicationAutoAlbumArgs{ApplyOperationID: row.ApplyID, Delivery: row.Delivery}, 0); err != nil {
				return err
			}
			after = row.ApplyID
		}
		if len(page) < 128 {
			return nil
		}
	}
}

func (repository *SetupManagerRepository) recoverAutomaticAlbumPlanner(ctx context.Context, args PublicationAutoAlbumArgs, expectedJobID int64) error {
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		row, scope, err := lockAutomaticAlbumPrerequisites(ctx, tx, args.ApplyOperationID, args.Delivery)
		if err != nil || row == nil {
			return err
		}
		if len(scope) > 0 {
			// Cover delivery recovery owns this budget, even if its River
			// job has already disappeared. Do not close the album first.
			if cover := scope[0].FirstCoverDemand; cover != nil && cover.JobID > 0 && !cover.Exhausted {
				return nil
			}
		}
		for _, position := range scope {
			if lookup := position.FirstLyricsLookup; position.Prerequisites == nil && lookup != nil && lookup.JobID > 0 && !lookup.Exhausted {
				// The lyrics reconciler owns this handoff, even after pruning.
				return nil
			}
		}
		var jobs []struct {
			ID    int64
			State string
		}
		if err := tx.NewRaw(`SELECT id,state FROM river_job WHERE kind=? AND queue=?
			AND args->>'apply_operation_id'=? AND args->>'delivery'=? ORDER BY id FOR UPDATE`,
			args.Kind(), PublicationAutoAlbumQueue, args.ApplyOperationID.String(), args.Delivery.String()).Scan(ctx, &jobs); err != nil {
			return err
		}
		exact := expectedJobID == 0
		for _, job := range jobs {
			if !automaticAlbumTerminalState(job.State) {
				return nil
			}
			exact = exact || job.ID == expectedJobID
		}
		if !exact {
			return nil
		}
		return settleAutomaticAlbumPlannerTx(ctx, tx, args.ApplyOperationID, args.Delivery, true)
	})
}

// RecoverTerminalAutomaticAlbumChild handles a terminal notification for the
// exact registered child. The notification itself is not evidence of failure.
func (repository *SetupManagerRepository) RecoverTerminalAutomaticAlbumChild(ctx context.Context, jobID int64) error {
	if repository == nil || repository.db == nil || jobID <= 0 {
		return errors.New("recover terminal automatic album child: invalid input")
	}
	var job automaticAlbumTerminalJob
	err := repository.db.NewRaw(`SELECT kind,queue,state,args FROM river_job WHERE id=? AND kind=?`,
		jobID, (AutomaticAlbumPositionArgs{}).Kind()).Scan(ctx, &job)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read terminal automatic album child: %w", err)
	}
	if !automaticAlbumTerminalState(job.State) {
		return nil
	}
	var args AutomaticAlbumPositionArgs
	if err := json.Unmarshal(job.Args, &args); err != nil || args.ApplyOperationID == uuid.Nil || args.Delivery == uuid.Nil || args.PositionID == uuid.Nil {
		return nil
	}
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		row, scope, err := lockAutomaticAlbumPrerequisites(ctx, tx, args.ApplyOperationID, args.Delivery)
		if err != nil || row == nil {
			return err
		}
		p := automaticAlbumPrerequisiteAt(scope, args.PositionID)
		if p == nil || p.Done {
			return nil
		}
		if err := recoverAutomaticAlbumTerminalPosition(ctx, tx, row, args.PositionID, p, jobID, false); err != nil {
			return err
		}
		if p.Done {
			return finishAutomaticAlbumPositionsTx(ctx, tx, row, scope)
		}
		return nil
	})
}

// recoverAutomaticAlbumTerminalPosition is called with the grant locked. It
// locks and rechecks the River row after proving the registered child ID.
func recoverAutomaticAlbumTerminalPosition(ctx context.Context, tx bun.Tx, row *automaticAlbumPrerequisiteRow, positionID uuid.UUID, p *automaticAlbumPrerequisites, jobID int64, allowMissing bool) error {
	if jobID <= 0 || p.PositionJobID != jobID || p.Done || !p.CurrentData {
		return nil
	}
	var job automaticAlbumTerminalJob
	err := tx.NewRaw(`SELECT kind,queue,state,args FROM river_job WHERE id=? FOR UPDATE`, jobID).Scan(ctx, &job)
	if errors.Is(err, sql.ErrNoRows) {
		if allowMissing {
			p.Done, p.Failed = true, true
			return recordAutomaticPositionOutcome(ctx, tx, row, positionID, automaticPositionBlocked, "automatic_publication_delivery_interrupted", nil)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("lock terminal automatic album child: %w", err)
	}
	var args AutomaticAlbumPositionArgs
	if job.Kind != args.Kind() || job.Queue != PublicationAutoAlbumQueue || !automaticAlbumTerminalState(job.State) ||
		json.Unmarshal(job.Args, &args) != nil || args.ApplyOperationID != row.ApplyOperationID ||
		args.Delivery != row.Delivery || args.PositionID != positionID {
		return nil
	}
	p.Done, p.Failed = true, true
	return recordAutomaticPositionOutcome(ctx, tx, row, positionID, automaticPositionBlocked, "automatic_publication_delivery_interrupted", nil)
}

// RecoverTerminalAutomaticAlbumChildren closes the LISTEN reconnect gap once.
// Each page contains only grants with an unacknowledged missing or terminal
// child; every candidate is re-proved under the grant and job locks.
func (repository *SetupManagerRepository) RecoverTerminalAutomaticAlbumChildren(ctx context.Context) error {
	if repository == nil || repository.db == nil {
		return errors.New("recover terminal automatic album children: invalid input")
	}
	const pageSize = 100
	var afterApply, afterDelivery uuid.UUID
	for {
		var page []struct {
			ApplyID  uuid.UUID `bun:"apply_operation_id"`
			Delivery uuid.UUID `bun:"album_delivery"`
		}
		err := repository.db.NewRaw(`SELECT a.apply_operation_id,a.album_delivery
			FROM publication_automatic_album a
			WHERE (a.apply_operation_id,a.album_delivery) > (?,?)
			AND EXISTS (
				SELECT 1 FROM jsonb_array_elements(a.scope) AS pos
				LEFT JOIN river_job j ON j.id = (pos->'prerequisites'->>'position_job_id')::bigint
				WHERE pos->'prerequisites'->>'current_data' = 'true'
					AND COALESCE(pos->'prerequisites'->>'done','false') = 'false'
					AND (pos->'prerequisites'->>'position_job_id')::bigint > 0
					AND (j.id IS NULL OR (j.kind=? AND j.queue=?
						AND j.state IN ('completed','cancelled','discarded')
						AND j.args->>'apply_operation_id'=a.apply_operation_id::text
						AND j.args->>'delivery'=a.album_delivery::text
						AND j.args->>'position_id'=pos->>'position_id'))
			) ORDER BY a.apply_operation_id,a.album_delivery LIMIT ?`,
			afterApply, afterDelivery,
			(AutomaticAlbumPositionArgs{}).Kind(), PublicationAutoAlbumQueue, pageSize).Scan(ctx, &page)
		if err != nil {
			return fmt.Errorf("find terminal automatic album children: %w", err)
		}
		for _, candidate := range page {
			err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				row, scope, err := lockAutomaticAlbumPrerequisites(ctx, tx, candidate.ApplyID, candidate.Delivery)
				if err != nil || row == nil {
					return err
				}
				changed := false
				for i := range scope {
					p := scope[i].Prerequisites
					if p == nil || p.Done {
						continue
					}
					if err := recoverAutomaticAlbumTerminalPosition(ctx, tx, row, scope[i].PositionID, p, p.PositionJobID, true); err != nil {
						return err
					}
					changed = changed || p.Done
				}
				if changed {
					return finishAutomaticAlbumPositionsTx(ctx, tx, row, scope)
				}
				return nil
			})
			if err != nil {
				return fmt.Errorf("recover terminal automatic album children: %w", err)
			}
		}
		if len(page) < pageSize {
			return nil
		}
		last := page[len(page)-1]
		afterApply, afterDelivery = last.ApplyID, last.Delivery
	}
}
