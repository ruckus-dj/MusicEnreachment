//go:build integration

package persistence

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestPublicationPositionWaitWakesOnReleasePostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	repo := NewSetupManagerRepository(db)
	req := seedCurrentAutomaticAlbumDispatch(t, ctx, db)
	args, execution := seedPublicationPositionWait(t, ctx, db, req, 0)
	_, siblingExecution := seedPublicationPositionWait(t, ctx, db, req, 1)
	owner := uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO operation(id,kind,state,stage,input_snapshot)
			VALUES (?,'publish_track_v1','queued','queued',
				jsonb_build_object('version',1,'position_id',?::text,'output_epoch',?::text,'intent_kind','audio'))`,
			owner, args.PositionID, req.OutputEpoch); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO track_publication_attempt
			(operation_id,position_id,epoch,candidate_generation,intent_kind,phase,frozen_inputs,namespace_manifest)
			VALUES (?,?,?,?,'audio','queued','{}','{}')`, owner, args.PositionID, req.OutputEpoch, uuid.New())
		return err
	}); err != nil {
		t.Fatal(err)
	}

	future := time.Now().Add(time.Minute).UTC().Truncate(time.Microsecond)
	for _, execution := range []AutomaticAlbumJobExecution{execution, siblingExecution} {
		commitPositionSnooze(t, ctx, db, execution.ID, future)
	}
	if err := repo.WakePublicationPositionWaits(ctx, req.OutputEpoch, args.PositionID); err != nil {
		t.Fatal(err)
	}
	assertPositionWaitScheduled(t, ctx, db, execution.ID, future)
	assertPositionWaitScheduled(t, ctx, db, siblingExecution.ID, future)

	execPositionWaitSQL(t, ctx, db, `DELETE FROM track_publication_attempt WHERE operation_id=?`, owner)
	if err := repo.WakePublicationPositionWaits(ctx, uuid.New(), args.PositionID); err != nil {
		t.Fatal(err)
	}
	if err := repo.WakePublicationPositionWaits(ctx, req.OutputEpoch, uuid.New()); err != nil {
		t.Fatal(err)
	}
	assertPositionWaitScheduled(t, ctx, db, execution.ID, future)
	if err := repo.WakePublicationPositionWaits(ctx, req.OutputEpoch, args.PositionID); err != nil {
		t.Fatal(err)
	}
	assertPositionWaitScheduled(t, ctx, db, execution.ID, time.Time{})
	assertPositionWaitScheduled(t, ctx, db, siblingExecution.ID, future)

	// If neither event for the sibling was received, a fresh process can
	// recover it from the committed wait without in-memory state.
	restarted := NewSetupManagerRepository(db)
	if err := restarted.CatchUpPublicationPositionWaits(ctx); err != nil {
		t.Fatal(err)
	}
	assertPositionWaitScheduled(t, ctx, db, siblingExecution.ID, time.Time{})
}

func TestPublicationPositionWaitReleaseBeforeSnoozePostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	repo := NewSetupManagerRepository(db)
	req := seedCurrentAutomaticAlbumDispatch(t, ctx, db)
	args, execution := seedPublicationPositionWait(t, ctx, db, req, 0)
	if err := repo.WakePublicationPositionWaits(ctx, req.OutputEpoch, args.PositionID); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Minute).UTC().Truncate(time.Microsecond)
	commitPositionSnooze(t, ctx, db, execution.ID, future)
	assertPositionWaitScheduled(t, ctx, db, execution.ID, future)
	if err := repo.WakePublicationPositionWaitForJob(ctx, execution.ID); err != nil {
		t.Fatal(err)
	}
	assertPositionWaitScheduled(t, ctx, db, execution.ID, time.Time{})
}

