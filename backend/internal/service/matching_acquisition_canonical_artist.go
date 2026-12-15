package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type matchingCanonicalDataReader interface {
	ReadCanonicalMatchingData(context.Context, persistence.MatchingCanonicalScope, []persistence.MatchingCanonicalKey, []string) (persistence.MatchingCanonicalData, error)
}

func (service *ProviderFetchService) ReadCanonicalMatchingData(ctx context.Context, scope persistence.MatchingCanonicalScope, keys []persistence.MatchingCanonicalKey, artists []string) (persistence.MatchingCanonicalData, error) {
	if service.cache == nil {
		return persistence.MatchingCanonicalData{}, fmt.Errorf("matching canonical data reader is unavailable")
	}
	return service.cache.ReadCanonicalMatchingData(ctx, scope, keys, artists)
}

type artistHeaderLookup struct {
	ReleaseID string    `json:"release_id"`
	RequestID uuid.UUID `json:"request_id"`
	CacheKey  string    `json:"cache_key"`
}

type matchingRequiredRecordingCardsReader interface {
	ReadMatchingRequiredRecordingCards(context.Context, persistence.MatchingCanonicalScope, []string) (persistence.MatchingCanonicalDependencies, []string, error)
}

type matchingArtistReleaseReceipt struct {
	RequestID  uuid.UUID `json:"request_id"`
	CacheKey   string    `json:"cache_key"`
	PayloadSHA string    `json:"payload_sha256"`
}

func (acquisition *MatchingAcquisitionService) startArtistRecordingHydration(ctx context.Context, snapshot persistence.MatchingAcquisitionSnapshot,
	runID uuid.UUID, attempt int, riverJobID int64, claim persistence.MatchingDeliveryClaim,
	output persistence.MatchingArtistHydrationOutput, provenance []matchingArtistReleaseReceipt, missing []string,
) (bool, bool, error) {
	children := make([]persistence.MatchingProviderRequest, 0, len(missing))
	lookups := make([]persistence.MatchingRecordingLookup, 0, len(missing))
	for _, id := range missing {
		child, err := acquisition.providers.PrepareOperation(ctx, "recording_lookup", id, 0, 0, false)
		if err != nil {
			return false, true, err
		}
		if child == nil || child.ID == uuid.Nil || child.ProviderCacheKey == nil || *child.ProviderCacheKey != "recording-lookup:"+id {
			return false, true, fmt.Errorf("prepared recording lookup has an invalid cache scope")
		}
		children = append(children, persistence.MatchingProviderRequest{Operation: child, Args: ProviderFetchOperationArgs{OperationID: child.ID}})
		lookups = append(lookups, persistence.MatchingRecordingLookup{RecordingID: id, RequestID: child.ID})
	}
	output.RecordingLookups = &lookups
	encodedOutput, err := json.Marshal(output)
	if err != nil {
		return false, true, err
	}
	encodedProvenance, err := json.Marshal(provenance)
	if err != nil {
		return false, true, err
	}
	phase := persistence.MatchingAcquisitionPhase{Revision: snapshot.Revision + 1, Phase: persistence.MatchingAcquisitionArtistRecordingHydration,
		Input: snapshot.Input, Output: encodedOutput, ResponseProvenance: encodedProvenance}
	changed, err := acquisition.repository.AdvanceMatchingAcquisitionForDelivery(ctx, acquisition.river, runID, attempt, riverJobID, claim, snapshot.Revision, phase, children)
	return changed, true, err
}

type artistHeaderWave struct {
	CanonicalMode   string                                      `json:"canonical_mode"`
	ArtistMBID      string                                      `json:"artist_mbid"`
	ArtistRef       persistence.MatchingCanonicalEntityRef      `json:"artist_ref"`
	DiscographyRef  persistence.MatchingCanonicalDiscographyRef `json:"discography_ref"`
	CatalogRequest  uuid.UUID                                   `json:"catalog_request_id"`
	CatalogCacheKey string                                      `json:"catalog_cache_key"`
	Lookups         []artistHeaderLookup                        `json:"lookups"`
}

