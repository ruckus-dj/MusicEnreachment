//go:build integration

package persistence

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

// openPublicationRetryRiver returns an insert-only client backed by the real
// river_job table, so retry admission is proven against actual River inserts.
func openPublicationRetryRiver(t *testing.T, ctx context.Context, database *bun.DB) *river.Client[*sql.Tx] {
	t.Helper()
	initializeRiver(t, ctx, database)
	client, err := river.NewClient(riverdatabasesql.New(database.DB), &river.Config{})
	if err != nil {
		t.Fatalf("create publish retry River client: %v", err)
	}
	return client
}

func TestRetryFailedPublicationRollsBackRiverRearm(t *testing.T) {
	t.Parallel()
	f := newPublicationExecutionFixture(t)
	pubSourceProtectionHoldWithFixture(t, f)
	ctx := context.Background()
	repository := NewSetupManagerRepository(f.db)
	if _, err := f.db.NewRaw(`UPDATE river_job SET state='cancelled',finalized_at=now(),queue=?,args=jsonb_build_object('operation_id',?::text) WHERE id=?`, publication.PreparationQueue, f.guard.OperationID.String(), f.guard.RiverJobID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.NewRaw(`UPDATE operation SET state='failed',stage='failed',safe_error='fixture failure',finished_at=now() WHERE id=?`, f.guard.OperationID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `CREATE FUNCTION reject_retry_hold_transfer() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'injected post-rearm failure'; END; $$;
		CREATE TRIGGER reject_retry_hold_transfer BEFORE INSERT ON publication_source_hold
		FOR EACH ROW EXECUTE FUNCTION reject_retry_hold_transfer()`); err != nil {
		t.Fatal(err)
	}
	client := openPublicationRetryRiver(t, ctx, f.db)
	_, err := repository.RetryPublicationOperationAndEnqueue(ctx, f.guard.OperationID, client)
	if err == nil || !strings.Contains(err.Error(), "injected post-rearm failure") {
		t.Fatalf("retry error = %v, want failed hold transfer after River rearm", err)
	}
	job, err := client.JobGet(ctx, f.guard.RiverJobID)
	if err != nil || string(job.State) != "cancelled" {
		t.Fatalf("rollback did not restore terminal River state: %+v, %v", job, err)
	}
	var state string
	var attempt int
	if err := f.db.NewRaw(`SELECT state,attempt FROM operation WHERE id=?`, f.guard.OperationID).Scan(ctx, &state, &attempt); err != nil {
		t.Fatal(err)
	}
	var newJobs int
	if err := f.db.NewRaw(`SELECT count(*) FROM river_job WHERE kind IN ('publish_track_v1','prepare_publication_assets_v1') AND args->>'operation_id'=?::text`,
		f.guard.OperationID.String()).Scan(ctx, &newJobs); err != nil {
		t.Fatal(err)
	}
	if state != "failed" || attempt != f.guard.ApplicationAttempt || newJobs != 1 {
		t.Fatalf("failed enqueue transaction left operation:%s attempt:%d new jobs:%d", state, attempt, newJobs)
	}
	var retained PublicationSourceHold
	if err := f.db.NewSelect().Model(&retained).Where("operation_id=?", f.guard.OperationID).Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if retained.ApplicationAttempt != f.guard.ApplicationAttempt || retained.RiverJobID != f.guard.RiverJobID {
		t.Fatalf("failed retry lost source protection: %+v", retained)
	}
}

func TestPublicationRetryRiverCASRejectsChangedTerminalExecution(t *testing.T) {
	t.Parallel()
	db := openPublicationExecutionDB(t)
	for _, change := range []struct {
		name string
		set  string
	}{
		{"attempt", "attempt=attempt+1"},
		{"attempted at", "attempted_at=attempted_at+interval '1 second'"},
		{"kind", "kind='prepare_publication_assets_v1'"},
		{"args", "args='{}'::jsonb"},
		{"queue", "queue='another_queue'"},
		{"terminal state", "state='discarded'"},
	} {
		t.Run(change.name, func(t *testing.T) {
			ctx := t.Context()
			f := newPublicationExecutionFixtureWithDatabase(t, db, uuid.NewString())
			if _, err := f.db.ExecContext(ctx, `UPDATE river_job SET state='cancelled',attempted_at=now(),finalized_at=now()
				WHERE id=?`, f.guard.RiverJobID); err != nil {
				t.Fatal(err)
			}
			err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				job, err := readPublicationRetryJob(ctx, tx, f.guard.OperationID, f.guard.RiverJobID)
				if err != nil {
					return err
				}
				if !job.terminal() || !job.ArgsMatch || job.AttemptedAt == nil {
					return errors.New("fixture did not capture an exact terminal River execution")
				}
				if _, err := f.db.ExecContext(ctx, `UPDATE river_job SET `+change.set+` WHERE id=?`, job.ID); err != nil {
					return err
				}
				return job.rearm(ctx, tx, f.guard.OperationID)
			})
			if !errors.Is(err, ErrPublicationAdmissionConflict) {
				t.Fatalf("rearming changed terminal delivery = %v, want conflict", err)
			}
			var state string
			if err := f.db.NewRaw(`SELECT state FROM river_job WHERE id=?`, f.guard.RiverJobID).Scan(ctx, &state); err != nil || state == "available" {
				t.Fatalf("changed terminal job was rearmed: %q, %v", state, err)
			}
		})
	}
}

