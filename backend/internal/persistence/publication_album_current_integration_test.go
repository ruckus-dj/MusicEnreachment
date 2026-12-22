//go:build integration

package persistence

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestCurrentAutomaticAlbumDispatchRollsBackOnRevokedAuthorityPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	for _, name := range []string{"grant delivery", "planner execution"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			request := seedCurrentAutomaticAlbumDispatch(t, ctx, db)
			planner := PublicationAutoAlbumArgs{ApplyOperationID: request.ApplyOperationID, Delivery: request.Delivery}
			execution := seedRunningAutomaticAlbumDispatchJob(t, ctx, db, planner)
			dispatchCtx, _ := automaticAlbumDiagnosticContext(ctx, execution)

			inserter := &pausedAutomaticAlbumDispatchInserter{entered: make(chan struct{}), resume: make(chan struct{})}
			result := make(chan error, 1)
			repo := NewSetupManagerRepository(db)
			go func() {
				dispatched, err := repo.DispatchCurrentAutomaticAlbum(dispatchCtx, request, []uuid.UUID{request.Scope[0].PositionID}, inserter)
				if dispatched {
					err = errors.New("dispatch reported success after authority changed")
				}
				result <- err
			}()
			waitForPausedAutomaticAlbumDispatch(t, ctx, inserter, result)

			changeCtx, stop := context.WithTimeout(ctx, 3*time.Second)
			defer stop()
			if name == "grant delivery" {
				if _, err := db.ExecContext(changeCtx, `UPDATE publication_automatic_album SET album_delivery=? WHERE apply_operation_id=?`,
					uuid.New(), request.ApplyOperationID); err != nil {
					t.Fatalf("dispatch held the grant before its position write: %v", err)
				}
			} else if _, err := db.ExecContext(changeCtx, `UPDATE river_job SET attempted_at=attempted_at+interval '1 second' WHERE id=?`,
				execution.ID); err != nil {
				t.Fatalf("dispatch held the planner job: %v", err)
			}
			close(inserter.resume)
			if err := <-result; !errors.Is(err, ErrPublicationAlbumDeliveryStale) {
				t.Fatalf("dispatch did not reject stale authority: %v", err)
			}
			var clean bool
			if err := db.NewRaw(`SELECT
				NOT EXISTS (SELECT 1 FROM publication_automatic_album_position WHERE apply_operation_id=?)
				AND NOT EXISTS (SELECT 1 FROM automatic_publication_outcome WHERE apply_operation_id=?)
				AND (SELECT count(*) FROM river_job WHERE args->>'apply_operation_id'=?)=1`,
				request.ApplyOperationID, request.ApplyOperationID, request.ApplyOperationID.String()).Scan(ctx, &clean); err != nil || !clean {
				t.Fatalf("failed dispatch committed child ownership, outcome or job: %t, %v", clean, err)
			}
		})
	}
	for _, equivalent := range []bool{true, false} {
		name := "equivalent concurrent dispatch"
		if !equivalent {
			name = "different concurrent dispatch"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			request := seedCurrentAutomaticAlbumDispatch(t, ctx, db)
			repo := NewSetupManagerRepository(db)
			loser := &pausedAutomaticAlbumDispatchInserter{entered: make(chan struct{}), resume: make(chan struct{})}
			result := make(chan error, 1)
			go func() {
				dispatched, err := repo.DispatchCurrentAutomaticAlbum(ctx, request, []uuid.UUID{request.Scope[0].PositionID}, loser)
				if dispatched != equivalent {
					err = errors.New("unexpected disposition of a concurrent dispatch")
				}
				result <- err
			}()
			waitForPausedAutomaticAlbumDispatch(t, ctx, loser, result)

			winner := &pausedAutomaticAlbumDispatchInserter{entered: make(chan struct{}), resume: make(chan struct{})}
			close(winner.resume)
			selected := request.Scope[0].PositionID
			if !equivalent {
				selected = request.Scope[1].PositionID
			}
			if dispatched, err := repo.DispatchCurrentAutomaticAlbum(ctx, request, []uuid.UUID{selected}, winner); err != nil || !dispatched {
				t.Fatalf("concurrent winner did not dispatch: %t, %v", dispatched, err)
			}
			close(loser.resume)
			err := <-result
			if equivalent && err != nil || !equivalent && AutomaticAlbumDispatchConflictReason(err) != "position_dispatch_registration_lost" {
				t.Fatalf("dispatch loser = %v", err)
			}
			var clean bool
			if err := db.NewRaw(`SELECT count(*)=2 AND count(*) FILTER (WHERE position_job_id IS NOT NULL AND position_id=?)=1
				AND (SELECT count(*) FROM river_job WHERE args->>'apply_operation_id'=?)=1
				FROM publication_automatic_album_position WHERE apply_operation_id=?`,
				selected, request.ApplyOperationID.String(), request.ApplyOperationID).Scan(ctx, &clean); err != nil || !clean {
				t.Fatalf("losing dispatcher committed a job or changed ownership: %t, %v", clean, err)
			}
		})
	}
}

