//go:build integration

package jobs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/filedecision"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestPublicationWorkerFinalRefusalSettlesThroughTerminalListener(t *testing.T) {
	t.Parallel()

	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := InstallRiverTerminalTrigger(ctx, db.DB); err != nil {
		t.Fatal(err)
	}
	dsn := testpostgres.URL(t, db)
	config, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	repository := persistence.NewSetupManagerRepository(db)
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	const reason = deliverydiagnostic.ReasonAtomicInstallUnavailable
	cause := deliverydiagnostic.WithFacts(errors.New("private output path"), deliverydiagnostic.Facts{
		Reason: reason,
		Stage:  deliverydiagnostic.StageInstallingFile,
	})
	executor := publicationExecutorFunc(func(context.Context, uuid.UUID, int64, int) error {
		// Model the executor's final result after it leaves no native permit.
		return filedecision.WithKind(cause, filedecision.RefusedBeforeMutation)
	})
	client, pool, err := PrepareWithWorkers(ctx, dsn, db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, NewPublicationWorker(executor, nil))
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	repository.SetRiverInserter(client)
	operationID := uuid.New()
	insert, err := client.Insert(ctx, publication.TrackArgs{OperationID: operationID}, &river.InsertOpts{
		Queue: publication.Queue, MaxAttempts: 5,
	})
	if err != nil {
		t.Fatal(err)
	}
	jobID := insert.Job.ID
	seedWaitingPublicationAsset(t, ctx, db, registry, operationID, jobID)

	ready, recovered := make(chan error, 1), make(chan error, 1)
	listenerCtx, stopListener := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunRiverTerminalListener(listenerCtx, config, func(ctx context.Context, id int64) error {
			err := repository.RecoverTerminalPublicationJob(ctx, id)
			if id == jobID {
				select {
				case recovered <- err:
				default:
				}
			}
			return err
		}, func(ctx context.Context) error {
			err := repository.RecoverTerminalPublications(ctx)
			select {
			case ready <- err:
			default:
			}
			return err
		}, nil)
	}()
	defer func() { stopListener(); <-done }()
	select {
	case err := <-ready:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("terminal listener did not become ready")
	}

	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer stopRiverClient(t, client)
	select {
	case err := <-recovered:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("terminal listener did not observe the refusal")
	}
	job, err := client.JobGet(ctx, jobID)
	if err != nil {
		t.Fatal(err)
	}
	if job.State != rivertype.JobStateCancelled || job.Attempt != 1 || len(job.Errors) != 1 ||
		job.Errors[0].Error != "JobCancelError: delivery:"+reason {
		t.Fatalf("want safe cancellation with retry budget left on attempt 1: state=%s attempt=%d errors=%+v",
			job.State, job.Attempt, job.Errors)
	}
	output, ok := readDeliveryDiagnostic(job, job.Attempt)
	if !ok || !output.Cancelled || output.Reason != reason || output.Stage != deliverydiagnostic.StageInstallingFile {
		t.Fatalf("missing exact safe River diagnostic: %+v (exact=%t)", output, ok)
	}
	operation, err := repository.GetOperation(ctx, operationID)
	if err != nil || operation == nil || operation.State != "failed" || operation.RiverJobID == nil || *operation.RiverJobID != jobID {
		t.Fatalf("terminal listener did not fail the bound operation: %+v err=%v", operation, err)
	}
	var persisted bool
	if err := db.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM operation_delivery_diagnostic
		WHERE operation_id=? AND river_job_id=? AND river_attempt=1 AND business_failed AND terminal_failure
		AND facts->>'delivery_reason'=? AND facts->>'delivery_stage'='installing_file'
	)`, operationID, jobID, reason).Scan(ctx, &persisted); err != nil || !persisted {
		t.Fatalf("terminal listener did not snapshot the safe business failure: %t, %v", persisted, err)
	}
}
