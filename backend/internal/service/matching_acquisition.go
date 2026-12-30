package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
)

var ErrInvalidMatchingAcquisitionResponse = mbcatalog.ErrInvalidResponse

// ErrMatchingAcquisitionProviderFailed fences the parent matching run when a
// provider child registered to it settled with a terminal failure. The parent
// must not read a failed dependency as a successful acquisition step.
var ErrMatchingAcquisitionProviderFailed = errors.New("matching acquisition provider dependency failed")

var ErrMatchingAcquisitionRecordingCardsUnavailable = persistence.ErrMatchingRecordingCardsUnavailable

// MatchingAcquisitionDependencyFailure carries the request that prevented the
// acquisition from advancing. The worker persists it with the terminal parent.
type MatchingAcquisitionDependencyFailure struct {
	RequestID uuid.UUID
	cause     error
}

func (failure MatchingAcquisitionDependencyFailure) Error() string { return failure.cause.Error() }

func (failure MatchingAcquisitionDependencyFailure) Unwrap() error { return failure.cause }

// ErrMatchingAcquisitionReceiptMissing means an immutable acquisition cannot
// continue without re-admission; retrying the same delivery cannot create its
// missing request-owned receipt.
var ErrMatchingAcquisitionReceiptMissing = mbcatalog.ErrReceiptMissing

type matchingAcquisitionRepository interface {
	GetMatchingAcquisition(context.Context, uuid.UUID) (persistence.MatchingAcquisitionSnapshot, bool, error)
	AdvanceMatchingAcquisitionForDelivery(context.Context, persistence.RiverInserter, uuid.UUID, int, int64, persistence.MatchingDeliveryClaim, int64, persistence.MatchingAcquisitionPhase, []persistence.MatchingProviderRequest) (bool, error)
	ParkMatchingAcquisitionForDelivery(context.Context, uuid.UUID, int, int64, persistence.MatchingDeliveryClaim, int64, persistence.MatchingAcquisitionPhase) (bool, error)
}

type matchingAcquisitionDeliveryCurrentChecker interface {
	IsMatchingDeliveryCurrent(context.Context, uuid.UUID, int, int64, persistence.MatchingDeliveryClaim) (bool, error)
}

type matchingAcquisitionProvider = mbcatalog.OperationPreparer

// matchingArtistResponseReader returns the immutable response accepted for one
// durable artist-search, catalog-browse, or release-lookup request. Acquisition
// ranking must read those bytes, not a newer payload later stored under the same
// provider cache key.
type matchingArtistResponseReader interface {
	GetMatchingArtistResponse(context.Context, uuid.UUID, uuid.UUID) (*persistence.MatchingArtistResponse, error)
}

type matchingAcquisitionCaptureReader interface {
	GetMatchingAcquisitionMetadataCapture(context.Context, uuid.UUID, string) ([]persistence.MatchingAcquisitionCapturedMember, string, bool, error)
}

type matchingDeliveryReleaseHydrationStarter interface {
	StartMatchingReleaseHydrationForDelivery(context.Context, persistence.RiverInserter, uuid.UUID, int, int64, persistence.MatchingDeliveryClaim, int64, persistence.MatchingAcquisitionPhase, []persistence.MatchingProviderRequest) (bool, error)
}

// MatchingAcquisitionService keeps network acquisition on provider deliveries.
type MatchingAcquisitionService struct {
	repository matchingAcquisitionRepository
	providers  matchingAcquisitionProvider
	river      persistence.RiverInserter
}

func NewMatchingAcquisitionService(repository matchingAcquisitionRepository, providers matchingAcquisitionProvider, river persistence.RiverInserter) *MatchingAcquisitionService {
	return &MatchingAcquisitionService{repository: repository, providers: providers, river: river}
}

func (acquisition *MatchingAcquisitionService) ContinueCurrentArtistCalculationWake(ctx context.Context, runID uuid.UUID, jobID int64, riverAttempt int) (bool, bool, error) {
	writer, ok := acquisition.repository.(interface {
		ContinueCurrentArtistCalculationForWake(context.Context, persistence.RiverInserter, uuid.UUID, int64, int) (bool, bool, error)
	})
	if !ok {
		return false, false, nil
	}
	return writer.ContinueCurrentArtistCalculationForWake(ctx, acquisition.river, runID, jobID, riverAttempt)
}

