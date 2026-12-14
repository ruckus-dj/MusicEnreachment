//go:build integration

package jobs

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river/riverdriver"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestRiverTerminalListenerCommittedAndReconnect(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	driver := testRiverChangeDriver(db.DB)
	config, err := pgx.ParseConfig(testpostgres.URL(t, db))
	if err != nil {
		t.Fatal(err)
	}
	caught := make(chan []int64, 4)
	recovered := make(chan int64, 4)
	fail := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunRiverTerminalListener(ctx, config, func(_ context.Context, id int64) error {
			recovered <- id
			select {
			case <-fail:
				return errors.New("injected recovery failure")
			default:
				return nil
			}
		}, func(ctx context.Context) error {
			rows, err := db.DB.QueryContext(ctx, `SELECT id FROM river_job WHERE kind='scan_source_v1' AND state IN ('completed','cancelled','discarded') ORDER BY id`)
			if err != nil {
				return err
			}
			defer func() { _ = rows.Close() }()
			var ids []int64
			for rows.Next() {
				var id int64
				if err := rows.Scan(&id); err != nil {
					return err
				}
				ids = append(ids, id)
			}
			if err := rows.Err(); err != nil {
				return err
			}
			caught <- ids
			return nil
		}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()
	defer func() { cancel(); <-done }()
	waitCatchUp := func() []int64 {
		t.Helper()
		select {
		case ids := <-caught:
			return ids
		case <-ctx.Done():
			t.Fatal("timed out waiting for catch-up")
			return nil
		}
	}
	waitID := func(want int64) {
		t.Helper()
		select {
		case got := <-recovered:
			if got != want {
				t.Fatalf("recovered %d, want %d", got, want)
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for recovery")
		}
	}
	noWake := func() {
		t.Helper()
		select {
		case id := <-recovered:
			t.Fatalf("unexpected recovery for %d", id)
		case <-time.After(150 * time.Millisecond):
		}
	}
	waitCatchUp()
	insert := func(kind string) int64 {
		t.Helper()
		var id int64
		if err := db.DB.QueryRowContext(ctx, `INSERT INTO river_job(kind,args,state,queue,attempt)
			VALUES($1,'{}'::jsonb,'available','source_analysis',0) RETURNING id`, kind).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	id := insert("scan_source_v1")
	other := insert("other_v1")
	if _, err := db.DB.ExecContext(ctx, `UPDATE river_job SET state='retryable' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	settleTestRiverJob(t, ctx, db.DB, other, rivertype.JobStateCompleted)
	noWake()
	tx, err := db.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	settleTestRiverJobTx(t, ctx, driver, tx, id, rivertype.JobStateCompleted)
	noWake()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	waitID(id)

	for _, terminal := range []rivertype.JobState{rivertype.JobStateCancelled, rivertype.JobStateDiscarded} {
		id := insert((persistence.AutomaticAlbumFirstCoverArgs{}).Kind())
		settleTestRiverJob(t, ctx, db.DB, id, terminal)
		waitID(id)
	}
	for _, kind := range []string{PublicationSourceCleanupJobKind, PublicationSourceCleanupRetryJobKind} {
		for _, terminal := range []rivertype.JobState{rivertype.JobStateCompleted, rivertype.JobStateCancelled, rivertype.JobStateDiscarded} {
			id := insert(kind)
			settleTestRiverJob(t, ctx, db.DB, id, terminal)
			waitID(id)
		}
	}
	for _, terminal := range []rivertype.JobState{rivertype.JobStateDiscarded, rivertype.JobStateCompleted} {
		id := insert(persistence.SourceAnalysisRootWakeJobKind)
		settleTestRiverJob(t, ctx, db.DB, id, terminal)
		if terminal == rivertype.JobStateDiscarded {
			waitID(id)
		} else {
			noWake()
		}
	}

	// A lost delivery, unlike the pruning of an already terminal one,
	// must wake the listener even without a River row to inspect.
	for _, kind := range []string{
		"scan_source_v1",
		persistence.SourceAnalysisJobKind,
		persistence.SourceAnalysisRootWakeJobKind,
		persistence.MusicBrainzTTLBackgroundJobKind,
		(persistence.MusicBrainzArtistCardArgs{}).Kind(),
		(persistence.CurrentFallbackCalculationJobArgs{}).Kind(),
		persistence.MatchingLocalRecheckDueJobKind,
		persistence.MatchingLocalRecheckFetchJobKind,
		persistence.MatchingLocalRecheckSettlementJobKind,
		persistence.MatchingRecheckMovedFinalizeJobKind,
		(persistence.PublicationAutoAlbumArgs{}).Kind(),
		(persistence.AutomaticAlbumPositionArgs{}).Kind(),
		"publish_track_v1",
		PublicationSourceCleanupJobKind,
		PublicationSourceCleanupRetryJobKind,
	} {
		id := insert(kind)
		if _, err := driver.GetExecutor().JobDelete(ctx, &riverdriver.JobDeleteParams{ID: id}); err != nil {
			t.Fatal(err)
		}
		waitID(id)
	}
	if _, err := driver.GetExecutor().JobDelete(ctx, &riverdriver.JobDeleteParams{ID: id}); err != nil {
		t.Fatal(err)
	}
	noWake()

	// A failed individual handler forces reconnect and a catch-up. Commit a
	// second job in the retry interval, when no listener is subscribed.
	failed := insert("scan_source_v1")
	fail <- struct{}{}
	settleTestRiverJob(t, ctx, db.DB, failed, rivertype.JobStateDiscarded)
	waitID(failed)
	duringGap := insert("scan_source_v1")
	if _, err := db.DB.ExecContext(ctx, `UPDATE river_job SET state='cancelled',finalized_at=now() WHERE id=$1`, duringGap); err != nil {
		t.Fatal(err)
	}
	ids := waitCatchUp()
	found := false
	for _, got := range ids {
		if got == duringGap {
			found = true
		}
	}
	if !found {
		t.Fatalf("catch-up did not include gap job %d: %v", duringGap, ids)
	}
}

func testRiverChangeDriver(db *sql.DB) *queueCapacityDriver {
	return &queueCapacityDriver{Driver: riverdatabasesql.New(db), limits: NewQueueWorkerLimits(WorkerCapacity{})}
}

func TestCommittedNotificationMissedEventRecovery(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	config, err := pgx.ParseConfig(testpostgres.URL(t, db))
	if err != nil {
		t.Fatal(err)
	}
	ready, recovered, done := make(chan struct{}, 1), make(chan struct{}, 1), make(chan struct{})
	go func() {
		defer close(done)
		runCommittedNotificationsWithRecovery(ctx, config, riverTerminalChannel, func(context.Context, string) error {
			return errors.New("unexpected terminal notification")
		}, func(ctx context.Context) error {
			var found bool
			if err := db.DB.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM river_job WHERE kind='missed_probe_v1' AND state='discarded')`).Scan(&found); err != nil {
				return err
			}
			select {
			case ready <- struct{}{}:
			default:
			}
			if found {
				select {
				case recovered <- struct{}{}:
				default:
				}
			}
			return nil
		}, slog.New(slog.NewTextHandler(io.Discard, nil)), 100*time.Millisecond)
	}()
	defer func() { cancel(); <-done }()
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal("startup catch-up did not run")
	}
	// Deliberately bypass the application executor without sending a wake.
	if _, err := db.DB.ExecContext(ctx, `INSERT INTO river_job(kind,args,state,queue,attempt,finalized_at)
		VALUES('missed_probe_v1','{}','discarded','source_analysis',1,now())`); err != nil {
		t.Fatal(err)
	}
	select {
	case <-recovered:
	case <-ctx.Done():
		t.Fatal("missed terminal event was not recovered")
	}
}

