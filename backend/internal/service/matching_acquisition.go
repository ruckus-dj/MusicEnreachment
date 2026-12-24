package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
)

const matchingCatalogPageSize = 100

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
var ErrMatchingAcquisitionReceiptMissing = errors.New("matching acquisition receipt missing; replan required")

type matchingAcquisitionRepository interface {
	GetMatchingAcquisition(context.Context, uuid.UUID) (persistence.MatchingAcquisitionSnapshot, bool, error)
	AdvanceMatchingAcquisitionForDelivery(context.Context, persistence.RiverInserter, uuid.UUID, int, int64, persistence.MatchingDeliveryClaim, int64, persistence.MatchingAcquisitionPhase, []persistence.MatchingProviderRequest) (bool, error)
	ParkMatchingAcquisitionForDelivery(context.Context, uuid.UUID, int, int64, persistence.MatchingDeliveryClaim, int64, persistence.MatchingAcquisitionPhase) (bool, error)
}

type matchingAcquisitionDeliveryCurrentChecker interface {
	IsMatchingDeliveryCurrent(context.Context, uuid.UUID, int, int64, persistence.MatchingDeliveryClaim) (bool, error)
}

type matchingAcquisitionProvider interface {
	PrepareOperation(context.Context, string, string, int, int, bool) (*persistence.Operation, error)
}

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