// DispatchCurrentArtistHydration routes the selected artist shortlist before
// legacy recording-wave receipts, statuses, and timestamps can veto it.
func (acquisition *MatchingAcquisitionService) DispatchCurrentArtistHydration(
	ctx context.Context, snapshot persistence.MatchingAcquisitionSnapshot, runID uuid.UUID, attempt int, jobID int64, claim persistence.MatchingDeliveryClaim,
) (changed, handled bool, err error) {
	ready, err := mbcatalog.ReadyForCalculation(snapshot)
	if err != nil || !ready {
		return false, err != nil, err
	}
	writer, ok := acquisition.repository.(interface {
		DispatchCurrentArtistCalculationForHydration(context.Context, persistence.RiverInserter, uuid.UUID, int, int64, persistence.MatchingDeliveryClaim, int64) (bool, error)
	})
	if !ok {
		return false, true, fmt.Errorf("current artist calculation dispatcher is unavailable")
	}
	changed, err = writer.DispatchCurrentArtistCalculationForHydration(ctx, acquisition.river, runID, attempt, jobID, claim, snapshot.Revision)
	return changed, true, err
}

func (acquisition *MatchingAcquisitionService) AdvanceDelivery(ctx context.Context, runID uuid.UUID, attempt int, riverJobID int64, claim persistence.MatchingDeliveryClaim, recoveryVersion int) (bool, bool, error) {
	if acquisition == nil || acquisition.repository == nil || acquisition.providers == nil || acquisition.river == nil {
		return false, false, fmt.Errorf("matching acquisition service is unavailable")
	}
	snapshot, exists, err := acquisition.repository.GetMatchingAcquisition(ctx, runID)
	if err != nil || !exists {
		return false, exists, err
	}
	if recoveryVersion != 0 && (snapshot.Phase != "admitted" || recoveryVersion != policy.RecoveryPlanVersion) {
		return false, true, ErrMatchingAcquisitionReceiptMissing
	}
	if checker, ok := acquisition.repository.(matchingAcquisitionDeliveryCurrentChecker); ok {
		current, err := checker.IsMatchingDeliveryCurrent(ctx, runID, attempt, riverJobID, claim)
		if err != nil {
			return false, true, err
		}
		if !current {
			return false, true, nil
		}
	}
	if changed, handled, err := acquisition.DispatchCurrentArtistHydration(ctx, snapshot, runID, attempt, riverJobID, claim); handled || err != nil {
		return changed, handled, err
	}
	if snapshot.FailedProviderRequestID != nil {
		return false, true, MatchingAcquisitionDependencyFailure{RequestID: *snapshot.FailedProviderRequestID, cause: ErrMatchingAcquisitionProviderFailed}
	}
	canonical, _ := acquisition.providers.(mbcatalog.CanonicalReader)
	recordings, _ := acquisition.repository.(mbcatalog.RecordingCardsReader)
	planner := mbcatalog.Acquisition{
		Canonical: canonical, Recordings: recordings,
		Read:    acquisition.artistResponse,
		Capture: acquisition.validatedCapture, RetrievalCapture: acquisition.artistRetrievalCapture,
	}
	if !claim.RecordingDeadline.IsZero() {
		planner.BrowseRecordings = func(ctx context.Context, scope persistence.MatchingCanonicalScope, releases, needed []string) error {
			return acquisition.browseMissingRecordings(ctx, claim.RecordingDeadline, scope, releases, needed)
		}
	}
	for range 3 {
		planner.Operations = &acquisitionBatch{provider: acquisition.providers}
		step, err := planner.Next(ctx, snapshot, runID, recoveryVersion != 0)
		if err != nil {
			return false, true, err
		}
		changed, err := acquisition.commitStep(ctx, snapshot, runID, attempt, riverJobID, claim, recoveryVersion, step)
		if !errors.Is(err, persistence.ErrMatchingArtistHeaderInputsChanged) {
			return changed, true, err
		}
		// Admission rolled back. Rebuild from the same immutable receipts and claim.
		if err := ctx.Err(); err != nil {
			return false, true, err
		}
	}
	return false, true, persistence.ErrMatchingArtistHeaderInputsChanged
}

