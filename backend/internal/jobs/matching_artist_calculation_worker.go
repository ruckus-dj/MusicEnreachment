package jobs

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type currentArtistCalculationRepository interface {
	service.AutomaticScoreStore
	ReevaluateMatching(context.Context, uuid.UUID, int64, int, persistence.MatchingApplyKey, persistence.MatchingReevaluation) error
	ClaimCurrentArtistCalculationDelivery(context.Context, uuid.UUID, int64, int) (*persistence.CurrentArtistCalculationDelivery, error)
	ReadCurrentArtistCalculationStart(context.Context, uuid.UUID, uuid.UUID, []string) (persistence.CurrentArtistCalculationStart, error)
	PublishCurrentArtistCalculationForDelivery(context.Context, uuid.UUID, int, int64, persistence.MatchingDeliveryClaim, persistence.CurrentArtistCalculationStart, persistence.CurrentArtistCalculationResult) (bool, error)
	SettleCurrentArtistCalculationWithoutResult(context.Context, persistence.RiverInserter, uuid.UUID, int64, persistence.CurrentArtistCalculationDelivery, error, bool) (bool, error)
}

type CurrentArtistCalculationWorker struct {
	river.WorkerDefaults[persistence.CurrentArtistCalculationJobArgs]
	repository currentArtistCalculationRepository
	client     persistence.RiverInserter
	operations *service.Operations
}

func NewCurrentArtistCalculationWorker(repository currentArtistCalculationRepository, client persistence.RiverInserter, operations *service.Operations) *CurrentArtistCalculationWorker {
	return &CurrentArtistCalculationWorker{repository: repository, client: client, operations: operations}
}

func (worker *CurrentArtistCalculationWorker) Work(ctx context.Context, job *river.Job[persistence.CurrentArtistCalculationJobArgs]) error {
	if worker == nil || worker.repository == nil || worker.client == nil || worker.operations == nil ||
		job == nil || job.JobRow == nil || job.Args.OperationID == uuid.Nil || job.ID < 1 || job.Attempt < 1 {
		return errors.New("current artist calculation worker is not configured")
	}
	runID := job.Args.OperationID
	if job.Args.Recheck {
		return worker.repository.ReevaluateMatching(ctx, runID, job.ID, job.Attempt, service.MatchingApplyKey, service.ReevaluateCurrentMatching)
	}
	delivery, err := worker.repository.ClaimCurrentArtistCalculationDelivery(ctx, runID, job.ID, job.Attempt)
	if err != nil || delivery == nil {
		return err
	}
	start, err := worker.repository.ReadCurrentArtistCalculationStart(ctx, runID, delivery.GroupID, delivery.ReleaseIDs)
	if err != nil {
		return worker.settleWithoutResult(ctx, runID, job.ID, *delivery, err, false)
	}
	result, err := service.ScoreAutomaticArtist(ctx, worker.repository, job.ID, start.CurrentArtistCalculationInput, delivery.RecoveryVersion)
	if err != nil {
		return fmt.Errorf("score current artist calculation: %w", err)
	}
	changed, err := worker.repository.PublishCurrentArtistCalculationForDelivery(ctx, runID, delivery.Attempt, job.ID, delivery.Claim, start, result)
	if err != nil {
		if errors.Is(err, persistence.ErrCurrentArtistCalculationInputsChanged) || errors.Is(err, persistence.ErrIncomingMatchConflict) {
			if clearErr := worker.repository.ReleaseAutomaticScore(ctx, start.GroupID, job.ID); clearErr != nil {
				return errors.Join(err, clearErr)
			}
		}
		return worker.settleWithoutResult(ctx, runID, job.ID, *delivery, err, true)
	}
	if !changed {
		return worker.repository.ReleaseAutomaticScore(ctx, start.GroupID, job.ID)
	}
	worker.operations.Notify(runID)
	return nil
}

func (worker *CurrentArtistCalculationWorker) settleWithoutResult(ctx context.Context, runID uuid.UUID, jobID int64, delivery persistence.CurrentArtistCalculationDelivery, cause error, started bool) error {
	changed, err := worker.repository.SettleCurrentArtistCalculationWithoutResult(ctx, worker.client, runID, jobID, delivery, cause, started)
	if changed {
		worker.operations.Notify(runID)
	}
	return err
}