// MatchingAcquisitionService advances only from accepted cached provider
// responses. It never performs network I/O inside a matching delivery.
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
	if snapshot.Intent.SchemaVersion != 2 {
		return false, false, nil
	}
	switch snapshot.Phase {
	case persistence.MatchingAcquisitionArtistRecordingHydration:
	case persistence.MatchingAcquisitionReleaseHydration:
		var phase struct {
			RankedReleaseIDs []string `json:"ranked_release_ids"`
		}
		if err := json.Unmarshal(snapshot.Input, &phase); err != nil {
			return false, true, fmt.Errorf("decode current artist shortlist: %w", err)
		}
		// Nonempty selections still need the acquisition step that starts
		// canonical recording hydration. [] explicitly selects no slots.
		if phase.RankedReleaseIDs == nil || len(phase.RankedReleaseIDs) != 0 {
			return false, false, nil
		}
	default:
		return false, false, nil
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

func (acquisition *MatchingAcquisitionService) Advance(ctx context.Context, runID uuid.UUID, attempt int, riverJobID int64, claim persistence.MatchingDeliveryClaim) (bool, bool, error) {
	return acquisition.AdvanceDelivery(ctx, runID, attempt, riverJobID, claim, 0)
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
	if snapshot.Phase == persistence.MatchingAcquisitionReleaseHydration {
		return acquisition.hydrateArtistRecordings(ctx, snapshot, runID, attempt, riverJobID, claim)
	}
	if snapshot.Phase == "admitted" {
		return acquisition.startArtistBrowse(ctx, snapshot, runID, attempt, riverJobID, claim, recoveryVersion)
	}
	if snapshot.Phase == "artist_card_lookup" {
		return acquisition.advanceArtistCard(ctx, snapshot, runID, attempt, riverJobID, claim)
	}
	if snapshot.Phase == "artist_release_headers" {
		return acquisition.advanceArtistReleaseHeaders(ctx, snapshot, runID, attempt, riverJobID, claim)
	}
	if snapshot.Phase != persistence.MatchingAcquisitionArtistCatalogPage {
		return false, true, fmt.Errorf("matching acquisition phase is unsupported")
	}
	return acquisition.advanceCatalogPage(ctx, snapshot, runID, attempt, riverJobID, claim)
}

func (acquisition *MatchingAcquisitionService) hydrateArtistRecordings(ctx context.Context, snapshot persistence.MatchingAcquisitionSnapshot, runID uuid.UUID, attempt int, riverJobID int64, claim persistence.MatchingDeliveryClaim) (bool, bool, error) {
	provider := mbcatalog.Catalog{Artist: &mbcatalog.ArtistHydration{Input: snapshot.Input, Output: snapshot.Output, RunID: runID, Read: acquisition.acceptedArtistResponse}}
	candidates, err := runCatalog(ctx, provider, snapshot.Intent.CapturedMembers, domain.CacheOnly)
	if err != nil {
		return false, true, err
	}
	required, err := persistence.MatchingRequiredRecordingIDs(candidates.Snapshot.Releases)
	if err != nil {
		return false, true, fmt.Errorf("selected release recording identities are invalid: %w", ErrInvalidMatchingAcquisitionResponse)
	}
	reader, ok := acquisition.repository.(matchingRequiredRecordingCardsReader)
	if !ok {
		return false, true, fmt.Errorf("matching artist recording cards reader is unavailable")
	}
	_, missing, err := reader.ReadMatchingRequiredRecordingCards(ctx, candidates.CanonicalDependencies.Scope, required)
	if err != nil {
		return false, true, err
	}
	return acquisition.startArtistRecordingHydration(ctx, snapshot, runID, attempt, riverJobID, claim, candidates.Hydration, candidates.Receipts, missing)
}

// acceptedArtistResponse reads one immutable accepted response by its durable
// request identity. The cache key and kind are part of that identity: a receipt
// stored for another request or scope never substitutes for the requested step.
func (acquisition *MatchingAcquisitionService) acceptedArtistResponse(
	ctx context.Context, runID, requestID uuid.UUID, kind, cacheKey string,
) (*persistence.MatchingArtistResponse, error) {
	reader, ok := acquisition.repository.(matchingArtistResponseReader)
	if !ok {
		return nil, fmt.Errorf("matching artist response reader is unavailable")
	}
	response, err := reader.GetMatchingArtistResponse(ctx, runID, requestID)
	if err != nil {
		return nil, err
	}
	if response == nil {
		return nil, fmt.Errorf("accepted %s: %w", strings.TrimPrefix(kind, "provider_"), ErrMatchingAcquisitionReceiptMissing)
	}
	if len(response.Payload) == 0 {
		return nil, fmt.Errorf("accepted %s response is invalid", strings.TrimPrefix(kind, "provider_"))
	}
	if response.Kind != kind || response.CacheKey != cacheKey {
		return nil, fmt.Errorf("accepted %s response does not match its request", strings.TrimPrefix(kind, "provider_"))
	}
	return response, nil
}

func (acquisition *MatchingAcquisitionService) startArtistBrowse(ctx context.Context, snapshot persistence.MatchingAcquisitionSnapshot, runID uuid.UUID, attempt int, riverJobID int64, claim persistence.MatchingDeliveryClaim, recoveryVersion int) (bool, bool, error) {
	var marker struct {
		CanonicalMode string `json:"canonical_mode"`
	}
	if json.Unmarshal(snapshot.Output, &marker) != nil || marker.CanonicalMode != "canonical_artist_v1" {
		return false, true, fmt.Errorf("unsupported canonical artist mode")
	}
	if len(snapshot.Intent.InitialProviderInputs) != 1 || snapshot.Intent.InitialProviderInputs[0].Kind != "provider_artist_search" {
		return false, true, fmt.Errorf("matching acquisition initial artist search is invalid")
	}
	initial := snapshot.Intent.InitialProviderInputs[0]
	response, err := acquisition.acceptedArtistResponse(ctx, runID, initial.OperationID, initial.Kind, initial.CacheKey)
	if err != nil {
		return false, true, err
	}
	artistID, err := mbcatalog.TopArtist(response.Payload)
	if err != nil {
		return false, true, fmt.Errorf("%w: %w", ErrInvalidMatchingAcquisitionResponse, err)
	}
	if artistID == "" {
		input := json.RawMessage(initial.Input)
		output, _ := json.Marshal(map[string]string{"state": "waiting_policy", "reason": "artist_search_no_results"})
		phase := acquisitionPhase(snapshot.Revision+1, "waiting_policy", input, output, initial.OperationID, initial.CacheKey, response.Payload)
		changed, err := acquisition.routeRecovery(ctx, snapshot, runID, attempt, riverJobID, claim, phase, response.Payload, recoveryVersion)
		return changed, true, err
	}
	if recoveryVersion != 0 {
		return false, true, ErrMatchingAcquisitionReceiptMissing
	}
	child, err := acquisition.providers.PrepareOperation(ctx, "artist_lookup", artistID, 0, 0, false)
	if err != nil {
		return false, true, err
	}
	if child == nil || child.ID == uuid.Nil || child.ProviderCacheKey == nil || *child.ProviderCacheKey != "artist-lookup:"+artistID {
		return false, true, fmt.Errorf("prepared artist lookup has an invalid cache scope")
	}
	input, _ := json.Marshal(map[string]string{"artist_mbid": artistID})
	output, _ := json.Marshal(map[string]any{"canonical_mode": marker.CanonicalMode, "artist_mbid": artistID, "next_request_id": child.ID, "next_cache_key": *child.ProviderCacheKey})
	changed, err := acquisition.repository.AdvanceMatchingAcquisitionForDelivery(ctx, acquisition.river, runID, attempt, riverJobID, claim, snapshot.Revision,
		acquisitionPhase(snapshot.Revision+1, "artist_card_lookup", input, output, initial.OperationID, initial.CacheKey, response.Payload),
		[]persistence.MatchingProviderRequest{{Operation: child, Args: ProviderFetchOperationArgs{OperationID: child.ID}}})
	return changed, true, err
}

func (acquisition *MatchingAcquisitionService) advanceArtistCard(ctx context.Context, snapshot persistence.MatchingAcquisitionSnapshot, runID uuid.UUID, attempt int, riverJobID int64, claim persistence.MatchingDeliveryClaim) (bool, bool, error) {
	var cursor struct {
		CanonicalMode string    `json:"canonical_mode"`
		ArtistMBID    string    `json:"artist_mbid"`
		RequestID     uuid.UUID `json:"next_request_id"`
		CacheKey      string    `json:"next_cache_key"`
	}
	if err := json.Unmarshal(snapshot.Output, &cursor); err != nil {
		return false, true, fmt.Errorf("decode artist card cursor: %w", err)
	}
	id, err := mbcatalog.CanonicalMBID(cursor.ArtistMBID)
	if err != nil || id != cursor.ArtistMBID || cursor.CanonicalMode != "canonical_artist_v1" || cursor.RequestID == uuid.Nil || cursor.CacheKey != "artist-lookup:"+id {
		return false, true, fmt.Errorf("artist card cursor is invalid")
	}
	response, err := acquisition.acceptedArtistResponse(ctx, runID, cursor.RequestID, "provider_artist_lookup", cursor.CacheKey)
	if err != nil {
		return false, true, err
	}
	deps := response.Canonical
	if deps == nil || deps.SchemaVersion != persistence.MatchingCanonicalDependenciesSchemaVersion ||
		deps.Scope.ProviderSourceID == uuid.Nil || strings.TrimSpace(deps.Scope.ConfigurationIdentity) == "" ||
		len(deps.Entities) != 1 || len(deps.Discographies) != 0 ||
		deps.Entities[0].Kind != "artist" || deps.Entities[0].MBID != id ||
		deps.Entities[0].Absent || deps.Entities[0].ContentRevision <= 0 ||
		musicbrainz.ValidateLookupPayload("artist", id, response.Payload) != nil {
		return false, true, fmt.Errorf("accepted artist card is invalid: %w", ErrInvalidMatchingAcquisitionResponse)
	}
	var artist struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(response.Payload, &artist); err != nil {
		return false, true, fmt.Errorf("decode accepted artist card: %w", err)
	}
	capture, err := acquisition.validatedCapture(ctx, runID, snapshot.Phase)
	if err != nil {
		return false, true, err
	}
	fit, available, err := MatchingArtistFit(capture, artist.Name)
	if err != nil {
		return false, true, err
	}
	if !available || fit < mbcatalog.ArtistFitMinimum {
		output, _ := json.Marshal(map[string]string{"state": "waiting_policy", "reason": "artist_not_fit"})
		changed, err := acquisition.repository.ParkMatchingAcquisitionForDelivery(ctx, runID, attempt, riverJobID, claim, snapshot.Revision,
			acquisitionPhase(snapshot.Revision+1, "waiting_policy", snapshot.Input, output, cursor.RequestID, cursor.CacheKey, response.Payload))
		return changed, true, err
	}
	child, err := acquisition.providers.PrepareOperation(ctx, "artist_discography", id, 0, matchingCatalogPageSize, false)
	if err != nil {
		return false, true, err
	}
	if child == nil || child.ID == uuid.Nil || child.ProviderCacheKey == nil || *child.ProviderCacheKey != "artist-discography:"+id {
		return false, true, fmt.Errorf("prepared artist discography has an invalid cache scope")
	}
	input, _ := json.Marshal(map[string]any{"artist_mbid": id, "offset": 0, "limit": matchingCatalogPageSize})
	output, _ := json.Marshal(map[string]any{"canonical_mode": cursor.CanonicalMode, "artist_mbid": id, "artist_ref": deps.Entities[0], "next_offset": 0, "complete": false, "next_request_id": child.ID, "next_cache_key": *child.ProviderCacheKey})
	changed, err := acquisition.repository.AdvanceMatchingAcquisitionForDelivery(ctx, acquisition.river, runID, attempt, riverJobID, claim, snapshot.Revision,
		acquisitionPhase(snapshot.Revision+1, persistence.MatchingAcquisitionArtistCatalogPage, input, output, cursor.RequestID, cursor.CacheKey, response.Payload),
		[]persistence.MatchingProviderRequest{{Operation: child, Args: ProviderFetchOperationArgs{OperationID: child.ID, Discography: true}}})
	return changed, true, err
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
		snapshot.Intent.LayoutTarget, snapshot.Intent.Targets[0].GroupID, MatchingLayoutPolicyVersion,
	)
	if err != nil {
		return nil, err
	}
	return MatchingLayoutRetrievalMembers(captures)
}

