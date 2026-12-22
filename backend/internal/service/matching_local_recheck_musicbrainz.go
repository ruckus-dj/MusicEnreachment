package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

const (
	matchingLocalRecheckArtistFitMinimum = 0.70
)

// ErrMatchingLocalRecheckMusicBrainzIncomplete reports accepted MusicBrainz
// retrieval evidence that cannot yet support a layout recheck. It is distinct
// from a definitive no-result and from a provider outage.
var ErrMatchingLocalRecheckMusicBrainzIncomplete = errors.New("matching Local recheck MusicBrainz retrieval is incomplete")

// errMatchingLocalRecheckProviderChanged means the saved MusicBrainz target no
// longer matches the endpoint/configuration captured by the durable retrieval.
// The caller must not continue on another endpoint; the next dispatch captures
// the new configuration.
var errMatchingLocalRecheckProviderChanged = errors.New("matching Local recheck MusicBrainz configuration changed")

// matchingLocalRecheckProviderScope freezes one saved MusicBrainz target for
// every request of a retrieval. The provider is built from this snapshot and
// cache writes revalidate the same configuration identity.
type matchingLocalRecheckProviderScope struct {
	Config settings.MusicBrainzConfig
	Source persistence.ProviderSource
}

// MatchingLocalRecheckMusicBrainzRetrieval is the exact MusicBrainz recovery
// evidence for one saved Local recheck. NoResult is a definitive answer for the
// artist branch; transport, malformed, or incomplete evidence is returned as an
// error instead.
type MatchingLocalRecheckMusicBrainzRetrieval struct {
	Recovery                     *recoveryDiscovery
	CanonicalDependencies        *persistence.MatchingCanonicalDependencies
	CanonicalScoringDependencies *persistence.MatchingCanonicalDependencies
	Snapshot                     persistence.ProviderMatchingSnapshot
	Shortlist                    []string
	CacheKeys                    []string
	SearchKeys                   map[uuid.UUID]MatchingSearchKeys
	Evidence                     []persistence.MatchingProviderLayoutEvidence
	Discovery                    map[string][]byte
	NoResult                     bool
	Reason                       string
}

const (
	matchingLocalRecheckArtistNoResults  = "artist_search_no_results"
	matchingLocalRecheckArtistNotFit     = "artist_not_fit"
	matchingLocalRecheckCatalogNoResults = "catalog_no_results"
)

// RetrieveMatchingLocalRecheckMusicBrainzAtSource performs the same bounded
// retrieval against the exact captured endpoint and configuration identity.
// Every request uses the captured provider; a configuration change fails closed
// before or during the exchange rather than switching endpoints.
func (service *ProviderFetchService) RetrieveMatchingLocalRecheckMusicBrainzAtSource(
	ctx context.Context,
	captures []persistence.IncomingGroupingCapture,
	threshold float64,
	source persistence.AutomaticFallbackProviderSource,
) (MatchingLocalRecheckMusicBrainzRetrieval, error) {
	if service == nil || service.registry == nil || service.cache == nil || service.factory == nil {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("MusicBrainz provider fetch service is unavailable")
	}
	if err := ctx.Err(); err != nil {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, err
	}
	scope, err := service.matchingLocalRecheckProviderScope(ctx, source)
	if err != nil {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, err
	}
	result, err := service.retrieveMatchingLocalRecheckMusicBrainz(ctx, captures, threshold, scope)
	if err != nil {
		if service.matchingLocalRecheckProviderChanged(ctx, source) {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, errMatchingLocalRecheckProviderChanged
		}
		return MatchingLocalRecheckMusicBrainzRetrieval{}, err
	}
	return result, nil
}

