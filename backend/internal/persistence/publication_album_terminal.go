package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type automaticAlbumTerminalJob struct {
	ID          int64
	Attempt     int
	AttemptedAt *time.Time
	Kind        string          `bun:"kind"`
	Queue       string          `bun:"queue"`
	State       string          `bun:"state"`
	Args        json.RawMessage `bun:"args"`
}

// Record which execution supplied the interruption outcome. A concurrent
// retry (including a new execution with the same attempt number) must roll
// back both the outcome and the ledger change.
func (job automaticAlbumTerminalJob) acknowledge(ctx context.Context, tx bun.Tx) error {
	result, err := tx.NewRaw(`UPDATE river_job SET metadata=metadata || jsonb_build_object(
		'album_interruption',jsonb_build_object('attempt',attempt,'attempted_at',attempted_at,'state',state))
		WHERE id=? AND kind=? AND queue=? AND args=?::jsonb AND state=?::river_job_state
		AND attempt=? AND attempted_at IS NOT DISTINCT FROM ?::timestamptz`,
		job.ID, job.Kind, job.Queue, string(job.Args), job.State, job.Attempt, job.AttemptedAt).Exec(ctx)
	if err != nil {
		return fmt.Errorf("acknowledge interrupted album delivery: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrPublicationAlbumDeliveryStale
	}
	return nil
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

// RecoverTerminalAutomaticAlbumPlanners settles terminal jobs and restores
// missing jobs for already admitted grants.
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
			AND NOT EXISTS (SELECT 1 FROM publication_automatic_album_position p
				WHERE p.apply_operation_id=a.apply_operation_id AND p.album_delivery=a.album_delivery AND NOT p.done)
			AND NOT EXISTS (SELECT 1 FROM river_job j WHERE j.kind=? AND j.queue=?
				AND j.args->>'apply_operation_id'=a.apply_operation_id::text AND j.args->>'delivery'=a.album_delivery::text
				AND j.state NOT IN ('completed','cancelled','discarded'))
			ORDER BY a.apply_operation_id LIMIT 128`, after, (PublicationAutoAlbumArgs{}).Kind(), PublicationAutoAlbumQueue).Scan(ctx, &page); err != nil {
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
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		row, scope, err := readAutomaticAlbumDispatchSnapshot(ctx, tx, args.ApplyOperationID, args.Delivery)
		if err != nil || row == nil {
			return err
		}
		active, allDone, failed := classifyCurrentAutomaticAlbumPositions(scope)
		if active {
			return nil
		}
		if allDone {
			return closeAutomaticAlbumPositionsChecked(ctx, tx, row, failed, automaticAlbumAllPositionsDone, nil)
		}
		// Cover delivery recovery owns this budget, even if its River job
		// has already disappeared. Do not close the album first.
		if cover := row.FirstCoverDemand; cover != nil && cover.JobID > 0 && !cover.Exhausted {
			return nil
		}
		unresolved := make([]uuid.UUID, 0, len(scope))
		for _, position := range scope {
			if lookup := position.FirstLyricsLookup; position.Prerequisites == nil && lookup != nil && lookup.JobID > 0 && !lookup.Exhausted {
				// The lyrics reconciler owns this handoff, even after pruning.
				return nil
			}
			if position.Prerequisites == nil {
				unresolved = append(unresolved, position.PositionID)
			}
		}
		proof, proofArgs := automaticAlbumDispatchGrantProof(ctx, row)
		proof += ` AND ` + automaticAlbumPlannerRecoveryOwnsGrant
		// JSON preserves the exact subset for which lyrics could own an
		// unresolved handoff, even after claiming those ledger positions.
		pending, err := json.Marshal(unresolved)
		if err != nil {
			return fmt.Errorf("encode unresolved automatic album positions: %w", err)
		}
		proofArgs = append(proofArgs, string(pending))
		var jobs []automaticAlbumTerminalJob
		if err := tx.NewRaw(`SELECT id,kind,queue,args,state,attempt,attempted_at FROM river_job WHERE kind=? AND queue=?
			AND args->>'apply_operation_id'=? AND args->>'delivery'=? ORDER BY id`,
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
		if len(jobs) == 0 {
			// The still-owned grant is the obligation, not the missing
			// delivery. Running the planner again reads current prerequisites
			// and cannot grant authority outside this confirmed scope.
			if repository.riverInserter == nil {
				return errors.New("restore automatic album planner: River inserter is unavailable")
			}
			job, err := repository.riverInserter.InsertTx(ctx, tx.Tx, args, automaticAlbumResumeInsertOpts())
			if err != nil {
				return err
			}
			if job == nil || job.Job == nil || job.Job.ID <= 0 {
				return errors.New("restore automatic album planner: missing replacement job ID")
			}
			var current bool
			queryArgs := append([]any{row.ApplyOperationID, row.Delivery}, proofArgs...)
			if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM publication_automatic_album album
				WHERE album.apply_operation_id=? AND album.album_delivery=? AND (`+proof+`)
				AND NOT EXISTS (SELECT 1 FROM publication_automatic_album_position p
					WHERE p.apply_operation_id=album.apply_operation_id AND p.album_delivery=album.album_delivery AND NOT p.done))`,
				queryArgs...).Scan(ctx, &current); err != nil {
				return fmt.Errorf("recheck recovered automatic album planner: %w", err)
			}
			if !current {
				return ErrPublicationAlbumDeliveryStale
			}
			return nil
		}
		const route = `j.kind=? AND j.queue=?
			AND j.args->>'apply_operation_id'=album.apply_operation_id::text AND j.args->>'delivery'=album.album_delivery::text`
		proof += ` AND EXISTS (SELECT 1 FROM river_job j WHERE ` + route + ` AND j.id=?
			AND j.state IN ('completed','cancelled','discarded'))
			AND NOT EXISTS (SELECT 1 FROM river_job j WHERE ` + route + ` AND j.state NOT IN ('completed','cancelled','discarded'))`
		witness := jobs[len(jobs)-1]
		for _, job := range jobs {
			if job.ID == expectedJobID {
				witness = job
				break
			}
		}
		proofArgs = append(proofArgs, args.Kind(), PublicationAutoAlbumQueue, witness.ID, args.Kind(), PublicationAutoAlbumQueue)
		if err := settleUnconsumedAutomaticAlbumPositions(ctx, tx, row, scope, automaticPositionBlocked,
			"automatic_publication_preparation_failed", true, proof, proofArgs); err != nil {
			return err
		}
		return witness.acknowledge(ctx, tx)
	})
	if errors.Is(err, ErrPublicationAlbumDeliveryStale) {
		return nil
	}
	return err
}

