package jobs

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

type assetPrepareFunc func(context.Context, uuid.UUID, int64, int) error

func (prepare assetPrepareFunc) PreparePublicationAssets(ctx context.Context, id uuid.UUID, jobID int64, attempt int) error {
	return prepare(ctx, id, jobID, attempt)
}

func TestPublicationAssetWorkerDefersOnlyItsOwnTimeout(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name        string
		parentLimit time.Duration
		wantSnooze  bool
	}{
		{name: "provider wait budget", parentLimit: publicationAssetWaitBudget + time.Minute, wantSnooze: true},
		{name: "parent ends first", parentLimit: time.Second},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				parent, cancel := context.WithTimeout(t.Context(), tt.parentLimit)
				defer cancel()
				worker := NewPublicationAssetWorker(assetPrepareFunc(func(ctx context.Context, _ uuid.UUID, _ int64, _ int) error {
					<-ctx.Done()
					return ctx.Err()
				}), nil)
				err := worker.Work(parent, publicationAssetTestJob())
				var snooze *river.JobSnoozeError
				if got := errors.As(err, &snooze); got != tt.wantSnooze {
					t.Fatalf("worker error = %v; want snooze %v", err, tt.wantSnooze)
				}
				if !tt.wantSnooze && !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("parent timeout was masked: %v", err)
				}
			})
		})
	}
}

func TestPublicationAssetWorkerCancelsAConflictedDelivery(t *testing.T) {
	t.Parallel()
	worker := NewPublicationAssetWorker(assetPrepareFunc(func(context.Context, uuid.UUID, int64, int) error {
		return persistence.ErrPublicationAssetPreparationConflict
	}), nil)
	var cancel *river.JobCancelError
	if err := worker.Work(t.Context(), publicationAssetTestJob()); !errors.As(err, &cancel) {
		t.Fatalf("conflicted delivery error = %v; want cancellation for terminal recovery", err)
	}
}

func TestPublicationAssetWorkerPassesExactExecutionStamp(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 12, 14, 10, 0, 0, 123000, time.UTC)
	job := publicationAssetTestJob()
	job.State = rivertype.JobStateRunning
	job.AttemptedAt = &start
	called := false
	worker := NewPublicationAssetWorker(assetPrepareFunc(func(ctx context.Context, _ uuid.UUID, jobID int64, attempt int) error {
		called = true
		stamp, ok := deliverydiagnostic.ExecutionStampFromContext(ctx)
		if !ok || stamp.JobID != jobID || stamp.Attempt != attempt || !stamp.AttemptedAt.Equal(start) {
			t.Errorf("asset execution stamp = %+v, found = %t", stamp, ok)
		}
		return nil
	}), nil)
	if err := worker.Work(t.Context(), job); err != nil || !called {
		t.Fatalf("run asset worker: called = %t, err = %v", called, err)
	}
}

func publicationAssetTestJob() *river.Job[publication.AssetsArgs] {
	return &river.Job[publication.AssetsArgs]{
		JobRow: &rivertype.JobRow{ID: 1, Attempt: 1},
		Args:   publication.AssetsArgs{OperationID: uuid.New()},
	}
}
