package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

// RecordingBrowseReleases estimates the wave without reserving or fetching cards.
func RecordingBrowseReleases(layouts []catalogdb.MatchingRelease, missing []string) []string {
	batches, _ := planRecordingRequests(layouts, missing)
	var releases []string
	for _, batch := range batches {
		releases = append(releases, batch.releaseMBID)
	}
	return releases
}

type RecordingCardsReader interface {
	ReadMatchingRequiredRecordingCards(context.Context, persistence.MatchingCanonicalScope, []string) (persistence.MatchingCanonicalDependencies, []string, error)
}

func (acquisition Acquisition) hydrateArtistRecordings(ctx context.Context, snapshot persistence.MatchingAcquisitionSnapshot, runID uuid.UUID) (AcquisitionStep, error) {
	artist := ArtistHydration{Input: snapshot.Input, Output: snapshot.Output, RunID: runID, Read: acquisition.acceptedArtistResponse}
	candidates, err := artist.candidates(ctx)
	if err != nil {
		return AcquisitionStep{}, err
	}
	required, err := persistence.MatchingRequiredRecordingIDs(candidates.Releases)
	if err != nil {
		return AcquisitionStep{}, fmt.Errorf("selected release recording identities are invalid: %w", ErrInvalidResponse)
	}
	reader := acquisition.Recordings
	if reader == nil {
		return AcquisitionStep{}, fmt.Errorf("matching artist recording cards reader is unavailable")
	}
	_, missing, err := reader.ReadMatchingRequiredRecordingCards(ctx, candidates.CanonicalDependencies.Scope, required)
	if err != nil {
		return AcquisitionStep{}, err
	}
	// A redelivered browse may now have just one outstanding target.
	// Check its durable probe before admitting any direct lookups.
	if releases := RecordingBrowseReleases(candidates.Releases, missing); len(releases) != 0 || acquisition.BrowseRecordings != nil && len(missing) > 0 {
		if acquisition.BrowseRecordings == nil {
			return AcquisitionStep{Action: RouteRecordingBrowse}, nil
		}
		scope := candidates.CanonicalDependencies.Scope
		if err := acquisition.BrowseRecordings(ctx, scope, releases, missing); err != nil {
			return AcquisitionStep{}, err
		}
		_, missing, err = reader.ReadMatchingRequiredRecordingCards(ctx, scope, required)
		if err != nil {
			return AcquisitionStep{}, err
		}
	}
	lookups := make([]persistence.MatchingRecordingLookup, 0, len(missing))
	operations, err := PrepareHydration(ctx, acquisition.Operations, nil, missing)
	if err != nil {
		return AcquisitionStep{}, err
	}
	for i, child := range operations {
		id := missing[i]
		lookups = append(lookups, persistence.MatchingRecordingLookup{RecordingID: id, RequestID: child.ID})
	}
	candidates.Hydration.RecordingLookups = &lookups
	encodedOutput, err := json.Marshal(candidates.Hydration)
	if err != nil {
		return AcquisitionStep{}, err
	}
	encodedProvenance, err := json.Marshal(candidates.Receipts)
	if err != nil {
		return AcquisitionStep{}, err
	}
	phase := persistence.MatchingAcquisitionPhase{Revision: snapshot.Revision + 1, Phase: persistence.MatchingAcquisitionArtistRecordingHydration,
		Input: snapshot.Input, Output: encodedOutput, ResponseProvenance: encodedProvenance}
	return AcquisitionStep{Action: Advance, Phase: phase, Operations: operations}, nil
}

type artistHeaderWave struct {
	CanonicalMode   string                                      `json:"canonical_mode"`
	ArtistMBID      string                                      `json:"artist_mbid"`
	ArtistRef       persistence.MatchingCanonicalEntityRef      `json:"artist_ref"`
	DiscographyRef  persistence.MatchingCanonicalDiscographyRef `json:"discography_ref"`
	CatalogRequest  uuid.UUID                                   `json:"catalog_request_id"`
	CatalogCacheKey string                                      `json:"catalog_cache_key"`
	Lookups         []persistence.MatchingArtistReleaseLookup   `json:"lookups"`
}