func (acquisition *MatchingAcquisitionService) commitStep(ctx context.Context, snapshot persistence.MatchingAcquisitionSnapshot, runID uuid.UUID, attempt int, jobID int64, claim persistence.MatchingDeliveryClaim, recoveryVersion int, step mbcatalog.AcquisitionStep) (bool, error) {
	children := make([]persistence.MatchingProviderRequest, len(step.Operations))
	for i, op := range step.Operations {
		children[i] = persistence.MatchingProviderRequest{Operation: op, Args: ProviderFetchOperationArgs{OperationID: op.ID, Discography: step.Discography}}
	}
	switch step.Action {
	case mbcatalog.RouteRecordingBrowse:
		router, ok := acquisition.repository.(interface {
			RouteArtistRecordingBrowse(context.Context, persistence.RiverInserter, uuid.UUID, int, int64, persistence.MatchingDeliveryClaim, int64) (bool, error)
		})
		if !ok {
			return false, errors.New("artist recording browse delivery is unavailable")
		}
		return router.RouteArtistRecordingBrowse(ctx, acquisition.river, runID, attempt, jobID, claim, snapshot.Revision)
	case mbcatalog.Recover:
		return acquisition.routeRecovery(ctx, snapshot, runID, attempt, jobID, claim, step.Phase, step.InitialPayload, recoveryVersion)
	case mbcatalog.Park:
		return acquisition.repository.ParkMatchingAcquisitionForDelivery(ctx, runID, attempt, jobID, claim, snapshot.Revision, step.Phase)
	case mbcatalog.StartHydration:
		starter, ok := acquisition.repository.(matchingDeliveryReleaseHydrationStarter)
		if !ok {
			return false, fmt.Errorf("claim-aware matching release hydration persistence is unavailable")
		}
		return starter.StartMatchingReleaseHydrationForDelivery(ctx, acquisition.river, runID, attempt, jobID, claim, snapshot.Revision, step.Phase, children)
	case mbcatalog.Advance:
		return acquisition.repository.AdvanceMatchingAcquisitionForDelivery(ctx, acquisition.river, runID, attempt, jobID, claim, snapshot.Revision, step.Phase, children)
	default:
		return false, fmt.Errorf("unsupported acquisition action")
	}
}

func (acquisition *MatchingAcquisitionService) browseMissingRecordings(ctx context.Context, deadline time.Time,
	scope persistence.MatchingCanonicalScope, releases, needed []string,
) error {
	fetch, ok := acquisition.providers.(*ProviderFetchService)
	if !ok {
		return errors.New("recording browse provider is unavailable")
	}
	if !time.Now().Before(deadline) {
		return ErrMatchingAcquisitionRecordingCardsUnavailable
	}
	bounded, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	bounded = musicbrainz.WithRequestLimits(bounded, 3, deadline, time.Time{})
	_, err := fetch.browseRecordingCards(bounded, scope, releases, needed, recordingMissing)
	if stop := musicBrainzDeliveryInterruption(ctx, err); stop != nil {
		return stop
	}
	if errors.Is(err, musicbrainz.ErrDeliveryDeadline) {
		return ErrMatchingAcquisitionRecordingCardsUnavailable
	}
	if ctx.Err() == nil && errors.Is(bounded.Err(), context.DeadlineExceeded) &&
		(err == nil || errors.Is(err, context.DeadlineExceeded)) {
		return ErrMatchingAcquisitionRecordingCardsUnavailable
	}
	return err
}

func (acquisition *MatchingAcquisitionService) artistResponse(ctx context.Context, runID, requestID uuid.UUID) (*persistence.MatchingArtistResponse, error) {
	reader, ok := acquisition.repository.(matchingArtistResponseReader)
	if !ok {
		return nil, fmt.Errorf("matching artist response reader is unavailable")
	}
	return reader.GetMatchingArtistResponse(ctx, runID, requestID)
}

func (acquisition *MatchingAcquisitionService) validatedCapture(ctx context.Context, runID uuid.UUID, phase string) ([]persistence.MatchingAcquisitionCapturedMember, error) {
	reader, ok := acquisition.repository.(matchingAcquisitionCaptureReader)
	if !ok {
		return nil, fmt.Errorf("matching acquisition metadata capture reader is unavailable")
	}
	captured, digest, exists, err := reader.GetMatchingAcquisitionMetadataCapture(ctx, runID, phase)
	if err != nil {
		return nil, err
	}
	if !exists || digest == "" || len(captured) == 0 {
		return nil, fmt.Errorf("validated matching acquisition metadata capture is unavailable")
	}
	return captured, nil
}

func (acquisition *MatchingAcquisitionService) artistRetrievalCapture(ctx context.Context, snapshot persistence.MatchingAcquisitionSnapshot, runID uuid.UUID) ([]persistence.MatchingAcquisitionCapturedMember, error) {
	if len(snapshot.Intent.LayoutTarget) == 0 {
		return acquisition.validatedCapture(ctx, runID, snapshot.Phase)
	}
	if len(snapshot.Intent.Targets) != 1 {
		return nil, fmt.Errorf("artist retrieval requires one captured group")
	}
	captures, _, err := persistence.DecodeMatchingLayoutTarget(
		snapshot.Intent.LayoutTarget, snapshot.Intent.Targets[0].GroupID,
	)
	if err != nil {
		return nil, err
	}
	return MatchingLayoutRetrievalMembers(captures)
}