func TestPublicationPositionWaitRejectsIneligibleExecutionsPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	repo := NewSetupManagerRepository(db)
	for _, tc := range []struct {
		name  string
		query string
	}{
		{"cancelled", `UPDATE river_job SET state='cancelled',finalized_at=now() WHERE id=?`},
		{"retryable", `UPDATE river_job SET state='retryable' WHERE id=?`},
		{"no wait snooze", `UPDATE river_job SET metadata=metadata-'publication_position_wait' WHERE id=?`},
		{"different attempt timestamp", `UPDATE river_job SET attempted_at=attempted_at+interval '1 second' WHERE id=?`},
		{"revoked delivery", `UPDATE publication_automatic_album SET album_delivery=gen_random_uuid()
			WHERE apply_operation_id=(SELECT apply_operation_id FROM publication_automatic_album_position WHERE position_job_id=?)`},
		{"completed position", `UPDATE publication_automatic_album_position SET done=true WHERE position_job_id=?`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := seedCurrentAutomaticAlbumDispatch(t, ctx, db)
			_, execution := seedPublicationPositionWait(t, ctx, db, req, 0)
			future := time.Now().Add(time.Minute).UTC().Truncate(time.Microsecond)
			commitPositionSnooze(t, ctx, db, execution.ID, future)
			execPositionWaitSQL(t, ctx, db, tc.query, execution.ID)
			if err := repo.WakePublicationPositionWaitForJob(ctx, execution.ID); err != nil {
				t.Fatal(err)
			}
			var scheduledAt time.Time
			if err := db.NewRaw(`SELECT scheduled_at FROM river_job WHERE id=?`, execution.ID).Scan(ctx, &scheduledAt); err != nil || !scheduledAt.Equal(future) {
				t.Fatalf("ineligible job moved: scheduled_at=%v, error=%v", scheduledAt, err)
			}
		})
	}
}

func seedPublicationPositionWait(t *testing.T, ctx context.Context, db *bun.DB, req PublicationAutoAlbumRequest, index int) (AutomaticAlbumPositionArgs, AutomaticAlbumJobExecution) {
	t.Helper()
	args := AutomaticAlbumPositionArgs{ApplyOperationID: req.ApplyOperationID, Delivery: req.Delivery, PositionID: req.Scope[index].PositionID}
	execution := seedRunningAutomaticAlbumDispatchJob(t, ctx, db, args)
	execPositionWaitSQL(t, ctx, db, `INSERT INTO publication_automatic_album_position
		(apply_operation_id,album_delivery,position_id,position_job_id) VALUES (?,?,?,?)`,
		args.ApplyOperationID, args.Delivery, args.PositionID, execution.ID)
	return args, execution
}

func commitPositionSnooze(t *testing.T, ctx context.Context, db *bun.DB, jobID int64, future time.Time) {
	t.Helper()
	// Mirror River's committed snooze transition without running a scheduler.
	execPositionWaitSQL(t, ctx, db, `UPDATE river_job SET state='scheduled',attempt=attempt-1,scheduled_at=?,
		metadata=metadata||jsonb_build_object('snoozes',1,
			'publication_position_wait',(extract(epoch FROM attempted_at)*1000000)::bigint) WHERE id=?`, future, jobID)
}

func execPositionWaitSQL(t *testing.T, ctx context.Context, db *bun.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(ctx, query, args...); err != nil {
		t.Fatal(err)
	}
}

func assertPositionWaitScheduled(t *testing.T, ctx context.Context, db *bun.DB, jobID int64, future time.Time) {
	t.Helper()
	var state string
	var attempt int
	var due, marked bool
	var scheduledAt time.Time
	err := db.NewRaw(`SELECT state,attempt,scheduled_at,scheduled_at<=statement_timestamp(),
		jsonb_exists(metadata,'publication_position_wait') FROM river_job WHERE id=?`, jobID).
		Scan(ctx, &state, &attempt, &scheduledAt, &due, &marked)
	wantDue := future.IsZero()
	if err != nil || state != "scheduled" || attempt != 0 || due != wantDue || marked == wantDue || (!wantDue && !scheduledAt.Equal(future)) {
		t.Fatalf("job %d: state=%s attempt=%d due=%t marked=%t scheduled_at=%v, want due=%t or scheduled_at=%v; error=%v",
			jobID, state, attempt, due, marked, scheduledAt, wantDue, future, err)
	}
}
