package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

var ErrReceiptMissing = errors.New("matching acquisition receipt missing; replan required")

type AcquisitionAction uint8

const (
	Advance AcquisitionAction = iota + 1
	Park
	Recover
	StartHydration
	RouteRecordingBrowse
)

// AcquisitionStep describes one atomic transition. Only delivery owns the claim
// and can persist the phase together with its child operations.
type AcquisitionStep struct {
	Action         AcquisitionAction
	Phase          persistence.MatchingAcquisitionPhase
	Operations     []*persistence.Operation
	Discography    bool
	InitialPayload []byte
}

// Acquisition plans work from immutable receipts and captured metadata.
// Preparing operations does not dispatch them.
type Acquisition struct {
	Operations       OperationPreparer
	Canonical        CanonicalReader
	Recordings       RecordingCardsReader
	BrowseRecordings func(context.Context, persistence.MatchingCanonicalScope, []string, []string) error
	Read             func(context.Context, uuid.UUID, uuid.UUID) (*persistence.MatchingArtistResponse, error)
	Capture          func(context.Context, uuid.UUID, string) ([]persistence.MatchingAcquisitionCapturedMember, error)
	RetrievalCapture func(context.Context, persistence.MatchingAcquisitionSnapshot, uuid.UUID) ([]persistence.MatchingAcquisitionCapturedMember, error)
}

func (acquisition Acquisition) Next(ctx context.Context, snapshot persistence.MatchingAcquisitionSnapshot, runID uuid.UUID, recovering bool) (AcquisitionStep, error) {
	switch snapshot.Phase {
	case "admitted":
		return acquisition.startArtistBrowse(ctx, snapshot, runID, recovering)
	case "artist_card_lookup":
		return acquisition.advanceArtistCard(ctx, snapshot, runID)
	case persistence.MatchingAcquisitionArtistCatalogPage:
		return acquisition.advanceCatalogPage(ctx, snapshot, runID)
	case "artist_release_headers":
		return acquisition.advanceArtistReleaseHeaders(ctx, snapshot, runID)
	case persistence.MatchingAcquisitionReleaseHydration:
		return acquisition.hydrateArtistRecordings(ctx, snapshot, runID)
	default:
		return AcquisitionStep{}, fmt.Errorf("matching acquisition phase is unsupported")
	}
}

// ReadyForCalculation runs before the delivery checks failed dependency receipts.
func ReadyForCalculation(snapshot persistence.MatchingAcquisitionSnapshot) (bool, error) {
	if snapshot.Intent.SchemaVersion != 2 {
		return false, nil
	}
	switch snapshot.Phase {
	case persistence.MatchingAcquisitionArtistRecordingHydration:
		return true, nil
	case persistence.MatchingAcquisitionReleaseHydration:
		var phase struct {
			RankedReleaseIDs []string `json:"ranked_release_ids"`
		}
		if err := json.Unmarshal(snapshot.Input, &phase); err != nil {
			return false, fmt.Errorf("decode current artist shortlist: %w", err)
		}
		// Nonempty selections still need the acquisition step that starts
		// canonical recording hydration. [] explicitly selects no slots.
		return phase.RankedReleaseIDs != nil && len(phase.RankedReleaseIDs) == 0, nil
	default:
		return false, nil
	}
}

type artistCursor struct {
	CanonicalMode string    `json:"canonical_mode"`
	ArtistMBID    string    `json:"artist_mbid"`
	RequestID     uuid.UUID `json:"next_request_id"`
	CacheKey      string    `json:"next_cache_key"`
}

type discographyInput struct {
	ArtistMBID string `json:"artist_mbid"`
	Offset     int    `json:"offset"`
	Limit      int    `json:"limit"`
}

type discographyCursor struct {
	artistCursor
	ArtistRef    persistence.MatchingCanonicalEntityRef `json:"artist_ref"`
	NextOffset   int                                    `json:"next_offset"`
	Complete     bool                                   `json:"complete"`
	CatalogCount *int                                   `json:"catalog_count,omitempty"`
	ReleaseIDs   []string                               `json:"release_ids,omitempty"`
}