func settleTestRiverJob(t *testing.T, ctx context.Context, db *sql.DB, id int64, state rivertype.JobState) {
	t.Helper()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	settleTestRiverJobTx(t, ctx, testRiverChangeDriver(db), tx, id, state)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func settleTestRiverJobTx(t *testing.T, ctx context.Context, driver *queueCapacityDriver, tx *sql.Tx, id int64, state rivertype.JobState) {
	t.Helper()
	// Stage a running attempt without starting unrelated workers, then
	// settle it through the production executor.
	if _, err := tx.ExecContext(ctx, `UPDATE river_job SET state='running', attempt=GREATEST(attempt,1) WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	var finalizedAt, scheduledAt *time.Time
	if terminalRiverState(state) {
		finalizedAt = &now
	} else {
		retryAt := now.Add(time.Minute)
		scheduledAt = &retryAt
	}
	if _, err := driver.UnwrapExecutor(tx).JobSetStateIfRunningMany(ctx, &riverdriver.JobSetStateIfRunningManyParams{
		ID: []int64{id}, State: []rivertype.JobState{state}, FinalizedAt: []*time.Time{finalizedAt}, Now: &now,
		Attempt: []*int{nil}, ErrData: [][]byte{nil}, ScheduledAt: []*time.Time{scheduledAt}, MetadataDoMerge: []bool{false}, MetadataUpdates: [][]byte{nil},
	}); err != nil {
		t.Fatal(err)
	}
}