// ResumeMatchingLocalRecheckMusicBrainz reconstructs canonical provider data
// from the cache and restores run-owned search scores from the continuation.
// It performs no HTTP and fails closed if the captured configuration changed.
func (service *ProviderFetchService) ResumeMatchingLocalRecheckMusicBrainz(
	ctx context.Context,
	source persistence.AutomaticFallbackProviderSource,
	result MatchingLocalRecheckRetrievalResult,
) (MatchingLocalRecheckMusicBrainzRetrieval, error) {
	if result.Owner == nil || result.Owner.RecheckID == uuid.Nil || result.Owner.Due.IsZero() {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("%w: discovery continuation owner is missing", ErrMatchingLocalRecheckMusicBrainzIncomplete)
	}
	if len(result.SearchKeys) != 0 && result.SearchScores == nil {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("%w: accepted search scores are missing", ErrMatchingLocalRecheckMusicBrainzIncomplete)
	}
	for _, key := range result.CacheKeys {
		if !strings.HasPrefix(key, "release-lookup:") {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("%w: non-lookup continuation cache key", ErrMatchingLocalRecheckMusicBrainzIncomplete)
		}
	}
	if result.Recovery != nil {
		if err := validateRecoveryContinuation(result); err != nil {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, err
		}
	} else if err := validateLocalArtistlessCanonicalWitness(result); err != nil {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, err
	}
	if service == nil || service.registry == nil || service.cache == nil || service.factory == nil {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("MusicBrainz provider fetch service is unavailable")
	}
	if err := ctx.Err(); err != nil {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, err
	}
	scope, err := service.matchingLocalRecheckProviderScope(ctx, source)
	if err != nil {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, err
	}
	if len(result.Evidence) == 0 {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("%w: accepted evidence is missing", ErrMatchingLocalRecheckMusicBrainzIncomplete)
	}
	for _, evidence := range result.Evidence {
		if evidence.ProviderSourceID != scope.Source.ID || evidence.ProviderID != scope.Source.ProviderID ||
			evidence.Endpoint != scope.Source.Endpoint || evidence.ConfigurationIdentity != scope.Source.ConfigurationIdentity {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, errMatchingLocalRecheckProviderChanged
		}
	}
	if result.Recovery != nil {
		if err := service.cache.CheckRecoveryDependencies(ctx, *result.CanonicalDependencies); err != nil {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("%w: recovery dependencies changed: %w", ErrMatchingLocalRecheckMusicBrainzIncomplete, err)
		}
	} else if result.CanonicalDependencies == nil {
		if result.Reason == matchingLocalRecheckArtistNotFit || result.Reason == matchingLocalRecheckCatalogNoResults ||
			(!result.NoResult && len(result.SearchKeys) == 0) {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("%w: canonical dependencies are missing", ErrMatchingLocalRecheckMusicBrainzIncomplete)
		}
	} else {
		deps := result.CanonicalDependencies
		if deps.Scope.ProviderSourceID != scope.Source.ID || deps.Scope.ConfigurationIdentity != scope.Source.ConfigurationIdentity {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, errMatchingLocalRecheckProviderChanged
		}
		keys := make([]persistence.MatchingCanonicalKey, 0, len(deps.Entities))
		for _, ref := range deps.Entities {
			keys = append(keys, persistence.MatchingCanonicalKey{Kind: ref.Kind, MBID: ref.MBID})
		}
		artists := make([]string, 0, len(deps.Discographies))
		for _, ref := range deps.Discographies {
			artists = append(artists, ref.ArtistMBID)
		}
		data, err := service.cache.ReadCanonicalMatchingData(ctx, deps.Scope, keys, artists)
		if err != nil {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("%w: read canonical dependencies: %v", ErrMatchingLocalRecheckMusicBrainzIncomplete, err)
		}
		if len(data.Missing) != 0 || len(data.MissingDiscographies) != 0 || !reflect.DeepEqual(data.Dependencies, *deps) {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("%w: canonical dependencies changed", ErrMatchingLocalRecheckMusicBrainzIncomplete)
		}
	}
	if result.NoResult {
		return MatchingLocalRecheckMusicBrainzRetrieval{
			Evidence: result.Evidence, NoResult: true, Reason: result.Reason, CanonicalDependencies: result.CanonicalDependencies,
		}, nil
	}
	if len(result.CacheKeys) == 0 {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("%w: accepted cache keys are missing", ErrMatchingLocalRecheckMusicBrainzIncomplete)
	}
	last := result.Evidence[len(result.Evidence)-1]
	var snapshot persistence.ProviderMatchingSnapshot
	if result.CanonicalDependencies != nil {
		if result.CanonicalScoringDependencies == nil {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("%w: canonical scoring dependencies are missing", ErrMatchingLocalRecheckMusicBrainzIncomplete)
		}
		snapshot, err = service.cache.GetCanonicalMusicBrainzMatchingSnapshot(ctx, last.Endpoint, last.ConfigurationIdentity, last.ReleaseKeys, result.CacheKeys)
	} else {
		snapshot, err = service.cache.GetMusicBrainzMatchingSnapshot(ctx, last.Endpoint, last.ConfigurationIdentity, last.ReleaseKeys, result.CacheKeys)
	}
	if err != nil {
		if service.matchingLocalRecheckProviderChanged(ctx, source) {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, errMatchingLocalRecheckProviderChanged
		}
		if result.CanonicalDependencies != nil {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("%w: read canonical scoring snapshot: %v", ErrMatchingLocalRecheckMusicBrainzIncomplete, err)
		}
		return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("read MusicBrainz recovery snapshot: %w", err)
	}
	if result.CanonicalScoringDependencies != nil && !reflect.DeepEqual(snapshot.CanonicalDependencies, result.CanonicalScoringDependencies) {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("%w: canonical scoring dependencies changed", ErrMatchingLocalRecheckMusicBrainzIncomplete)
	}
	for _, key := range result.CacheKeys {
		response := snapshot.Responses[key]
		if response == nil || len(response.Payload) == 0 {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("%w: accepted response %q changed", ErrMatchingLocalRecheckMusicBrainzIncomplete, key)
		}
	}
	snapshot.SearchScores = result.SearchScores
	if err := validateLocalRecheckShortlist(snapshot, result.Shortlist); err != nil {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, err
	}
	revision, err := persistence.MatchingLocalRecheckProviderRevision(snapshot)
	if err != nil {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, err
	}
	if revision != last.AcceptedProjectionRevision {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("%w: accepted projection changed", ErrMatchingLocalRecheckMusicBrainzIncomplete)
	}
	return MatchingLocalRecheckMusicBrainzRetrieval{
		Recovery: result.Recovery,
		Snapshot: snapshot, Shortlist: result.Shortlist, CacheKeys: result.CacheKeys,
		SearchKeys: result.SearchKeys, Evidence: result.Evidence, Reason: result.Reason, CanonicalDependencies: result.CanonicalDependencies,
		CanonicalScoringDependencies: result.CanonicalScoringDependencies,
	}, nil
}