const (
	canonicalArtistMode       = "canonical_artist_v1"
	ArtistDiscographyPageSize = 100
)

func (acquisition Acquisition) startArtistBrowse(ctx context.Context, snapshot persistence.MatchingAcquisitionSnapshot, runID uuid.UUID, recovering bool) (AcquisitionStep, error) {
	var marker struct {
		CanonicalMode string `json:"canonical_mode"`
	}
	if json.Unmarshal(snapshot.Output, &marker) != nil || marker.CanonicalMode != canonicalArtistMode {
		return AcquisitionStep{}, fmt.Errorf("unsupported canonical artist mode")
	}
	if len(snapshot.Intent.InitialProviderInputs) != 1 || snapshot.Intent.InitialProviderInputs[0].Kind != "provider_artist_search" {
		return AcquisitionStep{}, fmt.Errorf("matching acquisition initial artist search is invalid")
	}
	initial := snapshot.Intent.InitialProviderInputs[0]
	response, err := acquisition.acceptedArtistResponse(ctx, runID, initial.OperationID, initial.Kind, initial.CacheKey)
	if err != nil {
		return AcquisitionStep{}, err
	}
	artistID, err := TopArtist(response.Payload)
	if err != nil {
		return AcquisitionStep{}, fmt.Errorf("%w: %w", ErrInvalidResponse, err)
	}
	if artistID == "" {
		input := json.RawMessage(initial.Input)
		output, _ := json.Marshal(map[string]string{"state": "waiting_policy", "reason": ArtistNoResults})
		phase := acquisitionPhase(snapshot.Revision+1, "waiting_policy", input, output, initial.OperationID, initial.CacheKey, response.Payload)
		return AcquisitionStep{Action: Recover, Phase: phase, InitialPayload: response.Payload}, nil
	}
	if recovering {
		return AcquisitionStep{}, ErrReceiptMissing
	}
	child, err := acquisition.Operations.PrepareOperation(ctx, "artist_lookup", artistID, 0, 0, false)
	if err != nil {
		return AcquisitionStep{}, err
	}
	if child == nil || child.ID == uuid.Nil || child.ProviderCacheKey == nil || *child.ProviderCacheKey != LookupKey("artist", artistID) {
		return AcquisitionStep{}, fmt.Errorf("prepared artist lookup has an invalid cache scope")
	}
	input, _ := json.Marshal(map[string]string{"artist_mbid": artistID})
	output, _ := json.Marshal(artistCursor{CanonicalMode: marker.CanonicalMode, ArtistMBID: artistID, RequestID: child.ID, CacheKey: *child.ProviderCacheKey})
	phase := acquisitionPhase(snapshot.Revision+1, "artist_card_lookup", input, output, initial.OperationID, initial.CacheKey, response.Payload)
	return AcquisitionStep{Action: Advance, Phase: phase, Operations: []*persistence.Operation{child}}, nil
}

