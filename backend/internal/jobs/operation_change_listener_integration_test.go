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
	"github.com/riverqueue/river/riverdriver"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestOperationChangeListenerWakesForCommittedEvents(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	driver := testRiverChangeDriver(db.DB)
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

	repo := persistence.NewSetupManagerRepository(db)
	finishedAt := time.Now().UTC()
	finished := &persistence.Operation{
		ID: uuid.New(), Kind: "refresh_genre_catalog_v1", State: "succeeded", Stage: "finished",
		InputSnapshot: []byte(`{}`), FinishedAt: &finishedAt,
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := repo.CreateOperationWith(ctx, tx, finished); err != nil {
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

	if err := repo.CreateOperation(ctx, finished); err != nil {
		t.Fatal(err)
	}
	wait("committed operation event", operationWake)
	wait("committed pipeline event", pipelineWake)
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

	results, err := driver.GetExecutor().JobInsertFastMany(ctx, &riverdriver.JobInsertFastManyParams{
		Jobs: []*riverdriver.JobInsertFastParams{{Kind: "pipeline_probe_v1", EncodedArgs: []byte("{}"),
			Queue: "source_analysis", State: rivertype.JobStateAvailable, MaxAttempts: 5, Priority: 1}},
	})
	if err != nil {
		t.Fatalf("insert River job: %v", err)
	}
	jobID := results[0].Job.ID
	wait("queued pipeline job", pipelineWake)
	claim := func() {
		t.Helper()
		executor := &riverChangeExecutor{Executor: driver.Driver.GetExecutor()}
		result, err := executor.JobGetAvailable(ctx, &riverdriver.JobGetAvailableParams{
			Queue: "source_analysis", MaxToLock: 1, MaxAttemptedBy: 1, ClientID: "pipeline-probe",
		})
		if err != nil || len(result.Jobs) != 1 || result.Jobs[0].ID != jobID {
			t.Fatalf("claim River job %d: %+v, %v", jobID, result, err)
		}
	}
	claim()
	wait("started pipeline job", pipelineWake)
	if _, err := driver.GetExecutor().JobUpdate(ctx, &riverdriver.JobUpdateParams{
		ID: jobID, MetadataDoMerge: true, Metadata: []byte(`{"checkpoint":1}`),
	}); err != nil {
		t.Fatalf("update River checkpoint: %v", err)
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
	settleTestRiverJob(t, ctx, db.DB, jobID, rivertype.JobStateRetryable)
	wait("retrying unregistered pipeline job", pipelineWake)
	expectNoOperationWake()

	// A mismatched delivery does not notify the shared operation stream.
	id := uuid.New()
	if err := repo.CreateOperation(ctx, &persistence.Operation{
		ID: id, Kind: "refresh_genre_catalog_v1", State: "running", Stage: "refreshing",
		InputSnapshot: []byte(`{}`), RiverJobID: &jobID,
	}); err != nil {
		t.Fatal(err)
	}
	wait("operation registration", operationWake)
	wait("pipeline wake for operation registration", pipelineWake)
	if _, err := driver.GetExecutor().JobRetry(ctx, &riverdriver.JobRetryParams{ID: jobID}); err != nil {
		t.Fatal(err)
	}
	wait("mismatched delivery retried", pipelineWake)
	expectNoOperationWake()
	exec(`UPDATE river_job SET args=jsonb_build_object('operation_id',?::text),kind='genre_catalog_refresh_v1' WHERE id=?`, id, jobID)
	rollback, err := db.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rollback.Rollback() }()
	settleTestRiverJobTx(t, ctx, driver, rollback, jobID, rivertype.JobStateRetryable)
	if err := rollback.Rollback(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-operationWake:
		t.Fatal("rolled back River settlement woke operations")
	case <-pipelineWake:
		t.Fatal("rolled back River settlement woke the pipeline")
	case <-time.After(150 * time.Millisecond):
	}

	settleTestRiverJob(t, ctx, db.DB, jobID, rivertype.JobStateRetryable)
	wait("registered job entered retryable", operationWake)
	wait("registered retry pipeline", pipelineWake)
	if _, err := driver.GetExecutor().JobRetry(ctx, &riverdriver.JobRetryParams{ID: jobID}); err != nil {
		t.Fatal(err)
	}
	wait("registered job left retryable", operationWake)
	wait("available job pipeline", pipelineWake)
	claim()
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
	now := time.Now()
	if _, err := testRiverChangeDriver(db.DB).GetExecutor().JobSetStateIfRunningMany(ctx, &riverdriver.JobSetStateIfRunningManyParams{
		ID: []int64{jobID}, State: []rivertype.JobState{rivertype.JobStateCompleted}, FinalizedAt: []*time.Time{&now}, Now: &now,
		Attempt: []*int{nil}, ErrData: [][]byte{nil}, ScheduledAt: []*time.Time{nil}, MetadataDoMerge: []bool{true},
		MetadataUpdates: [][]byte{[]byte(`{"output":{"delivery_failed":true,"delivery_reason":"http_status","delivery_http_status":503}}`)},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.WaitForNotification(ctx); err != nil {
		t.Fatalf("committed delivery diagnostic did not wake current operations: %v", err)
	}
}
