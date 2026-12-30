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
	var start persistence.CurrentArtistCalculationStart
	var result persistence.CurrentArtistCalculationResult
	if delivery.PendingOrder != 0 {
		// The original scorer owns the order. Re-read only under the
		// publisher's fences, without allocating a new order or scoring.
		start.Order, start.GroupID, start.Witness.ReleaseIDs = delivery.PendingOrder, delivery.GroupID, delivery.ReleaseIDs
		result.GroupID, result.ReleaseIDs, result.RecoveryVersion = delivery.GroupID, delivery.ReleaseIDs, delivery.RecoveryVersion
	} else {
		start, err = worker.repository.ReadCurrentArtistCalculationStart(ctx, runID, delivery.GroupID, delivery.ReleaseIDs)
		if err != nil {
			return worker.settleWithoutResult(ctx, runID, job.ID, *delivery, err)
		}
		result, err = service.ScoreAutomaticArtist(ctx, worker.repository, job.ID, start.CurrentArtistCalculationInput, delivery.RecoveryVersion)
		if err != nil {
			return fmt.Errorf("score current artist calculation: %w", err)
		}
	}
	start.Publication = &persistence.ArtistCalculationPublication{
		Client: worker.client, Delivery: *delivery, Rebuild: service.RebuildArtistEvidence,
	}
	changed, err := worker.repository.PublishCurrentArtistCalculationForDelivery(ctx, runID, delivery.Attempt, job.ID, delivery.Claim, start, result)
	if err != nil || !changed {
		return err
	}
	worker.operations.Notify(runID)
	return nil
}

func (worker *CurrentArtistCalculationWorker) settleWithoutResult(ctx context.Context, runID uuid.UUID, jobID int64, delivery persistence.CurrentArtistCalculationDelivery, cause error) error {
	changed, err := worker.repository.SettleCurrentArtistCalculationWithoutResult(ctx, worker.client, runID, jobID, delivery, cause, false)
	if changed {
		worker.operations.Notify(runID)
	}
	return err
}
