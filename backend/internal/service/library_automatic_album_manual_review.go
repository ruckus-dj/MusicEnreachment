package service

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

// AutomaticAlbumManualDecision is a proposal, not a terminal result. The
// worker must reprove it from the locked current position before settling.
type AutomaticAlbumManualDecision struct {
	Request persistence.PublicationAutoAlbumRequest
	Failure persistence.ScanPipelinePublicationManualFailure
	cause   error
}

func (decision *AutomaticAlbumManualDecision) Error() string {
	if decision == nil || decision.cause == nil {
		return "invalid automatic album manual decision"
	}
	return decision.cause.Error()
}
func (decision *AutomaticAlbumManualDecision) Unwrap() error {
	if decision == nil {
		return nil
	}
	return decision.cause
}

func automaticAlbumManualReason(err error) persistence.ScanPipelinePublicationManualReason {
	switch {
	case errors.Is(err, ErrAutomaticAlbumCurrentManualSourceRequired):
		return persistence.ScanPipelineAutomaticAlbumManualSourceRequired
	case errors.Is(err, ErrAutomaticAlbumCurrentManualLyricsRequired):
		return persistence.ScanPipelineAutomaticAlbumManualLyricsRequired
	default:
		return ""
	}
}

func automaticAlbumDecisionAt(request persistence.PublicationAutoAlbumRequest, positionID uuid.UUID, err error) error {
	reason := automaticAlbumManualReason(err)
	if reason == "" {
		return err
	}
	return &AutomaticAlbumManualDecision{
		Request: request,
		Failure: persistence.ScanPipelinePublicationManualFailure{Reason: reason, ReleaseID: request.ReleaseID, PositionID: positionID},
		cause:   err,
	}
}

type automaticAlbumManualReviewRepository interface {
	SettleAutomaticAlbumManualReview(context.Context, persistence.PublicationAutoAlbumRequest, persistence.ScanPipelinePublicationManualFailure, persistence.AutomaticAlbumManualClassifier, persistence.RiverInserter) (bool, error)
}

func (service *LibraryPublications) SettleAutomaticAlbumManualDecision(ctx context.Context, decision *AutomaticAlbumManualDecision) (bool, error) {
	repository, ok := service.repository.(automaticAlbumManualReviewRepository)
	if !ok || decision == nil || automaticAlbumManualReason(decision.cause) != decision.Failure.Reason {
		return false, persistence.ErrPublicationAdmissionConflict
	}
	return repository.SettleAutomaticAlbumManualReview(ctx, decision.Request, decision.Failure,
		func(snapshot *persistence.LibraryFirstPublicationContext, values map[string]string) (persistence.ScanPipelinePublicationManualReason, error) {
			runtime, err := settings.ParsePublicationPlanningValues(values)
			if err != nil {
				return "", err
			}
			choice, err := currentAutomaticAlbumSourceChoice(snapshot, publication.AudioPublicationFormat(runtime.PublicationFormat), &decision.Request, decision.Failure.PositionID)
			if err != nil {
				return automaticAlbumManualReason(err), nil
			}
			_, _, _, err = currentAutomaticAlbumLyrics(snapshot, firstPublicationSourceForChoice(snapshot, choice), runtime.LRCLIBEnabled, runtime.LyricsMode)
			return automaticAlbumManualReason(err), nil
		}, service.river)
}