func parseMatchingDiscography(payload []byte, artistID string) (*persistence.ArtistDiscographySnapshot, map[string]MatchingRetrievalCandidate, error) {
	var catalog persistence.ArtistDiscographySnapshot
	canonical, err := mbcatalog.CanonicalMBID(artistID)
	if err != nil || canonical != artistID || json.Unmarshal(payload, &catalog) != nil ||
		catalog.Key.ArtistMBID != artistID || catalog.Key.ProviderSourceID == uuid.Nil ||
		catalog.Key.ConfigurationIdentity == "" || catalog.ContentRevision <= 0 || catalog.LastVerifiedAt.IsZero() ||
		catalog.ReleaseKeys == nil || catalog.ReleaseHints == nil || len(catalog.ReleaseKeys) != len(catalog.ReleaseHints) {
		return nil, nil, fmt.Errorf("accepted artist discography is invalid: %w", ErrInvalidMatchingAcquisitionResponse)
	}
	headers, err := mbcatalog.DiscographyHeaders(&catalog)
	if err != nil {
		return nil, nil, fmt.Errorf("accepted artist discography hints are invalid: %w", ErrInvalidMatchingAcquisitionResponse)
	}
	candidates := make(map[string]MatchingRetrievalCandidate, len(headers))
	for i, header := range headers {
		id, err := mbcatalog.CanonicalMBID(catalog.ReleaseKeys[i])
		if err != nil || id != catalog.ReleaseKeys[i] || catalog.ReleaseHints[i].ReleaseID != id {
			return nil, nil, fmt.Errorf("accepted artist discography membership is invalid: %w", ErrInvalidMatchingAcquisitionResponse)
		}
		if _, exists := candidates[id]; exists {
			return nil, nil, fmt.Errorf("accepted artist discography contains duplicate releases: %w", ErrInvalidMatchingAcquisitionResponse)
		}
		candidates[id] = header.MatchingRetrievalCandidate
	}
	return &catalog, candidates, nil
}