func (acquisition Acquisition) canonicalArtistSnapshot(ctx context.Context, catalog *persistence.ArtistDiscographySnapshot, artistRef persistence.MatchingCanonicalEntityRef) (persistence.MatchingCanonicalData, error) {
	reader := acquisition.Canonical
	if reader == nil {
		return persistence.MatchingCanonicalData{}, fmt.Errorf("matching canonical data reader is unavailable")
	}
	return ArtistSnapshot(ctx, reader, catalog, artistRef)
}

func (acquisition Acquisition) startArtistReleaseHeaders(ctx context.Context, snapshot persistence.MatchingAcquisitionSnapshot, catalog *persistence.ArtistDiscographySnapshot, artistRef persistence.MatchingCanonicalEntityRef, requestID uuid.UUID, cacheKey string, payload []byte) (AcquisitionStep, error) {
	data, err := acquisition.canonicalArtistSnapshot(ctx, catalog, artistRef)
	if err != nil {
		return AcquisitionStep{}, err
	}
	if len(catalog.ReleaseKeys) == 0 {
		output, _ := json.Marshal(map[string]string{"state": "waiting_policy", "reason": CatalogNoResults})
		return AcquisitionStep{Action: Park, Phase: acquisitionPhase(snapshot.Revision+1, "waiting_policy", snapshot.Output, output, requestID, cacheKey, payload)}, nil
	}
	membership := releaseMembership(catalog.ReleaseKeys)
	missing := make([]string, 0, len(data.Missing))
	for _, key := range data.Missing {
		if key.Kind != "release" || !membership[key.MBID] {
			return AcquisitionStep{}, fmt.Errorf("canonical artist snapshot has invalid missing keys")
		}
		missing = append(missing, key.MBID)
	}
	sort.Strings(missing)
	if len(slices.Compact(missing)) != len(missing) {
		return AcquisitionStep{}, fmt.Errorf("canonical artist snapshot repeats missing keys")
	}
	operations, err := PrepareHydration(ctx, acquisition.Operations, missing, nil)
	if err != nil {
		return AcquisitionStep{}, err
	}
	wave := artistHeaderWave{CanonicalMode: canonicalArtistMode, ArtistMBID: catalog.Key.ArtistMBID, ArtistRef: artistRef,
		DiscographyRef: data.Dependencies.Discographies[0], CatalogRequest: requestID, CatalogCacheKey: cacheKey, Lookups: releaseLookups(missing, operations)}
	output, _ := json.Marshal(wave)
	return AcquisitionStep{Action: Advance, Phase: acquisitionPhase(snapshot.Revision+1, "artist_release_headers", snapshot.Output, output, requestID, cacheKey, payload), Operations: operations}, nil
}

func releaseMembership(ids []string) map[string]bool {
	membership := make(map[string]bool, len(ids))
	for _, id := range ids {
		membership[id] = true
	}
	return membership
}

func releaseLookups(ids []string, operations []*persistence.Operation) []persistence.MatchingArtistReleaseLookup {
	lookups := make([]persistence.MatchingArtistReleaseLookup, len(ids))
	for i, op := range operations {
		lookups[i] = persistence.MatchingArtistReleaseLookup{ReleaseID: ids[i], RequestID: op.ID, CacheKey: *op.ProviderCacheKey}
	}
	return lookups
}