func TestCurrentAutomaticAlbumRedispatchRollsBackOnReplacedExecutionPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	request := seedCurrentAutomaticAlbumDispatch(t, ctx, db)
	args := AutomaticAlbumPositionArgs{ApplyOperationID: request.ApplyOperationID, Delivery: request.Delivery, PositionID: request.Scope[0].PositionID}
	execution := seedRunningAutomaticAlbumDispatchJob(t, ctx, db, args)
	if _, err := db.ExecContext(ctx, `INSERT INTO publication_automatic_album_position
		(apply_operation_id,album_delivery,position_id,position_job_id) VALUES (?,?,?,?)`,
		args.ApplyOperationID, args.Delivery, args.PositionID, execution.ID); err != nil {
		t.Fatal(err)
	}

	inserter := &pausedAutomaticAlbumDispatchInserter{entered: make(chan struct{}), resume: make(chan struct{})}
	result := make(chan error, 1)
	repo := NewSetupManagerRepository(db)
	go func() { result <- repo.RedispatchCurrentAutomaticAlbumPosition(ctx, args, execution, inserter) }()
	waitForPausedAutomaticAlbumDispatch(t, ctx, inserter, result)

	changeCtx, stop := context.WithTimeout(ctx, 3*time.Second)
	defer stop()
	if err := db.NewRaw(`UPDATE river_job SET attempt=attempt+1,attempted_at=attempted_at+interval '1 second'
		WHERE id=? RETURNING attempt,attempted_at`, execution.ID).Scan(changeCtx, &execution.Attempt, &execution.AttemptedAt); err != nil {
		t.Fatalf("redispatch held the executing River job: %v", err)
	}
	close(inserter.resume)
	if err := <-result; err != nil {
		t.Fatalf("stale redispatch should be a no-op: %v", err)
	}
	if ready, err := repo.ReadAutomaticAlbumReadyPosition(ctx, args, execution); err != nil || ready == nil {
		t.Fatalf("redispatch did not roll back grant and child changes: %v, %v", ready, err)
	}
	var jobs int
	if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE args->>'apply_operation_id'=?`,
		args.ApplyOperationID.String()).Scan(ctx, &jobs); err != nil || jobs != 1 {
		t.Fatalf("redispatch did not roll back its new River job: %d, %v", jobs, err)
	}
}

func seedCurrentAutomaticAlbumDispatch(t *testing.T, ctx context.Context, db *bun.DB) PublicationAutoAlbumRequest {
	t.Helper()
	releaseID, positions, epoch := seedPublicationNamespaceConcurrency(t, ctx, db)
	row := automaticAlbumPrerequisiteRow{ApplyOperationID: uuid.New(), ReleaseID: releaseID, OutputEpoch: epoch, Delivery: uuid.New()}
	request := PublicationAutoAlbumRequest{ApplyOperationID: row.ApplyOperationID, ReleaseID: releaseID, OutputEpoch: epoch, Delivery: row.Delivery,
		Scope: []PublicationAutoAlbumPosition{{PositionID: positions[0]}, {PositionID: positions[1]}}}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := seedAutomaticAlbumDiagnosticGrant(ctx, tx, row, request.Scope); err != nil {
			return err
		}
		return tx.NewRaw(`SELECT local_layout FROM publication_automatic_album WHERE apply_operation_id=?`, row.ApplyOperationID).
			Scan(ctx, &row)
	}); err != nil {
		t.Fatal(err)
	}
	request.LocalLayout = row.LocalLayout
	return request
}

func seedRunningAutomaticAlbumDispatchJob(t *testing.T, ctx context.Context, db *bun.DB, args river.JobArgs) AutomaticAlbumJobExecution {
	t.Helper()
	var execution AutomaticAlbumJobExecution
	if err := db.NewRaw(`INSERT INTO river_job(kind,queue,args,state,attempt,attempted_at)
		VALUES (?,?,?::jsonb,'running',1,clock_timestamp()) RETURNING id,attempt,attempted_at`,
		args.Kind(), PublicationAutoAlbumQueue, string(mustJSON(args))).Scan(ctx, &execution.ID, &execution.Attempt, &execution.AttemptedAt); err != nil {
		t.Fatal(err)
	}
	return execution
}

type pausedAutomaticAlbumDispatchInserter struct {
	entered chan struct{}
	resume  chan struct{}
}

func (client *pausedAutomaticAlbumDispatchInserter) InsertTx(ctx context.Context, tx *sql.Tx, args river.JobArgs, _ *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	var id int64
	if err := tx.QueryRowContext(ctx, `INSERT INTO river_job(kind,queue,args,state) VALUES ($1,$2,$3::jsonb,'available') RETURNING id`,
		args.Kind(), PublicationAutoAlbumQueue, string(mustJSON(args))).Scan(&id); err != nil {
		return nil, err
	}
	close(client.entered)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-client.resume:
		return &rivertype.JobInsertResult{Job: &rivertype.JobRow{ID: id}}, nil
	}
}

func waitForPausedAutomaticAlbumDispatch(t *testing.T, ctx context.Context, inserter *pausedAutomaticAlbumDispatchInserter, result <-chan error) {
	t.Helper()
	select {
	case <-inserter.entered:
	case err := <-result:
		t.Fatalf("dispatch ended before the pause: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
