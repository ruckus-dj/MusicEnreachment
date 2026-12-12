//go:build integration

package jobs

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestOperationChangeListenerWakesForDirectRepositoryWrites(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	// Existing installations already have three triggers. Installing the new
	// function must replace them rather than stopping at the trigger count.
	if _, err := db.ExecContext(ctx, `CREATE FUNCTION public.notify_pipeline_change() RETURNS trigger
		LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END $$;
		CREATE TRIGGER river_pipeline_insert AFTER INSERT ON public.river_job FOR EACH STATEMENT
		EXECUTE FUNCTION public.notify_pipeline_change();
		CREATE TRIGGER river_pipeline_update AFTER UPDATE ON public.river_job FOR EACH STATEMENT
		EXECUTE FUNCTION public.notify_pipeline_change();
		CREATE TRIGGER river_pipeline_delete AFTER DELETE ON public.river_job FOR EACH STATEMENT
		EXECUTE FUNCTION public.notify_pipeline_change();`); err != nil {
		t.Fatalf("seed legacy pipeline triggers: %v", err)
	}
	if err := InstallPipelineChangeTrigger(ctx, db.DB); err != nil {
		t.Fatalf("install pipeline change trigger: %v", err)
	}
	if err := InstallPipelineChangeTrigger(ctx, db.DB); err != nil {
		t.Fatalf("reinstall pipeline change trigger: %v", err)
	}
	config, err := pgx.ParseConfig(testpostgres.URL(t, db))
	if err != nil {
		t.Fatalf("parse database URL: %v", err)
	}
	listenerName := "pipeline-test-" + uuid.NewString()
	config.RuntimeParams["application_name"] = listenerName
	operations := service.NewOperations(nil)
	pipeline := service.NewOperationsPipeline(nil, nil, nil, nil)
	dataChanges := service.NewDataChanges()
	operationWake, cancelOperations := operations.SubscribeAll()
	defer cancelOperations()
	pipelineWake, cancelPipeline := pipeline.Subscribe()
	defer cancelPipeline()
	dataSub := dataChanges.Subscribe()
	defer dataSub.Close()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	listenerDone := make(chan struct{})
	go func() {
		defer close(listenerDone)
		RunOperationChangeListener(ctx, config, operations, pipeline, dataChanges, logger)
	}()
	defer func() {
		cancel()
		<-listenerDone
	}()

	wait := func(name string, wake <-chan struct{}) {
		t.Helper()
		select {
		case <-wake:
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %s listener wake", name)
		}
	}
	expectData := func(want service.DataChange) {
		t.Helper()
		wait(want.Scope, dataSub.Wake())
		got := dataSub.Drain()
		if len(got) != 1 || got[0] != want {
			t.Fatalf("data changes = %#v; want %#v", got, want)
		}
	}
	// The listener wakes once after LISTEN so a client that connected just
	// before startup can close the initial gap.
	wait("initial operation", operationWake)
	wait("initial pipeline", pipelineWake)
	expectData(service.DataChange{Scope: "all"})

	id := uuid.New()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.NewRaw(`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
		VALUES(?,'refresh_genre_catalog_v1','succeeded','finished','{}'::jsonb,now())`, id).Exec(ctx); err != nil {
		t.Fatalf("insert uncommitted operation: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-operationWake:
		t.Fatal("rolled back operation woke subscribers")
	case <-pipelineWake:
		t.Fatal("rolled back operation woke pipeline subscribers")
	case <-time.After(150 * time.Millisecond):
	}

	if _, err := db.NewRaw(`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
		VALUES(?,'refresh_genre_catalog_v1','succeeded','finished','{}'::jsonb,now())`, id).Exec(ctx); err != nil {
		t.Fatalf("insert operation: %v", err)
	}
	wait("committed operation", operationWake)
	wait("committed pipeline", pipelineWake)
	if _, err := db.NewRaw("DELETE FROM operation WHERE id=?", id).Exec(ctx); err != nil {
		t.Fatalf("delete operation: %v", err)
	}
	wait("operation removal", operationWake)
	wait("pipeline wake for operation removal", pipelineWake)
	select {
	case <-dataSub.Wake():
		t.Fatalf("operation writes triggered data changes: %#v", dataSub.Drain())
	default:
	}

	change := service.DataChange{Scope: "incoming-group", ID: uuid.NewString()}
	if _, err := db.NewRaw(
		"SELECT pg_notify(?, ?)", persistence.DataChangeChannel,
		`{"scope":"incoming-group","id":"`+change.ID+`"}`,
	).Exec(ctx); err != nil {
		t.Fatalf("notify incoming group change: %v", err)
	}
	expectData(change)

	var jobID int64
	if err := db.NewRaw(`INSERT INTO river_job(kind,args,state,queue,attempt)
		VALUES('pipeline_probe_v1','{}'::jsonb,'available','source_analysis',0)
		RETURNING id`).Scan(ctx, &jobID); err != nil {
		t.Fatalf("insert River job: %v", err)
	}
	wait("queued pipeline job", pipelineWake)
	if _, err := db.NewRaw(`UPDATE river_job SET state='running', attempt=1 WHERE id=?`, jobID).Exec(ctx); err != nil {
		t.Fatalf("start River job: %v", err)
	}
	wait("started pipeline job", pipelineWake)
	if _, err := db.NewRaw(`UPDATE river_job SET state=state WHERE id=?`, jobID).Exec(ctx); err != nil {
		t.Fatalf("leave River job state unchanged: %v", err)
	}
	select {
	case <-pipelineWake:
		t.Fatal("an unchanged River state woke pipeline subscribers")
	case <-time.After(150 * time.Millisecond):
	}

	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := db.NewRaw(statement, args...).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	expectNoOperationWake := func() {
		t.Helper()
		select {
		case <-operationWake:
			t.Fatal("unexpected operation list wake")
		case <-time.After(150 * time.Millisecond):
		}
	}
	exec(`UPDATE river_job SET state='retryable' WHERE id=?`, jobID)
	wait("retrying unregistered pipeline job", pipelineWake)
	expectNoOperationWake()

	// Even a registered delivery is pipeline-only if no retry schedule is
	// displayed or the job arguments do not identify the registered owner.
	exec(`INSERT INTO operation(id,kind,state,stage,river_job_id,input_snapshot)
		VALUES(?,'refresh_genre_catalog_v1','running','refreshing',?,'{}'::jsonb)`, id, jobID)
	wait("registered operation", operationWake)
	wait("registered operation pipeline", pipelineWake)
	exec(`UPDATE river_job SET state='running',kind='genre_catalog_refresh_v1' WHERE id=?`, jobID)
	wait("unowned delivery started", pipelineWake)
	expectNoOperationWake()
	rollback, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rollback.Rollback() }()
	if _, err := rollback.NewRaw(`UPDATE river_job SET args=jsonb_build_object('operation_id',?::text),state='retryable' WHERE id=?`,
		id, jobID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := rollback.Rollback(); err != nil {
		t.Fatal(err)
	}
	expectNoOperationWake()

	exec(`UPDATE river_job SET args=jsonb_build_object('operation_id',?::text),state='retryable' WHERE id=?`, id, jobID)
	wait("registered job entered retryable", operationWake)
	wait("registered retry pipeline", pipelineWake)
	exec(`UPDATE river_job SET scheduled_at=scheduled_at WHERE id=?`, jobID)
	expectNoOperationWake()
	exec(`UPDATE river_job SET scheduled_at=scheduled_at+interval '1 minute' WHERE id=?`, jobID)
	wait("registered job retry rescheduled", operationWake)
	wait("rescheduled retry pipeline", pipelineWake)
	exec(`UPDATE river_job SET state='available' WHERE id=?`, jobID)
	wait("registered job left retryable", operationWake)
	wait("available job pipeline", pipelineWake)
	exec(`UPDATE river_job SET state='running' WHERE id=?`, jobID)
	wait("registered job start changes display from queued to running", operationWake)
	wait("registered job started without a retry schedule", pipelineWake)

	var terminated bool
	if err := db.NewRaw("SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE application_name=?", listenerName).Scan(ctx, &terminated); err != nil || !terminated {
		t.Fatalf("force isolated listener reconnect: %v (terminated = %v)", err, terminated)
	}
	wait("operation reconnect", operationWake)
	wait("pipeline reconnect", pipelineWake)
	expectData(service.DataChange{Scope: "all"})
}

func TestSettledDiagnosticWakesAlreadyFailedOperationPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := InstallPipelineChangeTrigger(ctx, db.DB); err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	var jobID int64
	if err := db.NewRaw(`INSERT INTO river_job(kind,args,state,queue,attempt,attempted_at)
		VALUES ('genre_catalog_refresh_v1',jsonb_build_object('operation_id',?::text),'running','provider-musicbrainz',1,now())
		RETURNING id`, id).Scan(ctx, &jobID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO operation(id,kind,state,stage,input_snapshot,river_job_id,safe_error,finished_at)
		VALUES (?,'refresh_genre_catalog_v1','failed','refresh_failed','{}'::jsonb,?,'The provider was unavailable.',now())`,
		id, jobID); err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(ctx, testpostgres.URL(t, db))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	if _, err := conn.Exec(ctx, "LISTEN "+pgx.Identifier{persistence.OperationChangeChannel}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='completed', finalized_at=now(),
		metadata=jsonb_build_object('output',jsonb_build_object('delivery_attempted_at',attempted_at,
			'delivery_attempt',attempt,'delivery_failed',true,'delivery_reason','http_status','delivery_http_status',503))
		WHERE id=?`, jobID); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.WaitForNotification(ctx); err != nil {
		t.Fatalf("committed delivery diagnostic did not wake current operations: %v", err)
	}
}
