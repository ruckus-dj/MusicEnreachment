package persistence

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

const artistRecordingBrowseStage = "artist_recording_browse"

func recordingBrowseTransition(ctx context.Context, tx bun.Tx, client RiverInserter, owner *currentArtistRoute, source ProviderSource) error {
	if err := CheckCatalogEnabled(ctx, tx, "musicbrainz"); err != nil {
		return err
	}
	stage := "evaluation_queued"
	if owner.cursor.phase == MatchingAcquisitionReleaseHydration {
		stage = artistRecordingBrowseStage
	}
	opts, err := scheduledMusicBrainzOpts(ctx, tx, owner.operation.ID, MusicBrainzFetchOpts(source.Endpoint, nil))
	if err != nil {
		return err
	}
	return owner.transition(ctx, tx, client, currentArtistTransition{
		state: "queued", stage: stage, job: MatchingEvaluationWakeArgs{OperationID: owner.operation.ID},
		opts: opts,
	}, time.Now().UTC())
}

// RouteArtistRecordingBrowse changes only the delivery. The provider wake
// rebuilds the selection from the same acquisition cursor and release receipts.
func (repository *SetupManagerRepository) RouteArtistRecordingBrowse(ctx context.Context, client RiverInserter,
	runID uuid.UUID, attempt int, jobID int64, claim MatchingDeliveryClaim, revision int64,
) (bool, error) {
	changed := false
	err := repository.runMatchingAcquisitionTransition(ctx, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		if err := lockMatchingRunSources(ctx, tx, runID); err != nil {
			return err
		}
		source, err := readCurrentArtistSource(ctx, tx, true)
		if err != nil {
			return err
		}
		bound, err := readMatchingRecoverySource(ctx, tx, runID)
		if err != nil {
			return err
		}
		if source.ID != bound.ID || source.ConfigurationIdentity != bound.ConfigurationIdentity {
			return ErrIncomingMatchConflict
		}
		owner, err := observeCurrentArtistRoute(ctx, tx, runID, currentArtistDispatch{
			JobID: jobID, RiverAttempt: claim.RiverAttempt, Attempt: attempt, Claim: &claim,
		}, (MatchingEvaluationWakeArgs{}).Kind())
		if err != nil || owner == nil {
			return err
		}
		owner.cursor = currentMatchingCursor{phase: MatchingAcquisitionReleaseHydration, revision: revision}
		owner.retryWake = false
		err = recordingBrowseTransition(ctx, tx, client, owner, source)
		changed = err == nil
		return err
	})
	if errors.Is(err, errMatchingClaimLost) {
		return false, nil
	}
	return changed && err == nil, err
}