// Selected receipts retain the full projection; header-only receipts cannot
// authorize release hydration even if they refer to the same cache key.
func canonicalSelectedReleaseDependencies(id string, receipt *persistence.MatchingArtistResponse) (*persistence.MatchingCanonicalDependencies, error) {
	if receipt == nil || receipt.Kind != "provider_release_lookup" || receipt.CacheKey != "release-lookup:"+id ||
		receipt.Role != "" || receipt.Canonical != nil || receipt.Projection == nil || receipt.Projection.CanonicalDependencies == nil {
		return nil, fmt.Errorf("selected canonical release receipt is invalid")
	}
	projection := receipt.Projection
	if projection.ReleaseProjectionVersion < 0 || projection.ReleaseProjectionVersion > 1 {
		return nil, fmt.Errorf("selected canonical release projection version is invalid")
	}
	deps := projection.CanonicalDependencies
	if projection.Source.ID != deps.Scope.ProviderSourceID || projection.Source.ConfigurationIdentity != deps.Scope.ConfigurationIdentity ||
		len(projection.Releases) != 1 || projection.Releases[0].ProviderKey != id || !projection.Releases[0].Complete {
		return nil, fmt.Errorf("selected canonical release projection is invalid")
	}
	cached := projection.Responses[receipt.CacheKey]
	if cached == nil || (cached.Revision == nil) != (receipt.Revision == nil) ||
		(cached.Revision != nil && *cached.Revision != *receipt.Revision) {
		return nil, fmt.Errorf("selected canonical release response is invalid")
	}
	actual, err := canonicalFallbackJSON(receipt.Payload)
	if err != nil {
		return nil, fmt.Errorf("selected canonical release response is invalid")
	}
	saved, err := canonicalFallbackJSON(cached.Payload)
	if err != nil || !bytes.Equal(actual, saved) {
		return nil, fmt.Errorf("selected canonical release response differs from projection")
	}
	found := false
	if len(deps.Discographies) != 0 {
		return nil, fmt.Errorf("selected canonical release has unexpected discography references")
	}
	for _, ref := range deps.Entities {
		if ref.Kind == "release" {
			if found || ref.MBID != id || ref.Absent || ref.ContentRevision <= 0 {
				return nil, fmt.Errorf("selected canonical release reference is invalid")
			}
			found = true
		}
	}
	if !found {
		return nil, fmt.Errorf("selected canonical release reference is missing")
	}
	return deps, nil
}

func (acquisition *MatchingAcquisitionService) canonicalArtistSnapshot(ctx context.Context, catalog *persistence.ArtistDiscographySnapshot, artistRef persistence.MatchingCanonicalEntityRef) (persistence.MatchingCanonicalData, error) {
	reader, ok := acquisition.providers.(matchingCanonicalDataReader)
	if !ok {
		return persistence.MatchingCanonicalData{}, fmt.Errorf("matching canonical data reader is unavailable")
	}
	scope := persistence.MatchingCanonicalScope{ProviderSourceID: catalog.Key.ProviderSourceID, ConfigurationIdentity: catalog.Key.ConfigurationIdentity}
	keys := make([]persistence.MatchingCanonicalKey, 0, len(catalog.ReleaseKeys)+1)
	keys = append(keys, persistence.MatchingCanonicalKey{Kind: "artist", MBID: catalog.Key.ArtistMBID})
	for _, id := range catalog.ReleaseKeys {
		keys = append(keys, persistence.MatchingCanonicalKey{Kind: "release", MBID: id})
	}
	data, err := reader.ReadCanonicalMatchingData(ctx, scope, keys, []string{catalog.Key.ArtistMBID})
	if err != nil {
		return data, err
	}
	if data.Dependencies.Scope != scope || data.Dependencies.SchemaVersion != persistence.MatchingCanonicalDependenciesSchemaVersion ||
		len(data.MissingDiscographies) != 0 || len(data.Discographies) != 1 || len(data.Dependencies.Discographies) != 1 {
		return data, fmt.Errorf("canonical artist discography is unavailable")
	}
	current := data.Discographies[0]
	expectedRef := persistence.MatchingCanonicalDiscographyRef{ArtistMBID: catalog.Key.ArtistMBID, ContentRevision: catalog.ContentRevision}
	if current.Key != catalog.Key || current.ContentRevision != catalog.ContentRevision || current.LastVerifiedAt.IsZero() ||
		data.Dependencies.Discographies[0] != expectedRef {
		return data, fmt.Errorf("canonical artist discography changed")
	}
	left, right := slices.Clone(current.ReleaseKeys), slices.Clone(catalog.ReleaseKeys)
	sort.Strings(left)
	sort.Strings(right)
	if !slices.Equal(left, right) {
		return data, fmt.Errorf("canonical artist discography membership changed")
	}
	foundArtist := false
	for _, entity := range data.Entities {
		if entity.Ref.Kind == "artist" {
			if entity.Ref != artistRef || foundArtist {
				return data, fmt.Errorf("canonical artist changed")
			}
			foundArtist = true
		}
	}
	if !foundArtist {
		return data, fmt.Errorf("canonical artist is unavailable")
	}
	if len(data.Dependencies.Entities) != len(data.Entities) {
		return data, fmt.Errorf("canonical entity references are incomplete")
	}
	refs := make(map[persistence.MatchingCanonicalEntityRef]bool, len(data.Dependencies.Entities))
	for _, ref := range data.Dependencies.Entities {
		if ref.Absent || ref.ContentRevision <= 0 || refs[ref] {
			return data, fmt.Errorf("canonical entity reference is invalid")
		}
		refs[ref] = true
	}
	for _, entity := range data.Entities {
		if !refs[entity.Ref] {
			return data, fmt.Errorf("canonical entity reference differs from snapshot")
		}
		delete(refs, entity.Ref)
	}
	return data, nil
}