const automaticAlbumPlannerRecoveryOwnsGrant = `NOT EXISTS (
	SELECT 1 FROM publication_automatic_album_cover_demand cover
	WHERE cover.apply_operation_id=album.apply_operation_id AND cover.album_delivery=album.album_delivery
		AND cover.job_id IS NOT NULL AND NOT cover.exhausted)
	AND NOT EXISTS (SELECT 1 FROM publication_automatic_album_lyrics_demand lyrics
		WHERE lyrics.apply_operation_id=album.apply_operation_id AND lyrics.album_delivery=album.album_delivery
		AND jsonb_exists(?::jsonb,lyrics.position_id::text) AND lyrics.job_id IS NOT NULL AND NOT lyrics.exhausted)`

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
	return repository.recoverAutomaticAlbumTerminalPosition(ctx, args, jobID, nil)
}

// Repair owns only the exact registered position. A missing row can be
// replaced; an unrelated job with the same ID cannot authorize either write.
func (repository *SetupManagerRepository) recoverAutomaticAlbumTerminalPosition(ctx context.Context, args AutomaticAlbumPositionArgs, jobID int64, redeliver RiverInserter) error {
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var job automaticAlbumTerminalJob
		err := tx.NewRaw(`SELECT id,kind,queue,state,args,attempt,attempted_at FROM river_job WHERE id=?`, jobID).Scan(ctx, &job)
		if errors.Is(err, sql.ErrNoRows) {
			if redeliver == nil {
				return nil
			}
			result, err := redeliver.InsertTx(ctx, tx.Tx, args, nil)
			if err != nil {
				return fmt.Errorf("restore automatic album position delivery: %w", err)
			}
			if result == nil || result.Job == nil || result.Job.ID <= 0 {
				return errors.New("restore automatic album position delivery: missing replacement job ID")
			}
			const missing = `NOT EXISTS (SELECT 1 FROM river_job WHERE id=?)`
			proofArgs := []any{jobID}
			row, err := changeAutomaticAlbumPosition(ctx, tx, args, jobID, "position_job_id=?", result.Job.ID, missing, proofArgs)
			if err != nil {
				return err
			}
			return recheckAutomaticAlbumPositionAuthority(ctx, tx, row, args.PositionID, missing, proofArgs)
		}
		if err != nil {
			return fmt.Errorf("read terminal automatic album child: %w", err)
		}
		var exact AutomaticAlbumPositionArgs
		if job.Kind != args.Kind() || job.Queue != PublicationAutoAlbumQueue || !automaticAlbumTerminalState(job.State) ||
			json.Unmarshal(job.Args, &exact) != nil || exact != args {
			return nil
		}
		const terminal = `EXISTS (SELECT 1 FROM river_job WHERE id=? AND kind=? AND queue=?
			AND args->>'apply_operation_id'=? AND args->>'delivery'=? AND args->>'position_id'=?
			AND state IN ('completed','cancelled','discarded'))`
		proofArgs := []any{jobID, args.Kind(), PublicationAutoAlbumQueue, args.ApplyOperationID.String(), args.Delivery.String(), args.PositionID.String()}
		row, err := changeAutomaticAlbumPosition(ctx, tx, args, jobID, "done=true,failed=?", true, terminal, proofArgs)
		if err != nil {
			return err
		}
		if err := recordAutomaticPositionOutcome(ctx, tx, row, args.PositionID, automaticPositionBlocked, "automatic_publication_delivery_interrupted", nil); err != nil {
			return err
		}
		if err := job.acknowledge(ctx, tx); err != nil {
			return err
		}
		return recheckAutomaticAlbumPositionAuthority(ctx, tx, row, args.PositionID, terminal, proofArgs)
	})
	if err != nil && !errors.Is(err, ErrPublicationAlbumDeliveryStale) {
		return err
	}
	return repository.finishCurrentAutomaticAlbumPositions(ctx, args.ApplyOperationID, args.Delivery)
}

