package jobs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

// PublicationLyricsPreparationWorker resolves one explicit pending lyrics
// lookup outside the publication pool. It never admits or rewrites a
// publication itself.
type PublicationLyricsPreparationWorker struct {
	river.WorkerDefaults[publication.LyricsPreparationArgs]
	preparer   publicationLyricsPreparer
	operations publicationOperationNotifier
}

type publicationLyricsPreparer interface {
	PreparePublicationLyricsDelivery(context.Context, uuid.UUID, int64, int) error
	FailPublicationLyrics(context.Context, uuid.UUID, int64, int, string, deliverydiagnostic.Facts) error
}

func NewPublicationLyricsPreparationWorker(preparer publicationLyricsPreparer, operations publicationOperationNotifier) *PublicationLyricsPreparationWorker {
	return &PublicationLyricsPreparationWorker{preparer: preparer, operations: operations}
}

func (*PublicationLyricsPreparationWorker) Timeout(*river.Job[publication.LyricsPreparationArgs]) time.Duration {
	return publicationAssetWaitBudget + time.Minute
}

func (worker *PublicationLyricsPreparationWorker) Work(ctx context.Context, job *river.Job[publication.LyricsPreparationArgs]) error {
	if worker == nil || worker.preparer == nil || job == nil || job.JobRow == nil ||
		job.Args.OperationID == uuid.Nil || job.ID < 1 || job.Attempt < 1 {
		return errors.New("publication lyrics preparation worker or delivery identity is incomplete")
	}
	workCtx, cancel := context.WithTimeout(ctx, publicationAssetWaitBudget)
	defer cancel()
	err := worker.preparer.PreparePublicationLyricsDelivery(workCtx, job.Args.OperationID, job.ID, job.Attempt)
	if worker.operations != nil {
		worker.operations.Notify(job.Args.OperationID)
	}
	if err == nil {
		return nil
	}
	if ctx.Err() == nil && errors.Is(workCtx.Err(), context.DeadlineExceeded) {
		return snoozeDelivery(time.Second, workCtx.Err())
	}
	finalAttempt := job.MaxAttempts > 0 && job.Attempt >= job.MaxAttempts
	if !finalAttempt {
		return fmt.Errorf("prepare publication lyrics: %w", err)
	}
	facts := executionFacts(ctx, describeDeliveryCause(err))
	if facts.Impact == "" {
		facts.Impact = deliverydiagnostic.ImpactFailed
	}
	if failErr := worker.preparer.FailPublicationLyrics(ctx, job.Args.OperationID, job.ID, job.Attempt, "lyrics_lookup_failed", facts); failErr != nil {
		return errors.Join(err, fmt.Errorf("settle publication lyrics preparation: %w", failErr))
	}
	if worker.operations != nil {
		worker.operations.Notify(job.Args.OperationID)
	}
	return nil
}