func (acquisition *MatchingAcquisitionService) startArtistReleaseHeaders(ctx context.Context, snapshot persistence.MatchingAcquisitionSnapshot, runID uuid.UUID, attempt int, riverJobID int64, claim persistence.MatchingDeliveryClaim, catalog *persistence.ArtistDiscographySnapshot, artistRef persistence.MatchingCanonicalEntityRef, requestID uuid.UUID, cacheKey string, payload []byte) (bool, bool, error) {
	data, err := acquisition.canonicalArtistSnapshot(ctx, catalog, artistRef)
	if err != nil {
		return false, true, err
	}
	if len(catalog.ReleaseKeys) == 0 {
		output, _ := json.Marshal(map[string]string{"state": "waiting_policy", "reason": "catalog_no_results"})
		changed, err := acquisition.repository.ParkMatchingAcquisitionForDelivery(ctx, runID, attempt, riverJobID, claim, snapshot.Revision,
			acquisitionPhase(snapshot.Revision+1, "waiting_policy", snapshot.Output, output, requestID, cacheKey, payload))
		return changed, true, err
	}
	membership := make(map[string]bool, len(catalog.ReleaseKeys))
	for _, id := range catalog.ReleaseKeys {
		membership[id] = true
	}
	missing := make([]string, 0, len(data.Missing))
	for _, key := range data.Missing {
		if key.Kind != "release" || !membership[key.MBID] {
			return false, true, fmt.Errorf("canonical artist snapshot has invalid missing keys")
		}
		missing = append(missing, key.MBID)
	}
	sort.Strings(missing)
	prepare := func(id string) (*persistence.Operation, error) {
		return acquisition.providers.PrepareOperation(ctx, "release_lookup", id, 0, 0, false)
	}
	if resolver, ok := acquisition.providers.(interface {
		ResolveCurrentMusicBrainzSource(context.Context) (persistence.AutomaticFallbackProviderSource, error)
	}); ok && len(missing) != 0 {
		source, err := resolver.ResolveCurrentMusicBrainzSource(ctx)
		if err != nil {
			return false, true, err
		}
		prepare = func(id string) (*persistence.Operation, error) {
			return prepareMusicBrainzOperation(source, "release_lookup", id, 0, 0, false)
		}
	}
	children := make([]persistence.MatchingProviderRequest, 0, len(missing))
	wave := artistHeaderWave{CanonicalMode: "canonical_artist_v1", ArtistMBID: catalog.Key.ArtistMBID, ArtistRef: artistRef,
		DiscographyRef: data.Dependencies.Discographies[0], CatalogRequest: requestID, CatalogCacheKey: cacheKey, Lookups: []artistHeaderLookup{}}
	for i, id := range missing {
		if i > 0 && missing[i-1] == id {
			return false, true, fmt.Errorf("canonical artist snapshot repeats missing keys")
		}
		child, err := prepare(id)
		if err != nil {
			return false, true, err
		}
		if child == nil || child.ID == uuid.Nil || child.ProviderCacheKey == nil || *child.ProviderCacheKey != "release-lookup:"+id {
			return false, true, fmt.Errorf("prepared release lookup has an invalid cache scope")
		}
		children = append(children, persistence.MatchingProviderRequest{Operation: child, Args: ProviderFetchOperationArgs{OperationID: child.ID}})
		wave.Lookups = append(wave.Lookups, artistHeaderLookup{ReleaseID: id, RequestID: child.ID, CacheKey: *child.ProviderCacheKey})
	}
	output, _ := json.Marshal(wave)
	changed, err := acquisition.repository.AdvanceMatchingAcquisitionForDelivery(ctx, acquisition.river, runID, attempt, riverJobID, claim, snapshot.Revision,
		acquisitionPhase(snapshot.Revision+1, "artist_release_headers", snapshot.Output, output, requestID, cacheKey, payload), children)
	return changed, true, err
}