func TestConcurrentRetryFailedPublicationHasOneWinner(t *testing.T) {
	t.Parallel()
	f := newPublicationExecutionFixture(t)
	ctx := context.Background()
	repository := NewSetupManagerRepository(f.db)
	if _, err := f.db.NewRaw(`UPDATE river_job SET state='cancelled',finalized_at=now(),queue=?,args=jsonb_build_object('operation_id',?::text) WHERE id=?`, publication.PreparationQueue, f.guard.OperationID.String(), f.guard.RiverJobID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.NewRaw(`UPDATE operation SET state='failed',stage='failed',safe_error='fixture failure',finished_at=now() WHERE id=?`, f.guard.OperationID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	client := openPublicationRetryRiver(t, ctx, f.db)
	start := make(chan struct{})
	var wait sync.WaitGroup
	wait.Add(2)
	results := make(chan error, 2)
	for range 2 {
		go func() {
			defer wait.Done()
			<-start
			_, err := repository.RetryPublicationOperationAndEnqueue(ctx, f.guard.OperationID, client)
			results <- err
		}()
	}
	close(start)
	wait.Wait()
	close(results)
	succeeded, failed := 0, 0
	for err := range results {
		if err == nil {
			succeeded++
		} else {
			failed++
		}
	}
	var enqueued int
	if err := f.db.NewRaw(`SELECT count(*) FROM river_job WHERE kind IN ('publish_track_v1','prepare_publication_assets_v1') AND args->>'operation_id'=?::text`,
		f.guard.OperationID.String()).Scan(ctx, &enqueued); err != nil {
		t.Fatal(err)
	}
	if succeeded != 1 || failed != 1 || enqueued != 1 {
		t.Fatalf("concurrent retry outcomes = successes:%d failures:%d jobs:%d", succeeded, failed, enqueued)
	}
	retried, err := repository.GetOperation(ctx, f.guard.OperationID)
	if err != nil || retried.RiverJobID == nil {
		t.Fatalf("read retry operation = %+v, %v", retried, err)
	}
	job, err := client.JobGet(ctx, *retried.RiverJobID)
	if err != nil || job.ID != f.guard.RiverJobID || job.Kind != (publication.TrackArgs{}).Kind() || job.Queue != publication.PreparationQueue {
		t.Fatalf("retry River job = %+v, %v; want original track on preparation queue", job, err)
	}
}

func TestPublicationRetryDoesNotWaitForPositionMetadataWriter(t *testing.T) {
	t.Parallel()
	f := newPublicationExecutionFixture(t)
	ctx := t.Context()
	if _, err := f.db.ExecContext(ctx, `UPDATE river_job SET state='cancelled',finalized_at=now(),queue=? WHERE id=?`,
		publication.PreparationQueue, f.guard.RiverJobID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE operation SET state='failed',stage='failed',safe_error='fixture failure',finished_at=now() WHERE id=?`,
		f.guard.OperationID); err != nil {
		t.Fatal(err)
	}
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `UPDATE release_track SET metadata_revision=metadata_revision+1 WHERE id=?`,
		f.guard.ExpectedPositionID); err != nil {
		t.Fatal(err)
	}
	client := openPublicationRetryRiver(t, ctx, f.db)
	retryCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	got, err := NewSetupManagerRepository(f.db).RetryPublicationOperationAndEnqueue(retryCtx, f.guard.OperationID, client)
	if err != nil || got == nil || got.State != "queued" || got.Attempt != f.guard.ApplicationAttempt+1 {
		t.Fatalf("retry while position metadata changes = %+v, %v", got, err)
	}
}

func TestPublicationRetryRegisteredDeliveryShapes(t *testing.T) {
	t.Parallel()
	db := openPublicationExecutionDB(t)
	for _, tc := range []struct {
		name, kind, queue, args string
		lyrics                  bool
		wantErr, handoff        bool
	}{
		{name: "track preparation", kind: "publish_track_v1", queue: publication.PreparationQueue, args: "valid", lyrics: true},
		{name: "asset preparation", kind: "prepare_publication_assets_v1", queue: publication.AssetsQueue, args: "valid"},
		{name: "committed assets handoff", kind: "prepare_publication_assets_v1", queue: publication.AssetsQueue, args: "valid", lyrics: true, handoff: true},
		{name: "wrong queue", kind: "prepare_publication_assets_v1", queue: publication.Queue, args: "valid", wantErr: true},
		{name: "wrong kind", kind: "other", queue: publication.PreparationQueue, args: "valid", wantErr: true},
		{name: "wrong args", kind: "publish_track_v1", queue: publication.PreparationQueue, args: "invalid", lyrics: true, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPublicationExecutionFixtureWithDatabase(t, db, uuid.NewString())
			ctx := context.Background()
			argsID := f.guard.OperationID.String()
			if tc.args != "valid" {
				argsID = "00000000-0000-0000-0000-000000000000"
			}
			if _, err := f.db.NewRaw(`UPDATE river_job SET state='cancelled',finalized_at=now(),kind=?,queue=?,args=jsonb_build_object('operation_id',?::text) WHERE id=?`,
				tc.kind, tc.queue, argsID, f.guard.RiverJobID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			if !tc.lyrics {
				if _, err := f.db.NewRaw(`UPDATE track_publication_attempt SET prepared_lyrics=NULL WHERE operation_id=?`, f.guard.OperationID).Exec(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := f.db.NewRaw(`UPDATE operation SET state='failed',stage='failed',safe_error='fixture failure',finished_at=now() WHERE id=?`, f.guard.OperationID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			client := openPublicationRetryRiver(t, ctx, f.db)
			got, err := NewSetupManagerRepository(f.db).RetryPublicationOperationAndEnqueue(ctx, f.guard.OperationID, client)
			if tc.wantErr {
				if err == nil {
					t.Fatal("invalid delivery was accepted")
				}
				got, err = NewSetupManagerRepository(f.db).GetOperation(ctx, f.guard.OperationID)
				if err != nil || got.State != "failed" || got.Attempt != f.guard.ApplicationAttempt {
					t.Fatalf("rejected retry changed operation: %+v, %v", got, err)
				}
				return
			}
			if err != nil || got.RiverJobID == nil || got.Attempt != f.guard.ApplicationAttempt+1 {
				t.Fatalf("retry = %+v, %v", got, err)
			}
			if (*got.RiverJobID != f.guard.RiverJobID) != tc.handoff {
				t.Fatalf("unexpected River identity: old %d new %d", f.guard.RiverJobID, *got.RiverJobID)
			}
			job, err := client.JobGet(ctx, *got.RiverJobID)
			wantKind, wantQueue := tc.kind, tc.queue
			if tc.handoff {
				wantKind, wantQueue = (publication.TrackArgs{}).Kind(), publication.PreparationQueue
			}
			if err != nil || job.Kind != wantKind || job.Queue != wantQueue || string(job.State) != "available" {
				t.Fatalf("retry job = %+v, %v", job, err)
			}
		})
	}
}
