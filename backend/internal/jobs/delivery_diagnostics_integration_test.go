//go:build integration

package jobs

import (
	"context"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic/testerrno"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/provideractivity"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

type deliveryDiagnosticProbeArgs struct {
	OperationID uuid.UUID `json:"operation_id"`
	Mode        string    `json:"mode,omitempty"`
}

func (deliveryDiagnosticProbeArgs) Kind() string { return "delivery_diagnostic_probe" }

type deliveryDiagnosticProbe struct {
	river.WorkerDefaults[deliveryDiagnosticProbeArgs]
}

func (*deliveryDiagnosticProbe) Work(ctx context.Context, job *river.Job[deliveryDiagnosticProbeArgs]) error {
	switch job.Args.Mode {
	case "snooze":
		return snoozeDelivery(time.Minute, provideractivity.HTTPStatusError{Description: "secret-upstream-body", Status: 503})
	case "fallback":
		acknowledgeChildFailure(ctx, provideractivity.HTTPStatusError{Description: "secret-upstream-body", Status: 503})
		return nil
	}
	primary := deliverydiagnostic.WithFacts(&os.PathError{Op: "open", Path: "/data/test-secret", Err: syscall.ENOENT}, deliverydiagnostic.Facts{
		Stage: deliverydiagnostic.StagePreparingFile, Action: deliverydiagnostic.ActionCreateWriterMarker,
		Role: deliverydiagnostic.RoleWriterMarker,
	})
	return deliverydiagnostic.WithCleanup(primary, &os.PathError{Op: "remove", Path: "/data/test-secret", Err: testerrno.AccessDenied})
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
		output, ok := readDeliveryDiagnostic(job, job.Attempt)
		if !ok || output.Reason != "filesystem_error" || output.OSCode != int(syscall.ENOENT) ||
			output.Action != deliverydiagnostic.ActionCreateWriterMarker || output.Stage != deliverydiagnostic.StagePreparingFile ||
			output.Cleanup == nil || output.Cleanup.OSCode != int(testerrno.AccessDenied) ||
			strings.Contains(string(job.Metadata), "test-secret") {
			t.Fatalf("River persisted incorrect or unsafe diagnostic metadata: %+v", output)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestRiverPersistsDetachedRetryAndAcknowledgedChildFailure(t *testing.T) {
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
	events, unsubscribe := client.Subscribe(river.EventKindJobSnoozed, river.EventKindJobCompleted)
	defer unsubscribe()
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer stopRiverClient(t, client)
	repository := persistence.NewSetupManagerRepository(db)
	for _, tt := range []struct {
		mode  string
		event river.EventKind
	}{
		{"snooze", river.EventKindJobSnoozed},
		{"fallback", river.EventKindJobCompleted},
	} {
		insert, err := client.Insert(ctx, deliveryDiagnosticProbeArgs{Mode: tt.mode}, &river.InsertOpts{
			Queue: persistence.MaintenanceQueue, MaxAttempts: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		select {
		case event := <-events:
			if event.Kind != tt.event || event.Job.ID != insert.Job.ID ||
				strings.Contains(string(event.Job.Metadata), "secret-upstream-body") {
				t.Fatalf("incorrect or unsafe settlement for %s", tt.mode)
			}
			seen := false
			snapshot, err := repository.ReadPipelineQueueSnapshot(ctx, []string{persistence.MaintenanceQueue})
			if err != nil {
				t.Fatal(err)
			}
			for _, row := range snapshot.DetachedDeliveries {
				if row.JobID != event.Job.ID {
					continue
				}
				seen = true
				if row.DeliveryReason != "http_status" || row.DeliveryHTTPStatus == nil || *row.DeliveryHTTPStatus != 503 || row.Attempt != 1 {
					t.Fatalf("unexpected %s diagnostic: %+v", tt.mode, row)
				}
				if tt.mode == "snooze" && (row.RetryScheduledAt == nil || !row.RetryScheduledAt.Equal(event.Job.ScheduledAt)) ||
					tt.mode == "fallback" && row.FinishedAt == nil {
					t.Fatalf("missing committed timing for %s", tt.mode)
				}
			}
			if !seen {
				t.Fatalf("missing %s delivery in pipeline", tt.mode)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}