func (acquisition Acquisition) advanceArtistReleaseHeaders(ctx context.Context, snapshot persistence.MatchingAcquisitionSnapshot, runID uuid.UUID) (AcquisitionStep, error) {
	var wave artistHeaderWave
	if json.Unmarshal(snapshot.Output, &wave) != nil || wave.CanonicalMode != canonicalArtistMode ||
		wave.CatalogRequest == uuid.Nil || wave.CatalogCacheKey != ArtistDiscographyKey(wave.ArtistMBID) {
		return AcquisitionStep{}, fmt.Errorf("saved artist header wave is invalid")
	}
	response, err := acquisition.acceptedArtistResponse(ctx, runID, wave.CatalogRequest, "provider_artist_release_browse", wave.CatalogCacheKey)
	if err != nil {
		return AcquisitionStep{}, err
	}
	catalog, err := parseMatchingDiscography(response.Payload, wave.ArtistMBID)
	if err != nil {
		return AcquisitionStep{}, err
	}
	if wave.DiscographyRef != (persistence.MatchingCanonicalDiscographyRef{ArtistMBID: wave.ArtistMBID, ContentRevision: catalog.ContentRevision}) {
		return AcquisitionStep{}, fmt.Errorf("saved artist discography reference is invalid")
	}
	var prior discographyCursor
	if json.Unmarshal(snapshot.Input, &prior) != nil || prior.CanonicalMode != wave.CanonicalMode ||
		prior.ArtistMBID != wave.ArtistMBID || prior.ArtistRef != wave.ArtistRef ||
		prior.RequestID != wave.CatalogRequest || prior.CacheKey != wave.CatalogCacheKey {
		return AcquisitionStep{}, fmt.Errorf("saved artist header wave cursor is invalid")
	}
	membership := releaseMembership(catalog.ReleaseKeys)
	headerDeps := make([]persistence.MatchingCanonicalDependencies, 0, len(wave.Lookups)+1)
	for i, lookup := range wave.Lookups {
		if lookup.RequestID == uuid.Nil || lookup.CacheKey != LookupKey("release", lookup.ReleaseID) ||
			!membership[lookup.ReleaseID] || (i > 0 && wave.Lookups[i-1].ReleaseID >= lookup.ReleaseID) {
			return AcquisitionStep{}, fmt.Errorf("saved artist header lookup is invalid")
		}
		receipt, err := acquisition.Read(ctx, runID, lookup.RequestID)
		if err != nil {
			return AcquisitionStep{}, err
		}
		if receipt == nil {
			return AcquisitionStep{}, fmt.Errorf("accepted artist header: %w", ErrReceiptMissing)
		}
		if receipt.Kind != "provider_release_lookup" || receipt.CacheKey != lookup.CacheKey || receipt.Role != "canonical_header" ||
			len(receipt.Payload) != 0 || receipt.Revision != nil || receipt.Projection != nil || receipt.Canonical == nil ||
			len(receipt.Canonical.Entities) != 1 || len(receipt.Canonical.Discographies) != 0 ||
			receipt.Canonical.Entities[0].Kind != "release" || receipt.Canonical.Entities[0].MBID != lookup.ReleaseID {
			return AcquisitionStep{}, fmt.Errorf("accepted artist header receipt is invalid")
		}
		headerDeps = append(headerDeps, *receipt.Canonical)
	}
	data, err := acquisition.canonicalArtistSnapshot(ctx, catalog, wave.ArtistRef)
	if err != nil {
		return AcquisitionStep{}, err
	}
	if len(data.Missing) != 0 || len(catalog.ReleaseKeys) == 0 {
		return AcquisitionStep{}, fmt.Errorf("canonical artist release headers are incomplete")
	}
	headerDeps = append(headerDeps, data.Dependencies)
	if _, err := persistence.MergeMatchingCanonicalDependencies(headerDeps...); err != nil {
		return AcquisitionStep{}, fmt.Errorf("canonical artist headers changed: %w: %w", ErrReceiptMissing, err)
	}
	capture, err := acquisition.RetrievalCapture(ctx, snapshot, runID)
	if err != nil {
		return AcquisitionStep{}, err
	}
	ranked, err := RankDiscography(capture, catalog.ReleaseKeys, data.Entities)
	if err != nil {
		return AcquisitionStep{}, err
	}
	sorted := slices.Clone(ranked)
	sort.Strings(sorted)
	operations, err := PrepareHydration(ctx, acquisition.Operations, sorted, nil)
	if err != nil {
		return AcquisitionStep{}, err
	}
	input, _ := json.Marshal(struct {
		CanonicalMode    string                                    `json:"canonical_mode"`
		Dependencies     persistence.MatchingCanonicalDependencies `json:"canonical_dependencies"`
		RankedReleaseIDs []string                                  `json:"ranked_release_ids"`
	}{wave.CanonicalMode, data.Dependencies, ranked})
	output, _ := json.Marshal(persistence.MatchingArtistHydrationOutput{CanonicalMode: wave.CanonicalMode, Lookups: releaseLookups(sorted, operations)})
	phase := persistence.MatchingAcquisitionPhase{Revision: snapshot.Revision + 1, Phase: persistence.MatchingAcquisitionReleaseHydration, Input: input, Output: output, ResponseProvenance: json.RawMessage("[]")}
	return AcquisitionStep{Action: StartHydration, Phase: phase, Operations: operations}, nil
}