func (acquisition *MatchingAcquisitionService) advanceCatalogPage(ctx context.Context, snapshot persistence.MatchingAcquisitionSnapshot, runID uuid.UUID, attempt int, riverJobID int64, claim persistence.MatchingDeliveryClaim) (bool, bool, error) {
	var prior struct {
		CanonicalMode string                                 `json:"canonical_mode"`
		ArtistRef     persistence.MatchingCanonicalEntityRef `json:"artist_ref"`
		ArtistMBID    string                                 `json:"artist_mbid"`
		NextOffset    int                                    `json:"next_offset"`
		CatalogCount  *int                                   `json:"catalog_count"`
		ReleaseIDs    []string                               `json:"release_ids"`
		RequestID     uuid.UUID                              `json:"next_request_id"`
		CacheKey      string                                 `json:"next_cache_key"`
	}
	if err := json.Unmarshal(snapshot.Output, &prior); err != nil || canonicalArtistCursor(prior.ArtistMBID, prior.NextOffset) != nil {
		return false, true, fmt.Errorf("saved matching catalog cursor is invalid")
	}
	responseRequestID := prior.RequestID
	if responseRequestID == uuid.Nil || prior.CacheKey == "" {
		return false, true, fmt.Errorf("saved matching catalog child descriptor is invalid")
	}
	cacheKey := "artist-discography:" + prior.ArtistMBID
	if cacheKey != prior.CacheKey || prior.NextOffset != 0 {
		return false, true, fmt.Errorf("invalid artist discography request: %w", ErrMatchingAcquisitionReceiptMissing)
	}
	var inputCursor struct {
		ArtistMBID string `json:"artist_mbid"`
		Offset     int    `json:"offset"`
		Limit      int    `json:"limit"`
	}
	if prior.CatalogCount != nil || len(prior.ReleaseIDs) != 0 ||
		json.Unmarshal(snapshot.Input, &inputCursor) != nil || inputCursor.ArtistMBID != prior.ArtistMBID ||
		inputCursor.Offset != 0 || inputCursor.Limit != matchingCatalogPageSize {
		return false, true, fmt.Errorf("saved matching discography cursor is invalid")
	}
	response, err := acquisition.acceptedArtistResponse(ctx, runID, responseRequestID, "provider_artist_release_browse", cacheKey)
	if err != nil {
		return false, true, err
	}
	catalog, _, err := parseMatchingDiscography(response.Payload, prior.ArtistMBID)
	if err != nil {
		return false, true, err
	}
	if prior.CanonicalMode != "canonical_artist_v1" {
		return false, true, fmt.Errorf("unsupported canonical artist mode")
	}
	for range 3 {
		changed, acquired, err := acquisition.startArtistReleaseHeaders(ctx, snapshot, runID, attempt, riverJobID, claim, catalog, prior.ArtistRef, responseRequestID, cacheKey, response.Payload)
		if !errors.Is(err, persistence.ErrMatchingArtistHeaderInputsChanged) {
			return changed, acquired, err
		}
		// Admission rolled back before consuming this delivery. Re-read the
		// current cards and rebuild the wave using the same receipt and claim.
		if err := ctx.Err(); err != nil {
			return false, true, err
		}
	}
	return false, true, persistence.ErrMatchingArtistHeaderInputsChanged
}

func acquisitionPhase(revision int64, phase string, input, output []byte, requestID uuid.UUID, cacheKey string, payload []byte) persistence.MatchingAcquisitionPhase {
	digest := sha256.Sum256(payload)
	provenance, _ := json.Marshal([]map[string]any{{"request_id": requestID, "cache_key": cacheKey, "payload_sha256": fmt.Sprintf("%x", digest[:])}})
	return persistence.MatchingAcquisitionPhase{Revision: revision, Phase: phase, Input: input, Output: output, ResponseProvenance: provenance}
}

func canonicalArtistCursor(artist string, offset int) error {
	if _, err := mbcatalog.CanonicalMBID(artist); err != nil || offset < 0 {
		return fmt.Errorf("invalid artist cursor")
	}
	return nil
}