func (acquisition Acquisition) advanceArtistCard(ctx context.Context, snapshot persistence.MatchingAcquisitionSnapshot, runID uuid.UUID) (AcquisitionStep, error) {
	var cursor artistCursor
	if err := json.Unmarshal(snapshot.Output, &cursor); err != nil {
		return AcquisitionStep{}, fmt.Errorf("decode artist card cursor: %w", err)
	}
	id, err := CanonicalMBID(cursor.ArtistMBID)
	if err != nil || id != cursor.ArtistMBID || cursor.CanonicalMode != canonicalArtistMode || cursor.RequestID == uuid.Nil || cursor.CacheKey != LookupKey("artist", id) {
		return AcquisitionStep{}, fmt.Errorf("artist card cursor is invalid")
	}
	response, err := acquisition.acceptedArtistResponse(ctx, runID, cursor.RequestID, "provider_artist_lookup", cursor.CacheKey)
	if err != nil {
		return AcquisitionStep{}, err
	}
	deps := response.Canonical
	if deps == nil || deps.SchemaVersion != persistence.MatchingCanonicalDependenciesSchemaVersion ||
		deps.Scope.ProviderSourceID == uuid.Nil || strings.TrimSpace(deps.Scope.ConfigurationIdentity) == "" ||
		len(deps.Entities) != 1 || len(deps.Discographies) != 0 ||
		deps.Entities[0].Kind != "artist" || deps.Entities[0].MBID != id ||
		deps.Entities[0].Absent || deps.Entities[0].ContentRevision <= 0 ||
		musicbrainz.ValidateLookupPayload("artist", id, response.Payload) != nil {
		return AcquisitionStep{}, fmt.Errorf("accepted artist card is invalid: %w", ErrInvalidResponse)
	}
	var artist struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(response.Payload, &artist); err != nil {
		return AcquisitionStep{}, fmt.Errorf("decode accepted artist card: %w", err)
	}
	capture, err := acquisition.Capture(ctx, runID, snapshot.Phase)
	if err != nil {
		return AcquisitionStep{}, err
	}
	fit, available, err := persistence.MatchingCapturedArtistFit(capture, artist.Name)
	if err != nil {
		return AcquisitionStep{}, err
	}
	if !available || fit < ArtistFitMinimum {
		output, _ := json.Marshal(map[string]string{"state": "waiting_policy", "reason": ArtistNotFit})
		return AcquisitionStep{Action: Park, Phase: acquisitionPhase(snapshot.Revision+1, "waiting_policy", snapshot.Input, output, cursor.RequestID, cursor.CacheKey, response.Payload)}, nil
	}
	child, err := acquisition.Operations.PrepareOperation(ctx, "artist_discography", id, 0, ArtistDiscographyPageSize, false)
	if err != nil {
		return AcquisitionStep{}, err
	}
	if child == nil || child.ID == uuid.Nil || child.ProviderCacheKey == nil || *child.ProviderCacheKey != ArtistDiscographyKey(id) {
		return AcquisitionStep{}, fmt.Errorf("prepared artist discography has an invalid cache scope")
	}
	input, _ := json.Marshal(discographyInput{ArtistMBID: id, Limit: ArtistDiscographyPageSize})
	next := cursor
	next.RequestID, next.CacheKey = child.ID, *child.ProviderCacheKey
	output, _ := json.Marshal(discographyCursor{artistCursor: next, ArtistRef: deps.Entities[0]})
	phase := acquisitionPhase(snapshot.Revision+1, persistence.MatchingAcquisitionArtistCatalogPage, input, output, cursor.RequestID, cursor.CacheKey, response.Payload)
	return AcquisitionStep{Action: Advance, Phase: phase, Operations: []*persistence.Operation{child}, Discography: true}, nil
}

func parseMatchingDiscography(payload []byte, artistID string) (*persistence.ArtistDiscographySnapshot, error) {
	var catalog persistence.ArtistDiscographySnapshot
	canonical, err := CanonicalMBID(artistID)
	if err != nil || canonical != artistID || json.Unmarshal(payload, &catalog) != nil ||
		catalog.Key.ArtistMBID != artistID || catalog.Key.ProviderSourceID == uuid.Nil ||
		catalog.Key.ConfigurationIdentity == "" || catalog.ContentRevision <= 0 || catalog.LastVerifiedAt.IsZero() ||
		catalog.ReleaseKeys == nil || catalog.ReleaseHints == nil || len(catalog.ReleaseKeys) != len(catalog.ReleaseHints) {
		return nil, fmt.Errorf("accepted artist discography is invalid: %w", ErrInvalidResponse)
	}
	if _, err := DiscographyHeaders(&catalog); err != nil {
		return nil, fmt.Errorf("accepted artist discography hints are invalid: %w", ErrInvalidResponse)
	}
	for i, id := range catalog.ReleaseKeys {
		canonical, err := CanonicalMBID(id)
		if err != nil || canonical != id || catalog.ReleaseHints[i].ReleaseID != id {
			return nil, fmt.Errorf("accepted artist discography membership is invalid: %w", ErrInvalidResponse)
		}
	}
	return &catalog, nil
}