func (acquisition *MatchingAcquisitionService) advanceArtistReleaseHeaders(ctx context.Context, snapshot persistence.MatchingAcquisitionSnapshot, runID uuid.UUID, attempt int, riverJobID int64, claim persistence.MatchingDeliveryClaim) (bool, bool, error) {
	var wave artistHeaderWave
	if json.Unmarshal(snapshot.Output, &wave) != nil || wave.CanonicalMode != "canonical_artist_v1" ||
		wave.CatalogRequest == uuid.Nil || wave.CatalogCacheKey != "artist-discography:"+wave.ArtistMBID {
		return false, true, fmt.Errorf("saved artist header wave is invalid")
	}
	response, err := acquisition.acceptedArtistResponse(ctx, snapshot.Intent, runID, wave.CatalogRequest, "provider_artist_release_browse", wave.CatalogCacheKey)
	if err != nil {
		return false, true, err
	}
	catalog, _, err := parseMatchingDiscography(response.Payload, wave.ArtistMBID)
	if err != nil {
		return false, true, err
	}
	if wave.DiscographyRef != (persistence.MatchingCanonicalDiscographyRef{ArtistMBID: wave.ArtistMBID, ContentRevision: catalog.ContentRevision}) {
		return false, true, fmt.Errorf("saved artist discography reference is invalid")
	}
	var prior struct {
		CanonicalMode string                                 `json:"canonical_mode"`
		ArtistMBID    string                                 `json:"artist_mbid"`
		ArtistRef     persistence.MatchingCanonicalEntityRef `json:"artist_ref"`
		RequestID     uuid.UUID                              `json:"next_request_id"`
		CacheKey      string                                 `json:"next_cache_key"`
	}
	if json.Unmarshal(snapshot.Input, &prior) != nil || prior.CanonicalMode != wave.CanonicalMode ||
		prior.ArtistMBID != wave.ArtistMBID || prior.ArtistRef != wave.ArtistRef ||
		prior.RequestID != wave.CatalogRequest || prior.CacheKey != wave.CatalogCacheKey {
		return false, true, fmt.Errorf("saved artist header wave cursor is invalid")
	}
	reader, ok := acquisition.repository.(matchingArtistResponseReader)
	if !ok {
		return false, true, fmt.Errorf("matching artist response reader is unavailable")
	}
	headerDeps := make([]persistence.MatchingCanonicalDependencies, 0, len(wave.Lookups)+1)
	for i, lookup := range wave.Lookups {
		if lookup.RequestID == uuid.Nil || lookup.CacheKey != "release-lookup:"+lookup.ReleaseID ||
			!slices.Contains(catalog.ReleaseKeys, lookup.ReleaseID) || (i > 0 && wave.Lookups[i-1].ReleaseID >= lookup.ReleaseID) {
			return false, true, fmt.Errorf("saved artist header lookup is invalid")
		}
		receipt, err := reader.GetMatchingArtistResponse(ctx, runID, lookup.RequestID)
		if err != nil {
			return false, true, err
		}
		if receipt == nil {
			return false, true, fmt.Errorf("accepted artist header: %w", ErrMatchingAcquisitionReceiptMissing)
		}
		if receipt.Kind != "provider_release_lookup" || receipt.CacheKey != lookup.CacheKey || receipt.Role != "canonical_header" ||
			len(receipt.Payload) != 0 || receipt.Revision != nil || receipt.Projection != nil || receipt.Canonical == nil ||
			len(receipt.Canonical.Entities) != 1 || len(receipt.Canonical.Discographies) != 0 ||
			receipt.Canonical.Entities[0].Kind != "release" || receipt.Canonical.Entities[0].MBID != lookup.ReleaseID {
			return false, true, fmt.Errorf("accepted artist header receipt is invalid")
		}
		headerDeps = append(headerDeps, *receipt.Canonical)
	}
	data, err := acquisition.canonicalArtistSnapshot(ctx, catalog, wave.ArtistRef)
	if err != nil {
		return false, true, err
	}
	if len(data.Missing) != 0 || len(catalog.ReleaseKeys) == 0 {
		return false, true, fmt.Errorf("canonical artist release headers are incomplete")
	}
	headerDeps = append(headerDeps, data.Dependencies)
	if _, err := persistence.MergeMatchingCanonicalDependencies(headerDeps...); err != nil {
		return false, true, fmt.Errorf("canonical artist headers changed: %w: %w", ErrMatchingAcquisitionReceiptMissing, err)
	}
	releases := make([]persistence.MatchingCanonicalEntity, 0, len(catalog.ReleaseKeys))
	for _, entity := range data.Entities {
		if entity.Ref.Kind == "release" {
			releases = append(releases, entity)
		}
	}
	headers, err := matchingCanonicalReleaseHeaders(releases)
	if err != nil {
		return false, true, err
	}
	if err := validateMatchingSearchHeaderKeys(catalog.ReleaseKeys, headers); err != nil {
		return false, true, err
	}
	capture, err := acquisition.artistRetrievalCapture(ctx, snapshot, runID)
	if err != nil {
		return false, true, err
	}
	ranked, err := RankMatchingReleaseShortlist(capture, headers)
	if err != nil {
		return false, true, err
	}
	sorted := slices.Clone(ranked)
	sort.Strings(sorted)
	children := make([]persistence.MatchingProviderRequest, 0, len(sorted))
	lookups := make([]artistHeaderLookup, 0, len(sorted))
	for _, id := range sorted {
		child, err := acquisition.providers.PrepareOperation(ctx, "release_lookup", id, 0, 0, false)
		if err != nil {
			return false, true, err
		}
		if child == nil || child.ID == uuid.Nil || child.ProviderCacheKey == nil || *child.ProviderCacheKey != "release-lookup:"+id {
			return false, true, fmt.Errorf("prepared release lookup has an invalid cache scope")
		}
		children = append(children, persistence.MatchingProviderRequest{Operation: child, Args: ProviderFetchOperationArgs{OperationID: child.ID}})
		lookups = append(lookups, artistHeaderLookup{ReleaseID: id, RequestID: child.ID, CacheKey: *child.ProviderCacheKey})
	}
	input, _ := json.Marshal(map[string]any{"canonical_mode": wave.CanonicalMode, "canonical_dependencies": data.Dependencies, "ranked_release_ids": ranked})
	output, _ := json.Marshal(map[string]any{"canonical_mode": wave.CanonicalMode, "lookups": lookups})
	phase := persistence.MatchingAcquisitionPhase{Revision: snapshot.Revision + 1, Phase: persistence.MatchingAcquisitionReleaseHydration, Input: input, Output: output, ResponseProvenance: json.RawMessage("[]")}
	starter, ok := acquisition.repository.(matchingDeliveryReleaseHydrationStarter)
	if !ok {
		return false, true, fmt.Errorf("claim-aware matching release hydration persistence is unavailable")
	}
	changed, err := starter.StartMatchingReleaseHydrationForDelivery(ctx, acquisition.river, runID, attempt, riverJobID, claim, snapshot.Revision, phase, children)
	return changed, true, err
}
