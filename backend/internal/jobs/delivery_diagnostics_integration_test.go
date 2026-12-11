//go:build integration

package jobs

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

type deliveryDiagnosticProbeArgs struct {
	OperationID uuid.UUID `json:"operation_id"`
}

func (deliveryDiagnosticProbeArgs) Kind() string { return "delivery_diagnostic_probe" }

type deliveryDiagnosticProbe struct {
	river.WorkerDefaults[deliveryDiagnosticProbeArgs]
}

func (*deliveryDiagnosticProbe) Work(context.Context, *river.Job[deliveryDiagnosticProbeArgs]) error {
	return &os.PathError{Op: "open", Path: "/data/test-secret", Err: os.ErrNotExist}
}

func TestRiverPersistsRedactedDeliveryReason(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	client, listener, err := PrepareWithWorkerLimits(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, &deliveryDiagnosticProbe{})
	}, NewQueueWorkerLimits(WorkerCapacity{SourceAnalysis: 1, MusicBrainzSelfHosted: 1}))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	events, unsubscribe := client.Subscribe(river.EventKindJobFailed)
	defer unsubscribe()
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer stopRiverClient(t, client)
	insert, err := client.Insert(ctx, deliveryDiagnosticProbeArgs{OperationID: uuid.New()}, &river.InsertOpts{
		Queue: persistence.MaintenanceQueue, MaxAttempts: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case event := <-events:
		job := event.Job
		if job.ID != insert.Job.ID || job.State != rivertype.JobStateDiscarded || len(job.Errors) != 1 {
			t.Fatalf("unexpected settlement: ID=%d state=%s errors=%d", job.ID, job.State, len(job.Errors))
		}
		if got := job.Errors[0].Error; got != "delivery:filesystem_error" {
			t.Fatalf("River persisted an unexpected error: %q", got)
		}
		var metadata struct {
			Output struct {
				Reason      string    `json:"delivery_reason"`
				AttemptedAt time.Time `json:"delivery_attempted_at"`
			} `json:"output"`
		}
		if err := json.Unmarshal(job.Metadata, &metadata); err != nil {
			t.Fatal(err)
		}
		if metadata.Output.Reason != "filesystem_error" || job.AttemptedAt == nil ||
			!metadata.Output.AttemptedAt.Equal(*job.AttemptedAt) || strings.Contains(string(job.Metadata), "test-secret") {
			t.Fatalf("River persisted incorrect or unsafe diagnostic metadata")
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