func (acquisition Acquisition) advanceCatalogPage(ctx context.Context, snapshot persistence.MatchingAcquisitionSnapshot, runID uuid.UUID) (AcquisitionStep, error) {
	var prior discographyCursor
	if err := json.Unmarshal(snapshot.Output, &prior); err != nil || canonicalArtistCursor(prior.ArtistMBID, prior.NextOffset) != nil {
		return AcquisitionStep{}, fmt.Errorf("saved matching catalog cursor is invalid")
	}
	if prior.CanonicalMode != canonicalArtistMode {
		return AcquisitionStep{}, fmt.Errorf("unsupported canonical artist mode")
	}
	responseRequestID := prior.RequestID
	if responseRequestID == uuid.Nil || prior.CacheKey == "" {
		return AcquisitionStep{}, fmt.Errorf("saved matching catalog child descriptor is invalid")
	}
	cacheKey := ArtistDiscographyKey(prior.ArtistMBID)
	if cacheKey != prior.CacheKey || prior.NextOffset != 0 {
		return AcquisitionStep{}, fmt.Errorf("invalid artist discography request: %w", ErrReceiptMissing)
	}
	var inputCursor discographyInput
	if prior.CatalogCount != nil || len(prior.ReleaseIDs) != 0 ||
		json.Unmarshal(snapshot.Input, &inputCursor) != nil || inputCursor.ArtistMBID != prior.ArtistMBID ||
		inputCursor.Offset != 0 || inputCursor.Limit != ArtistDiscographyPageSize {
		return AcquisitionStep{}, fmt.Errorf("saved matching discography cursor is invalid")
	}
	response, err := acquisition.acceptedArtistResponse(ctx, runID, responseRequestID, "provider_artist_release_browse", cacheKey)
	if err != nil {
		return AcquisitionStep{}, err
	}
	catalog, err := parseMatchingDiscography(response.Payload, prior.ArtistMBID)
	if err != nil {
		return AcquisitionStep{}, err
	}
	return acquisition.startArtistReleaseHeaders(ctx, snapshot, catalog, prior.ArtistRef, responseRequestID, cacheKey, response.Payload)
}

func acquisitionPhase(revision int64, phase string, input, output []byte, requestID uuid.UUID, cacheKey string, payload []byte) persistence.MatchingAcquisitionPhase {
	digest := sha256.Sum256(payload)
	provenance, _ := json.Marshal([]ReleaseReceipt{{RequestID: requestID, CacheKey: cacheKey, PayloadSHA: fmt.Sprintf("%x", digest)}})
	return persistence.MatchingAcquisitionPhase{Revision: revision, Phase: phase, Input: input, Output: output, ResponseProvenance: provenance}
}

func canonicalArtistCursor(artist string, offset int) error {
	if _, err := CanonicalMBID(artist); err != nil || offset < 0 {
		return fmt.Errorf("invalid artist cursor")
	}
	return nil
}

// acceptedArtistResponse reads one immutable accepted response by its durable
// request identity. The cache key and kind are part of that identity: a receipt
// stored for another request or scope never substitutes for the requested step.
func (acquisition Acquisition) acceptedArtistResponse(
	ctx context.Context, runID, requestID uuid.UUID, kind, cacheKey string,
) (*persistence.MatchingArtistResponse, error) {
	response, err := acquisition.Read(ctx, runID, requestID)
	if err != nil {
		return nil, err
	}
	if response == nil {
		return nil, fmt.Errorf("accepted %s: %w", strings.TrimPrefix(kind, "provider_"), ErrReceiptMissing)
	}
	if len(response.Payload) == 0 {
		return nil, fmt.Errorf("accepted %s response is invalid", strings.TrimPrefix(kind, "provider_"))
	}
	if response.Kind != kind || response.CacheKey != cacheKey {
		return nil, fmt.Errorf("accepted %s response does not match its request", strings.TrimPrefix(kind, "provider_"))
	}
	return response, nil
}
