//go:build integration

package jobs

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

const committedDiagnosticCanary = "private-detached-worker-canary"

type committedDiagnosticArgs struct{}

func (committedDiagnosticArgs) Kind() string { return "committed_diagnostic_canary" }

type committedDiagnosticWorker struct {
	river.WorkerDefaults[committedDiagnosticArgs]
}

func (*committedDiagnosticWorker) Work(context.Context, *river.Job[committedDiagnosticArgs]) error {
	return errors.New(committedDiagnosticCanary)
}

func TestRiverCommittedDetachedErrorIsRedacted(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	config, err := newListenerConfig(testpostgres.URL(t, db))
	if err != nil {
		t.Fatal(err)
	}
	listener, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	workers := river.NewWorkers()
	river.AddWorker(workers, &committedDiagnosticWorker{})
	client, err := river.NewClient[*sql.Tx](riverdatabasesql.NewWithPgxListener(db.DB, listener), &river.Config{
		Workers: workers,
		Queues:  map[string]river.QueueConfig{persistence.MaintenanceQueue: {MaxWorkers: 1}},
		Middleware: []rivertype.Middleware{
			diagnoseDelivery(logger, persistence.NewOperationDiagnosticStore(db.DB)),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	events, unsubscribe := client.Subscribe(river.EventKindJobFailed)
	defer unsubscribe()
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	stopped := false
	defer func() {
		if !stopped {
			stopRiverClient(t, client)
		}
	}()
	insert, err := client.Insert(ctx, committedDiagnosticArgs{}, &river.InsertOpts{
		Queue: persistence.MaintenanceQueue, MaxAttempts: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case event := <-events:
		if event.Job.ID != insert.Job.ID {
			t.Fatalf("unexpected job %d", event.Job.ID)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// Query River after settlement rather than relying on the notification's row.
	job, err := client.JobGet(ctx, insert.Job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if job.State != rivertype.JobStateDiscarded || len(job.Errors) != 1 ||
		job.Errors[0].Error != "delivery:reason_unknown" || job.AttemptedAt == nil {
		t.Fatalf("unexpected committed settlement: state=%s errors=%+v", job.State, job.Errors)
	}
	output, ok := readDeliveryDiagnostic(job, job.Attempt)
	if !ok || output.Reason != "reason_unknown" {
		t.Fatalf("missing committed output: %+v", output)
	}
	ref := (deliverydiagnostic.ExecutionStamp{JobID: job.ID, Attempt: job.Attempt, AttemptedAt: *job.AttemptedAt}).Reference()
	// Stop the client before reading its concurrently written log buffer.
	stopRiverClient(t, client)
	stopped = true
	logText := logs.String()
	if ref == "" || !strings.Contains(logText, `"diagnostic_ref":"`+ref+`"`) ||
		!strings.Contains(logText, `"reason":"reason_unknown"`) {
		t.Fatalf("missing safe reason or execution reference in logs: %s", logText)
	}
	if strings.Contains(string(job.Metadata), committedDiagnosticCanary) ||
		strings.Contains(job.Errors[0].Error, committedDiagnosticCanary) ||
		strings.Contains(job.Errors[0].Trace, committedDiagnosticCanary) ||
		strings.Contains(logText, committedDiagnosticCanary) {
		t.Fatal("canary leaked into committed River diagnostics or logs")
	}
}