// RecoverTerminalAutomaticAlbumChildren closes the LISTEN reconnect gap once.
// Each page contains only grants with an unacknowledged missing or terminal
// child; every candidate is re-proved by its conditional ledger write.
func (repository *SetupManagerRepository) RecoverTerminalAutomaticAlbumChildren(ctx context.Context) error {
	if repository == nil || repository.db == nil {
		return errors.New("recover terminal automatic album children: invalid input")
	}
	const pageSize = 100
	var afterApply, afterPosition uuid.UUID
	for {
		var page []struct {
			ApplyID    uuid.UUID `bun:"apply_operation_id"`
			Delivery   uuid.UUID `bun:"album_delivery"`
			PositionID uuid.UUID `bun:"position_id"`
			JobID      int64     `bun:"position_job_id"`
		}
		err := repository.db.NewRaw(`SELECT p.apply_operation_id,p.album_delivery,p.position_id,p.position_job_id
			FROM publication_automatic_album_position p
			JOIN publication_automatic_album a USING (apply_operation_id,album_delivery)
			LEFT JOIN river_job j ON j.id=p.position_job_id
			WHERE (p.apply_operation_id,p.position_id) > (?,?) AND NOT p.done
			AND (j.id IS NULL OR (j.kind=? AND j.queue=?
				AND j.state IN ('completed','cancelled','discarded')
				AND j.args->>'apply_operation_id'=p.apply_operation_id::text
				AND j.args->>'delivery'=p.album_delivery::text
				AND j.args->>'position_id'=p.position_id::text))
			ORDER BY p.apply_operation_id,p.position_id LIMIT ?`,
			afterApply, afterPosition,
			(AutomaticAlbumPositionArgs{}).Kind(), PublicationAutoAlbumQueue, pageSize).Scan(ctx, &page)
		if err != nil {
			return fmt.Errorf("find terminal automatic album children: %w", err)
		}
		for _, candidate := range page {
			err := repository.recoverAutomaticAlbumTerminalPosition(ctx, AutomaticAlbumPositionArgs{
				ApplyOperationID: candidate.ApplyID, Delivery: candidate.Delivery, PositionID: candidate.PositionID,
			}, candidate.JobID, repository.riverInserter)
			if err != nil {
				return fmt.Errorf("recover terminal automatic album children: %w", err)
			}
		}
		if len(page) < pageSize {
			return nil
		}
		last := page[len(page)-1]
		afterApply, afterPosition = last.ApplyID, last.PositionID
	}
}