// Older artistless continuations cannot prove which canonical cards were used
// for rejected stages. They must be retried, not settled from legacy graphs.
func validateLocalArtistlessCanonicalWitness(result MatchingLocalRecheckRetrievalResult) error {
	artistless := result.Reason == "artistless_search_exhausted" || len(result.SearchKeys) != 0
	for _, stage := range result.Evidence {
		artistless = artistless || stage.ReleaseLookupKey != ""
		for _, key := range stage.QueryKeys {
			artistless = artistless || strings.HasPrefix(key, "release-search:") ||
				strings.HasPrefix(key, "recording-search:")
		}
	}
	if !artistless {
		return nil
	}
	incomplete := func() error {
		return fmt.Errorf("%w: artistless canonical stage witness is missing or inconsistent", ErrMatchingLocalRecheckMusicBrainzIncomplete)
	}
	if len(result.Evidence) == 0 || result.Evidence[0].CanonicalDependencies == nil ||
		(!result.NoResult && (result.CanonicalDependencies == nil || result.CanonicalScoringDependencies == nil)) {
		return incomplete()
	}
	union := result.Evidence[0].CanonicalDependencies
	sets := []persistence.MatchingCanonicalDependencies{*union}
	for _, stage := range result.Evidence {
		if stage.CanonicalScoringDependencies == nil ||
			stage.ProviderSourceID != union.Scope.ProviderSourceID ||
			stage.ConfigurationIdentity != union.Scope.ConfigurationIdentity {
			return incomplete()
		}
		sets = append(sets, *stage.CanonicalScoringDependencies)
	}
	if !result.NoResult {
		sets = append(sets, *result.CanonicalDependencies, *result.CanonicalScoringDependencies)
	}
	merged, err := persistence.MergeMatchingCanonicalDependencies(sets...)
	if err != nil || !reflect.DeepEqual(merged, *union) {
		return incomplete()
	}
	return nil
}

// matchingLocalRecheckProviderScope revalidates the captured source against the
// saved configuration and returns the immutable provider inputs for one run.
func (service *ProviderFetchService) matchingLocalRecheckProviderScope(
	ctx context.Context, source persistence.AutomaticFallbackProviderSource,
) (*matchingLocalRecheckProviderScope, error) {
	if source.ID == uuid.Nil || source.ProviderID == uuid.Nil ||
		source.Endpoint == "" || source.ConfigurationIdentity == "" {
		return nil, errMatchingLocalRecheckProviderChanged
	}
	config, err := service.registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("read MusicBrainz provider configuration: %w", err)
	}
	if config.Identity == "" {
		return nil, ErrMusicBrainzConfigurationMissing
	}
	if config.Identity != source.ConfigurationIdentity || musicBrainzEndpoint(config) != source.Endpoint {
		return nil, errMatchingLocalRecheckProviderChanged
	}
	resolved, err := service.cache.ResolveMusicBrainzSource(ctx, source.Endpoint, source.ConfigurationIdentity)
	if err != nil {
		if service.matchingLocalRecheckProviderChanged(ctx, source) {
			return nil, errMatchingLocalRecheckProviderChanged
		}
		return nil, err
	}
	if resolved.ID != source.ID || resolved.ProviderID != source.ProviderID ||
		resolved.Endpoint != source.Endpoint || resolved.ConfigurationIdentity != source.ConfigurationIdentity {
		return nil, errMatchingLocalRecheckProviderChanged
	}
	return &matchingLocalRecheckProviderScope{Config: config, Source: resolved}, nil
}

func (service *ProviderFetchService) matchingLocalRecheckProviderChanged(ctx context.Context, source persistence.AutomaticFallbackProviderSource) bool {
	config, err := service.registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		return false
	}
	return config.Identity != source.ConfigurationIdentity || musicBrainzEndpoint(config) != source.Endpoint
}

func (service *ProviderFetchService) retrieveMatchingLocalRecheckMusicBrainz(
	ctx context.Context,
	captures []persistence.IncomingGroupingCapture,
	threshold float64,
	scope *matchingLocalRecheckProviderScope,
) (MatchingLocalRecheckMusicBrainzRetrieval, error) {
	members, err := MatchingLayoutRetrievalMembers(captures)
	if err != nil {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("prepare Local recheck retrieval members: %w", err)
	}
	query, err := matchingLocalRecheckArtistQuery(members)
	if err != nil {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, err
	}
	if query == "" {
		return service.retrieveArtistlessLocalRecheck(ctx, captures, members, threshold, scope)
	}
	result, err := service.retrieveMatchingArtistCatalog(ctx, members, query, false, scope)
	if err != nil {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, err
	}
	if result.NoResult && result.Reason == matchingLocalRecheckArtistNoResults {
		if err := service.recoverLocalSearch(ctx, scope, members, &result); err != nil {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, err
		}
	}
	if err := sealLocalRecheckProviderRevision(&result); err != nil {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, err
	}
	return result, nil
}

func sealLocalRecheckProviderRevision(result *MatchingLocalRecheckMusicBrainzRetrieval) error {
	if len(result.Evidence) != 1 {
		return ErrMatchingLocalRecheckMusicBrainzIncomplete
	}
	revision, err := persistence.MatchingLocalRecheckProviderRevision(result.Snapshot)
	if err != nil {
		return err
	}
	result.Evidence[0].AcceptedProjectionRevision = revision
	return nil
}

