package jobs

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// PublicationSourceCleanupRequestWorker consumes only the request named by
// the delivery. A protected source is not an execution failure.
type PublicationSourceCleanupRequestWorker struct {
	river.WorkerDefaults[persistence.PublicationSourceCleanupRequestArgs]
	consume func(context.Context, uuid.UUID) (persistence.PublicationSourceCleanupAdmissionResult, error)
}

func NewPublicationSourceCleanupRequestWorker(consume func(context.Context, uuid.UUID) (persistence.PublicationSourceCleanupAdmissionResult, error)) *PublicationSourceCleanupRequestWorker {
	return &PublicationSourceCleanupRequestWorker{consume: consume}
}

func (worker *PublicationSourceCleanupRequestWorker) Work(ctx context.Context, job *river.Job[persistence.PublicationSourceCleanupRequestArgs]) error {
	if worker == nil || worker.consume == nil || job == nil || job.Args.OriginID == uuid.Nil {
		return river.JobCancel(errors.New("publication source cleanup request is incomplete"))
	}
	_, err := worker.consume(ctx, job.Args.OriginID)
	if errors.Is(err, persistence.ErrToolInstallationActive) {
		// Retain the exact delivery even if the installation reservation is
		// uncommitted and subsequently rolls back without a terminal event.
		return snoozeFileDelivery(time.Minute, err)
	}
	return err
}