func (service *ProviderFetchService) retrieveMatchingArtistCatalog(ctx context.Context, members []persistence.MatchingAcquisitionCapturedMember, query string, cachedOnly bool, scope *matchingLocalRecheckProviderScope) (MatchingLocalRecheckMusicBrainzRetrieval, error) {
	if !cachedOnly && scope == nil {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, errMatchingLocalRecheckProviderChanged
	}
	searchKey := fmt.Sprintf("artist-search:0:1:%s", strings.TrimSpace(query))
	search, err := service.matchingCatalogPayload(ctx, cachedOnly, searchKey, func() ([]byte, error) {
		response, err := service.matchingRecheckSearchArtists(ctx, scope, query, 0, 1)
		return response.Raw, err
	})
	if err != nil {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("search MusicBrainz artist: %w", err)
	}
	expected := map[string][]byte{searchKey: search}
	var artists struct {
		Values *[]struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"artists"`
	}
	if json.Unmarshal(search, &artists) != nil || artists.Values == nil {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("%w: accepted artist search is malformed", ErrMatchingLocalRecheckMusicBrainzIncomplete)
	}
	if len(*artists.Values) == 0 {
		if !policy.EmptyInitialArtistPage(search) {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("%w: inconsistent empty artist search page", ErrMatchingLocalRecheckMusicBrainzIncomplete)
		}
		return service.finishLocalRecheckRetrieval(ctx, nil, expected, matchingLocalRecheckArtistNoResults, cachedOnly, scope)
	}
	top := (*artists.Values)[0]
	artistID, err := canonicalMBID(top.ID)
	if err != nil {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("%w: accepted top artist has an invalid identity", ErrMatchingLocalRecheckMusicBrainzIncomplete)
	}
	if err := canonicalArtistCursor(artistID, 0); err != nil {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("%w: accepted top artist cursor is invalid", ErrMatchingLocalRecheckMusicBrainzIncomplete)
	}
	if cachedOnly || scope == nil {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, ErrMatchingLocalRecheckMusicBrainzIncomplete
	}
	artistData, fits, err := service.matchingCatalogArtistFit(ctx, scope, members, artistID)
	if err != nil {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, err
	}
	if !fits {
		result, err := service.finishLocalRecheckRetrieval(ctx, nil, expected, matchingLocalRecheckArtistNotFit, cachedOnly, scope)
		result.CanonicalDependencies = &artistData.Dependencies
		return result, err
	}

	key := persistence.ArtistDiscographyKey{
		ProviderSourceID: scope.Source.ID, ConfigurationIdentity: scope.Source.ConfigurationIdentity, ArtistMBID: artistID,
	}
	catalog, err := service.EnsureArtistDiscographySnapshotForSource(ctx, key)
	if err != nil {
		if errors.Is(err, persistence.ErrArtistDiscographyBusy) || errors.Is(err, ErrInvalidArtistDiscographyEvidence) {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("%w: %w", ErrMatchingLocalRecheckMusicBrainzIncomplete, err)
		}
		return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("ensure MusicBrainz artist catalog: %w", err)
	}
	if catalog == nil || catalog.Key != key {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("%w: artist catalog source changed", ErrMatchingLocalRecheckMusicBrainzIncomplete)
	}
	canonicalScope := artistData.Dependencies.Scope
	artistKey := persistence.MatchingCanonicalKey{Kind: "artist", MBID: artistID}
	keys := []persistence.MatchingCanonicalKey{artistKey}
	for _, id := range catalog.ReleaseKeys {
		keys = append(keys, persistence.MatchingCanonicalKey{Kind: "release", MBID: id})
	}
	data, err := service.cache.ReadCanonicalMatchingData(ctx, canonicalScope, keys, []string{artistID})
	if err != nil {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, err
	}
	for _, missing := range data.Missing {
		if missing.Kind != "release" {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, ErrMatchingLocalRecheckMusicBrainzIncomplete
		}
		if _, err := service.matchingRecheckLookupRelease(ctx, scope, missing.MBID); err != nil {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("look up MusicBrainz release %s: %w", missing.MBID, err)
		}
	}
	data, err = service.cache.ReadCanonicalMatchingData(ctx, canonicalScope, keys, []string{artistID})
	if err != nil {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, err
	}
	if len(data.Missing) != 0 || len(data.MissingDiscographies) != 0 || len(data.Discographies) != 1 ||
		data.Discographies[0].Key != catalog.Key || data.Discographies[0].ContentRevision != catalog.ContentRevision ||
		!equalLocalRecheckStrings(catalog.ReleaseKeys, data.Discographies[0].ReleaseKeys) ||
		data.Dependencies.Entities[0] != artistData.Dependencies.Entities[0] {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, ErrMatchingLocalRecheckMusicBrainzIncomplete
	}
	releases := make([]persistence.MatchingCanonicalEntity, 0, len(data.Entities)-1)
	for _, entity := range data.Entities {
		if entity.Ref.Kind == "release" {
			releases = append(releases, entity)
		}
	}
	headers, err := matchingCanonicalReleaseHeaders(releases)
	if err != nil {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("%w: %v", ErrMatchingLocalRecheckMusicBrainzIncomplete, err)
	}
	if len(headers) == 0 {
		result, err := service.finishLocalRecheckRetrieval(ctx, nil, expected, matchingLocalRecheckCatalogNoResults, cachedOnly, scope)
		result.CanonicalDependencies = &data.Dependencies
		return result, err
	}
	shortlist, err := RankMatchingReleaseShortlist(members, headers)
	if err != nil {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("rank MusicBrainz release shortlist: %w", err)
	}
	result, err := service.finishLocalRecheckRetrieval(ctx, shortlist, expected, "", true, scope)
	if err != nil {
		return result, err
	}
	snapshot, err := service.cache.GetCanonicalMusicBrainzMatchingSnapshot(ctx, scope.Source.Endpoint, scope.Source.ConfigurationIdentity, result.Shortlist, result.CacheKeys)
	if err != nil {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("%w: canonical scoring snapshot: %v", ErrMatchingLocalRecheckMusicBrainzIncomplete, err)
	}
	if !matchingLocalCanonicalRefsCompatible(&data.Dependencies, snapshot.CanonicalDependencies) {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("%w: canonical shortlist changed during scoring snapshot", ErrMatchingLocalRecheckMusicBrainzIncomplete)
	}
	result.Snapshot = snapshot
	result.CanonicalScoringDependencies = snapshot.CanonicalDependencies
	result.CanonicalDependencies = &data.Dependencies
	return result, err
}

func matchingLocalCanonicalRefsCompatible(a, b *persistence.MatchingCanonicalDependencies) bool {
	if a == nil || b == nil || a.Scope != b.Scope {
		return false
	}
	refs := make(map[persistence.MatchingCanonicalKey]persistence.MatchingCanonicalEntityRef, len(a.Entities))
	for _, ref := range a.Entities {
		refs[persistence.MatchingCanonicalKey{Kind: ref.Kind, MBID: ref.MBID}] = ref
	}
	for _, ref := range b.Entities {
		if previous, ok := refs[persistence.MatchingCanonicalKey{Kind: ref.Kind, MBID: ref.MBID}]; ok && previous != ref {
			return false
		}
	}
	return true
}

func equalLocalRecheckStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func matchingDiscographyHeaders(catalog *persistence.ArtistDiscographySnapshot) ([]MatchingReleaseHeader, error) {
	headers := make([]MatchingReleaseHeader, 0, len(catalog.ReleaseHints))
	for _, hint := range catalog.ReleaseHints {
		id, err := canonicalMBID(hint.ReleaseID)
		if err != nil || hint.TrackCount != nil && *hint.TrackCount < 0 {
			return nil, fmt.Errorf("%w: invalid artist catalog release hint", ErrMatchingLocalRecheckMusicBrainzIncomplete)
		}
		headers = append(headers, MatchingReleaseHeader{
			MatchingRetrievalCandidate: MatchingRetrievalCandidate{
				ID: id, Title: hint.Title, Disambiguation: hint.Disambiguation, Date: hint.Date,
				ArtistCredit: hint.ArtistCredit, ArtistCredits: hint.ArtistCredits, CatalogNumbers: hint.CatalogNumbers,
			},
			PositionCount: hint.TrackCount,
		})
	}
	if err := validateMatchingSearchHeaderKeys(catalog.ReleaseKeys, headers); err != nil {
		return nil, fmt.Errorf("%w: artist catalog release hints do not match membership", ErrMatchingLocalRecheckMusicBrainzIncomplete)
	}
	return headers, nil
}

func (service *ProviderFetchService) matchingCatalogPayload(ctx context.Context, cachedOnly bool, key string, fetch func() ([]byte, error)) ([]byte, error) {
	if !cachedOnly {
		return fetch()
	}
	if !strings.HasPrefix(key, "release-lookup:") {
		return nil, ErrMatchingLocalRecheckMusicBrainzIncomplete
	}
	response, err := service.CachedResponse(ctx, key)
	if err != nil {
		return nil, err
	}
	if response == nil || len(response.Payload) == 0 {
		return nil, ErrMatchingLocalRecheckMusicBrainzIncomplete
	}
	return response.Payload, nil
}

func (service *ProviderFetchService) finishLocalRecheckRetrieval(ctx context.Context, shortlist []string, expected map[string][]byte, noResult string, cachedOnly bool, scope *matchingLocalRecheckProviderScope) (MatchingLocalRecheckMusicBrainzRetrieval, error) {
	shortlist = append([]string(nil), shortlist...)
	sort.Strings(shortlist)
	keys := make([]string, 0, len(expected)+len(shortlist))
	for key := range expected {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	evidence := persistence.MatchingProviderLayoutEvidence{SchemaVersion: persistence.MatchingProviderLayoutEvidenceVersion}
	for _, key := range keys {
		switch {
		case strings.HasPrefix(key, "artist-release-browse:"):
			evidence.PageKeys = append(evidence.PageKeys, key)
		case strings.HasPrefix(key, "release-lookup:"):
			evidence.ReleaseLookupKey = key
		default:
			evidence.QueryKeys = append(evidence.QueryKeys, key)
		}
	}
	keys = nil
	for _, releaseID := range shortlist {
		key := "release-lookup:" + releaseID
		lookup, err := service.matchingCatalogPayload(ctx, cachedOnly, key, func() ([]byte, error) {
			return service.matchingRecheckLookupRelease(ctx, scope, releaseID)
		})
		if err != nil {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("look up MusicBrainz release %s: %w", releaseID, err)
		}
		keys = append(keys, key)
		evidence.HydrationKeys = append(evidence.HydrationKeys, key)
		if _, queried := expected[key]; !queried {
			expected[key] = lookup
		}
	}
	endpoint, identity := "", ""
	if scope != nil {
		endpoint, identity = scope.Source.Endpoint, scope.Source.ConfigurationIdentity
	} else {
		config, err := service.registry.GetMusicBrainzConfig(ctx)
		if err != nil {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("read MusicBrainz provider configuration: %w", err)
		}
		if config.Identity == "" {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, ErrMusicBrainzConfigurationMissing
		}
		endpoint, identity = musicBrainzEndpoint(config), config.Identity
	}
	snapshot, err := service.cache.GetMusicBrainzMatchingSnapshot(
		ctx, endpoint, identity, shortlist, keys,
	)
	if err != nil {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("read MusicBrainz recovery snapshot: %w", err)
	}
	for _, key := range keys {
		want := expected[key]
		response := snapshot.Responses[key]
		var actual []byte
		if response != nil {
			actual, err = canonicalFallbackJSON(response.Payload)
		}
		frozen, frozenErr := canonicalFallbackJSON(want)
		if response == nil || err != nil || frozenErr != nil || !bytes.Equal(actual, frozen) {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("%w: accepted response %q changed", ErrMatchingLocalRecheckMusicBrainzIncomplete, key)
		}
	}
	snapshot.SearchScores = make(map[string]map[string]persistence.MatchingSearchScore)
	for key, payload := range expected {
		kind := ""
		if strings.HasPrefix(key, "release-search:") {
			kind = "provider_release_search"
		} else if strings.HasPrefix(key, "recording-search:") {
			kind = "provider_recording_search"
		}
		if kind != "" {
			scores, err := localRecheckSearchScores(payload, kind)
			if err != nil {
				return MatchingLocalRecheckMusicBrainzRetrieval{}, err
			}
			snapshot.SearchScores[key] = scores
		}
	}
	if err := validateLocalRecheckShortlist(snapshot, shortlist); err != nil {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, err
	}
	evidence.ProviderSourceID, evidence.ProviderID = snapshot.Source.ID, snapshot.Source.ProviderID
	evidence.Namespace, evidence.Endpoint = snapshot.Source.Namespace, snapshot.Source.Endpoint
	evidence.ConfigurationIdentity, evidence.AcceptedProjectionRevision = identity, snapshot.AcceptedProjectionRevision
	evidence.ReleaseKeys = shortlist
	return MatchingLocalRecheckMusicBrainzRetrieval{
		Snapshot: snapshot, Shortlist: shortlist, CacheKeys: keys, NoResult: noResult != "",
		Reason: noResult, Evidence: []persistence.MatchingProviderLayoutEvidence{evidence}, Discovery: expected,
	}, nil
}

// localRecheckSearchScores preserves the score projection used by cached
// searches, without retaining or rereading the shared discovery response.
func localRecheckSearchScores(payload []byte, kind string) (map[string]persistence.MatchingSearchScore, error) {
	var envelope struct {
		Releases []struct {
			ID    string   `json:"id"`
			Score *float64 `json:"score"`
		} `json:"releases"`
		Recordings []struct {
			ID    string   `json:"id"`
			Score *float64 `json:"score"`
		} `json:"recordings"`
	}
	if err := json.Unmarshal(payload, &envelope); err != nil {
		return nil, fmt.Errorf("decode Local recheck search scores: %w", err)
	}
	items := envelope.Releases
	if kind == "provider_recording_search" {
		items = envelope.Recordings
	}
	scores := make(map[string]persistence.MatchingSearchScore, len(items))
	for _, item := range items {
		if item.ID == "" {
			continue
		}
		score := persistence.MatchingSearchScore{}
		if item.Score != nil {
			if *item.Score < 0 || *item.Score > 100 {
				return nil, fmt.Errorf("invalid MusicBrainz search score")
			}
			score = persistence.MatchingSearchScore{Value: *item.Score, Present: true}
		}
		scores[item.ID] = score
	}
	return scores, nil
}

func validateLocalRecheckShortlist(snapshot persistence.ProviderMatchingSnapshot, shortlist []string) error {
	if len(snapshot.Releases) != len(shortlist) {
		return fmt.Errorf("%w: shortlisted releases have no complete hydrated tracklist", ErrMatchingLocalRecheckMusicBrainzIncomplete)
	}
	hydrated := make(map[string]struct{}, len(snapshot.Releases))
	for _, release := range snapshot.Releases {
		if !release.Complete {
			return fmt.Errorf("%w: shortlisted release %q is incomplete", ErrMatchingLocalRecheckMusicBrainzIncomplete, release.ProviderKey)
		}
		hydrated[release.ProviderKey] = struct{}{}
	}
	for _, releaseID := range shortlist {
		if _, ok := hydrated[releaseID]; !ok {
			return fmt.Errorf("%w: shortlisted release %q is missing", ErrMatchingLocalRecheckMusicBrainzIncomplete, releaseID)
		}
	}
	return nil
}

func (service *ProviderFetchService) retrieveArtistlessLocalRecheck(ctx context.Context, captures []persistence.IncomingGroupingCapture, members []persistence.MatchingAcquisitionCapturedMember, threshold float64, providerScope *matchingLocalRecheckProviderScope) (MatchingLocalRecheckMusicBrainzRetrieval, error) {
	tags, err := persistence.MatchingCapturedTagSets(members)
	if err != nil {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, err
	}
	plan, artistBearing := policy.PlanFallbackQueries(tags)
	if artistBearing {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, ErrMatchingLocalRecheckMusicBrainzIncomplete
	}
	history := make([]persistence.MatchingProviderLayoutEvidence, 0, len(plan.Stages))
	var allDeps, shortlistDeps *persistence.MatchingCanonicalDependencies
	var selected MatchingLocalRecheckMusicBrainzRetrieval
	var selectedLayout MatchingLayoutSelection
	selectedIndex := -1
	canonicalScope := persistence.MatchingCanonicalScope{ProviderSourceID: providerScope.Source.ID, ConfigurationIdentity: providerScope.Source.ConfigurationIdentity}
	for _, stage := range plan.Stages {
		kind, prefix, ok := policy.ProviderKindForFallbackStage(stage.Kind)
		if !ok {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, ErrMatchingLocalRecheckMusicBrainzIncomplete
		}
		var payload []byte
		var ids []string
		key := fmt.Sprintf("%s:%d:%d:%s", prefix, stage.Offset, stage.Limit, stage.Query)
		if kind == "provider_release_lookup" {
			key = prefix + ":" + stage.Query
			payload, err = service.matchingRecheckReleaseLookup(ctx, providerScope, stage.Query, true)
			if errors.Is(err, musicbrainz.ErrEntityNotFound) {
				payload, err = persistence.MatchingFallbackReleaseLookupMiss(stage.Query), nil
			}
			if err != nil {
				return MatchingLocalRecheckMusicBrainzRetrieval{}, err
			}
			ids, err = persistence.MatchingFallbackReleaseLookupIDs(stage.Query, payload)
		} else {
			var response musicbrainz.SearchResult
			response, err = service.matchingRecheckFallbackSearch(ctx, providerScope, kind, stage.Query, stage.Offset, stage.Limit)
			if err != nil {
				return MatchingLocalRecheckMusicBrainzRetrieval{}, err
			}
			payload = response.Raw
			ids, err = persistence.FallbackSearchReleaseIDs(kind, payload)
		}
		if err != nil {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("%w: invalid fallback stage %q: %v",
				ErrMatchingLocalRecheckMusicBrainzIncomplete, stage.Kind, err)
		}
		keys := make([]persistence.MatchingCanonicalKey, 0, len(ids))
		for _, id := range ids {
			keys = append(keys, persistence.MatchingCanonicalKey{Kind: "release", MBID: id})
		}
		data, err := service.cache.ReadCanonicalMatchingData(ctx, canonicalScope, keys, nil)
		if err != nil {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, err
		}
		for _, missing := range data.Missing {
			if missing.Kind != "release" || kind == "provider_release_lookup" {
				return MatchingLocalRecheckMusicBrainzRetrieval{}, ErrMatchingLocalRecheckMusicBrainzIncomplete
			}
			if _, err := service.matchingRecheckLookupRelease(ctx, providerScope, missing.MBID); err != nil {
				return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("look up MusicBrainz release %s: %w", missing.MBID, err)
			}
		}
		data, err = service.cache.ReadCanonicalMatchingData(ctx, canonicalScope, keys, nil)
		if err != nil {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, err
		}
		var searchScope persistence.MatchingAcceptedShortlist
		if kind == "provider_release_lookup" {
			searchScope, err = rankMatchingFallbackCanonicalShortlist(ids, payload, captures, data)
		} else {
			searchScope, err = matchingFallbackCanonicalShortlist(kind, payload, captures, data)
		}
		if err != nil {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("%w: canonical fallback shortlist: %v", ErrMatchingLocalRecheckMusicBrainzIncomplete, err)
		}
		result, err := service.finishLocalRecheckRetrieval(ctx, searchScope.RankedReleaseIDs, map[string][]byte{key: payload}, "", true, providerScope)
		if err != nil {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, err
		}
		scores := result.Snapshot.SearchScores
		var snapshot persistence.ProviderMatchingSnapshot
		if len(result.Shortlist) == 0 {
			snapshot, err = service.cache.GetCanonicalMusicBrainzMatchingSnapshot(
				ctx,
				providerScope.Source.Endpoint,
				providerScope.Source.ConfigurationIdentity,
				result.Shortlist,
				result.CacheKeys,
			)
		} else {
			snapshot, err = service.hydrateRecoveryShortlist(ctx, providerScope, result.Shortlist)
		}
		if err != nil {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("%w: canonical fallback scoring snapshot: %v", ErrMatchingLocalRecheckMusicBrainzIncomplete, err)
		}
		if snapshot.CanonicalDependencies == nil {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, ErrMatchingLocalRecheckMusicBrainzIncomplete
		}
		sets := []persistence.MatchingCanonicalDependencies{data.Dependencies, *snapshot.CanonicalDependencies}
		if allDeps != nil {
			sets = append(sets, *allDeps)
		}
		merged, err := persistence.MergeMatchingCanonicalDependencies(sets...)
		if err != nil {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("%w: fallback dependencies changed: %v", ErrMatchingLocalRecheckMusicBrainzIncomplete, err)
		}
		allDeps = &merged
		sets = []persistence.MatchingCanonicalDependencies{data.Dependencies}
		if shortlistDeps != nil {
			sets = append(sets, *shortlistDeps)
		}
		shortlistMerged, err := persistence.MergeMatchingCanonicalDependencies(sets...)
		if err != nil {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("%w: fallback shortlist dependencies changed: %v", ErrMatchingLocalRecheckMusicBrainzIncomplete, err)
		}
		shortlistDeps = &shortlistMerged
		snapshot.SearchScores = scores
		result.Snapshot = snapshot
		result.CanonicalScoringDependencies = snapshot.CanonicalDependencies
		result.Evidence[0].CanonicalScoringDependencies = snapshot.CanonicalDependencies
		if err := sealLocalRecheckProviderRevision(&result); err != nil {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, err
		}
		history = append(history, result.Evidence...)
		result.SearchKeys = make(map[uuid.UUID]MatchingSearchKeys, len(members))
		for _, member := range members {
			switch kind {
			case "provider_release_lookup":
				// Canonical lookup cards do not have a provider search score.
			case "provider_recording_search":
				result.SearchKeys[member.MemberID] = MatchingSearchKeys{Recording: key}
			default:
				result.SearchKeys[member.MemberID] = MatchingSearchKeys{Release: key}
			}
		}
		layout, err := calculateMatchingLayoutStageWithSelection(
			ctx, captures, result.Shortlist, result.Snapshot.Releases, threshold,
			func() ([]MatchingInput, error) {
				return BuildLayoutMatchingInputs(captures, result.Snapshot, result.SearchKeys, nil)
			},
			func(ctx context.Context, input MatchingGroupEvaluationInput) (MatchingLayoutSelection, error) {
				// Local recheck can prove full coverage, but cannot split the
				// already assigned source group.
				return SelectIncomingMatchingLayout(ctx, input, threshold, MatchingLayoutSelectionOptions{})
			},
		)
		if err != nil {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, err
		}
		switch layout.Decision.Status {
		case MatchingLayoutSelectionIndeterminate:
			return MatchingLocalRecheckMusicBrainzRetrieval{}, ErrMatchingLocalRecheckMusicBrainzIncomplete
		case MatchingLayoutSelectionSelected:
			full := layout.Decision.FullEdition
			if full || selectedIndex < 0 || betterFallbackPartial(layout.Decision, selectedLayout) {
				selected, selectedLayout, selectedIndex = result, layout.Decision, len(history)-1
			}
		}
		if selectedLayout.FullEdition {
			break
		}
	}
	if len(history) > 0 {
		if selectedIndex >= 0 && selectedIndex != len(history)-1 {
			// The continuation reconstructs the selected graph from its last
			// evidence entry while retaining all stages for comparison fencing.
			chosen := history[selectedIndex]
			copy(history[selectedIndex:], history[selectedIndex+1:])
			history[len(history)-1] = chosen
		}
		history[0].CanonicalDependencies = allDeps
	}
	if selectedIndex >= 0 {
		selected.Evidence = history
		// The continuation rereads these direct-only shortlist dependencies as
		// required cards. The first evidence entry retains the full union.
		selected.CanonicalDependencies = shortlistDeps
		return selected, nil
	}
	return MatchingLocalRecheckMusicBrainzRetrieval{NoResult: true, Reason: "artistless_search_exhausted", Evidence: history}, nil
}

// matchingRecheckSearchArtists runs one artist search on the captured source.
func (service *ProviderFetchService) matchingRecheckSearchArtists(ctx context.Context, scope *matchingLocalRecheckProviderScope, query string, offset, limit int) (musicbrainz.SearchResult, error) {
	canonicalQuery := strings.TrimSpace(query)
	return fetchProviderResponseForConfig(service, ctx, scope.Config, scope.Source, fmt.Sprintf("artist-search:%d:%d:%s", offset, limit, canonicalQuery),
		func(provider *musicbrainz.Provider) (musicbrainz.SearchResult, persistence.ProviderGraph, []byte, string, error) {
			result, err := provider.SearchArtists(ctx, canonicalQuery, offset, limit)
			if err != nil {
				return result, persistence.ProviderGraph{}, nil, "", err
			}
			graph, err := NormalizeMusicBrainzArtistSearch(result)
			return result, graph, result.Raw, result.Created.UTC().Format(time.RFC3339Nano), err
		})
}

// matchingRecheckLookupRelease hydrates one shortlisted release.
func (service *ProviderFetchService) matchingRecheckLookupRelease(ctx context.Context, scope *matchingLocalRecheckProviderScope, releaseID string) ([]byte, error) {
	return service.matchingRecheckReleaseLookup(ctx, scope, releaseID, false)
}

func (service *ProviderFetchService) matchingRecheckReleaseLookup(
	ctx context.Context, scope *matchingLocalRecheckProviderScope, releaseID string, fresh bool,
) ([]byte, error) {
	var accepted []byte
	request := func(provider *musicbrainz.Provider) (musicbrainz.LookupResult, persistence.ProviderGraph, []byte, string, error) {
		result, err := provider.LookupRelease(ctx, releaseID)
		if err != nil {
			return result, persistence.ProviderGraph{}, nil, "", err
		}
		graph, err := NormalizeMusicBrainzReleaseLookup(result)
		return result, graph, result.Raw, "", err
	}
	key := "release-lookup:" + strings.ToLower(releaseID)
	if fresh {
		_, err := fetchProviderResponsePinnedWithMode(service, ctx, scope.Config, scope.Source, key, request, &accepted, providerReadFresh)
		return accepted, err
	}
	_, err := fetchProviderResponseForConfigAccepted(service, ctx, scope.Config, scope.Source, key, request, &accepted)
	return accepted, err
}

// matchingRecheckFallbackSearch runs one artistless fallback stage.
func (service *ProviderFetchService) matchingRecheckFallbackSearch(ctx context.Context, scope *matchingLocalRecheckProviderScope, kind, query string, offset, limit int) (musicbrainz.SearchResult, error) {
	if kind == "provider_recording_search" {
		return fetchProviderResponseForConfig(service, ctx, scope.Config, scope.Source, fmt.Sprintf("recording-search:%d:%d:%s", offset, limit, query),
			func(provider *musicbrainz.Provider) (musicbrainz.SearchResult, persistence.ProviderGraph, []byte, string, error) {
				result, err := provider.SearchRecordings(ctx, query, offset, limit)
				if err != nil {
					return result, persistence.ProviderGraph{}, nil, "", err
				}
				graph, err := NormalizeMusicBrainzRecordingSearch(result)
				return result, graph, result.Raw, result.Created.UTC().Format(time.RFC3339Nano), err
			})
	}
	return fetchProviderResponseForConfig(service, ctx, scope.Config, scope.Source, fmt.Sprintf("release-search:%d:%d:%s", offset, limit, query),
		func(provider *musicbrainz.Provider) (musicbrainz.SearchResult, persistence.ProviderGraph, []byte, string, error) {
			result, err := provider.SearchReleases(ctx, query, offset, limit)
			if err != nil {
				return result, persistence.ProviderGraph{}, nil, "", err
			}
			graph, err := NormalizeMusicBrainzReleaseSearch(result)
			return result, graph, result.Raw, result.Created.UTC().Format(time.RFC3339Nano), err
		})
}

func matchingLocalRecheckArtistQuery(members []persistence.MatchingAcquisitionCapturedMember) (string, error) {
	tags, err := persistence.MatchingCapturedTagSets(members)
	if err != nil {
		return "", fmt.Errorf("project Local recheck capture tags: %w", err)
	}
	return policy.PlanArtistQuery(tags), nil
}
