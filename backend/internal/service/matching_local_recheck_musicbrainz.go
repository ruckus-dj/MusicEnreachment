package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/anyascii/go"
	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

const (
	matchingLocalRecheckArtistPageSize   = 100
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
	Snapshot   persistence.ProviderMatchingSnapshot
	Shortlist  []string
	CacheKeys  []string
	SearchKeys map[uuid.UUID]MatchingSearchKeys
	Evidence   []persistence.MatchingProviderLayoutEvidence
	Discovery  map[string][]byte
	NoResult   bool
	Reason     string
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
	if result.NoResult {
		return MatchingLocalRecheckMusicBrainzRetrieval{
			Evidence: result.Evidence, NoResult: true, Reason: result.Reason,
		}, nil
	}
	if len(result.CacheKeys) == 0 {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("%w: accepted cache keys are missing", ErrMatchingLocalRecheckMusicBrainzIncomplete)
	}
	last := result.Evidence[len(result.Evidence)-1]
	snapshot, err := service.cache.GetMusicBrainzMatchingSnapshot(
		ctx, last.Endpoint, last.ConfigurationIdentity, last.ReleaseKeys, result.CacheKeys,
	)
	if err != nil {
		if service.matchingLocalRecheckProviderChanged(ctx, source) {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, errMatchingLocalRecheckProviderChanged
		}
		return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("read MusicBrainz recovery snapshot: %w", err)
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
		Snapshot: snapshot, Shortlist: result.Shortlist, CacheKeys: result.CacheKeys,
		SearchKeys: result.SearchKeys, Evidence: result.Evidence, Reason: result.Reason,
	}, nil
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
		return service.finishLocalRecheckRetrieval(ctx, nil, expected, matchingLocalRecheckArtistNoResults, cachedOnly, scope)
	}
	top := (*artists.Values)[0]
	if strings.TrimSpace(top.Name) == "" {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("%w: accepted top artist has no name", ErrMatchingLocalRecheckMusicBrainzIncomplete)
	}
	artistID, err := canonicalMBID(top.ID)
	if err != nil {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("%w: accepted top artist has an invalid identity", ErrMatchingLocalRecheckMusicBrainzIncomplete)
	}
	if err := canonicalArtistCursor(artistID, 0); err != nil {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("%w: accepted top artist cursor is invalid", ErrMatchingLocalRecheckMusicBrainzIncomplete)
	}
	fit, available, err := MatchingArtistFit(members, top.Name)
	if err != nil {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("score MusicBrainz artist fit: %w", err)
	}
	if !available || fit < matchingLocalRecheckArtistFitMinimum {
		return service.finishLocalRecheckRetrieval(ctx, nil, expected, matchingLocalRecheckArtistNotFit, cachedOnly, scope)
	}

	headers := make([]MatchingReleaseHeader, 0)
	seen := make(map[string]struct{})
	var total *int
	for offset := 0; ; {
		key := fmt.Sprintf("artist-release-browse:%s:%d:%d", artistID, offset, matchingLocalRecheckArtistPageSize)
		browse, err := service.matchingCatalogPayload(ctx, cachedOnly, key, func() ([]byte, error) {
			response, err := service.browseReleasesByArtistForConfig(
				ctx, scope.Config, scope.Source, artistID, offset, matchingLocalRecheckArtistPageSize,
			)
			return response.Raw, err
		})
		if err != nil {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("browse MusicBrainz artist catalog: %w", err)
		}
		expected[key] = browse
		var page struct {
			Count    *int                                `json:"release-count"`
			Offset   *int                                `json:"release-offset"`
			Releases *[]musicBrainzMatchingReleaseHeader `json:"releases"`
		}
		if json.Unmarshal(browse, &page) != nil || page.Count == nil || page.Offset == nil || page.Releases == nil ||
			*page.Count < 0 || *page.Offset != offset || len(*page.Releases) > matchingLocalRecheckArtistPageSize ||
			len(*page.Releases) == 0 && *page.Offset < *page.Count ||
			*page.Offset+len(*page.Releases) > *page.Count {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("%w: accepted artist catalog page is malformed", ErrMatchingLocalRecheckMusicBrainzIncomplete)
		}
		if total != nil && *total != *page.Count {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("%w: accepted artist catalog count changed", ErrMatchingLocalRecheckMusicBrainzIncomplete)
		}
		total = page.Count
		for _, release := range *page.Releases {
			header, err := release.shortlistHeader()
			if err != nil {
				return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("%w: %v", ErrMatchingLocalRecheckMusicBrainzIncomplete, err)
			}
			if _, duplicate := seen[header.ID]; duplicate {
				return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("%w: accepted artist catalog contains duplicate releases", ErrMatchingLocalRecheckMusicBrainzIncomplete)
			}
			seen[header.ID] = struct{}{}
			headers = append(headers, header)
		}
		offset = *page.Offset + len(*page.Releases)
		if offset >= *page.Count {
			break
		}
	}
	if len(headers) == 0 {
		return service.finishLocalRecheckRetrieval(ctx, nil, expected, matchingLocalRecheckCatalogNoResults, cachedOnly, scope)
	}
	shortlist, err := RankMatchingReleaseShortlist(members, headers)
	if err != nil {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, fmt.Errorf("rank MusicBrainz release shortlist: %w", err)
	}
	return service.finishLocalRecheckRetrieval(ctx, shortlist, expected, "", cachedOnly, scope)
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
		if strings.HasPrefix(key, "artist-release-browse:") {
			evidence.PageKeys = append(evidence.PageKeys, key)
		} else {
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
		expected[key] = lookup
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
	tags := make([]map[string][]string, 0, len(members))
	for _, member := range members {
		var values map[string][]string
		if err := json.Unmarshal(member.Tags, &values); err != nil {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, err
		}
		tags = append(tags, values)
	}
	plan, artistBearing := policy.PlanFallbackQueries(tags)
	if artistBearing {
		return MatchingLocalRecheckMusicBrainzRetrieval{}, ErrMatchingLocalRecheckMusicBrainzIncomplete
	}
	history := make([]persistence.MatchingProviderLayoutEvidence, 0, len(plan.Stages))
	for _, stage := range plan.Stages {
		kind, prefix, ok := policy.ProviderKindForFallbackStage(stage.Kind)
		if !ok {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, ErrMatchingLocalRecheckMusicBrainzIncomplete
		}
		response, err := service.matchingRecheckFallbackSearch(ctx, providerScope, kind, stage.Query, stage.Offset, stage.Limit)
		if err != nil {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, err
		}
		key := fmt.Sprintf("%s:%d:%d:%s", prefix, stage.Offset, stage.Limit, stage.Query)
		searchScope, err := MatchingSearchScopeFromAcceptedFallback(kind, response.Raw, captures)
		if err != nil {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, err
		}
		result, err := service.finishLocalRecheckRetrieval(ctx, searchScope.RankedReleaseIDs, map[string][]byte{key: response.Raw}, "", false, providerScope)
		if err != nil {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, err
		}
		if err := sealLocalRecheckProviderRevision(&result); err != nil {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, err
		}
		history = append(history, result.Evidence...)
		result.SearchKeys = make(map[uuid.UUID]MatchingSearchKeys, len(members))
		for _, member := range members {
			if kind == "provider_recording_search" {
				result.SearchKeys[member.MemberID] = MatchingSearchKeys{Recording: key}
			} else {
				result.SearchKeys[member.MemberID] = MatchingSearchKeys{Release: key}
			}
		}
		layout, err := CalculateMatchingLayoutStage(ctx, captures, result.Shortlist, result.Snapshot, result.SearchKeys, nil, threshold)
		if err != nil {
			return MatchingLocalRecheckMusicBrainzRetrieval{}, err
		}
		switch layout.Decision.Status {
		case MatchingLayoutSelectionIndeterminate:
			return MatchingLocalRecheckMusicBrainzRetrieval{}, ErrMatchingLocalRecheckMusicBrainzIncomplete
		case MatchingLayoutSelectionSelected:
			result.Evidence = history
			return result, nil
		}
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
	var accepted []byte
	_, err := fetchProviderResponseForConfigAccepted(service, ctx, scope.Config, scope.Source, "release-lookup:"+strings.ToLower(releaseID),
		func(provider *musicbrainz.Provider) (musicbrainz.LookupResult, persistence.ProviderGraph, []byte, string, error) {
			result, err := provider.LookupRelease(ctx, releaseID)
			if err != nil {
				return result, persistence.ProviderGraph{}, nil, "", err
			}
			graph, err := NormalizeMusicBrainzReleaseLookup(result)
			return result, graph, result.Raw, "", err
		}, &accepted)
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

// matchingLocalRecheckArtistQuery derives the same album-artist-first query
// terms used by automatic reconciliation, after the saved encoding corrections
// already applied by MatchingLayoutRetrievalMembers.
func matchingLocalRecheckArtistQuery(members []persistence.MatchingAcquisitionCapturedMember) (string, error) {
	terms := make([]string, 0)
	for _, member := range members {
		var tags map[string][]string
		if err := json.Unmarshal(member.Tags, &tags); err != nil {
			return "", fmt.Errorf("decode Local recheck capture tags: %w", err)
		}
		albumArtist, present := sourceTagValues(tags, "ALBUMARTIST", "ALBUM ARTIST", "ALBUM_ARTIST")
		values := albumArtist
		if !present {
			values, _ = sourceTagValues(tags, "ARTIST")
		}
		for _, value := range values {
			if !hasNonWhitespaceRune(value) {
				continue
			}
			terms = append(terms, value, canonicalMatchingText(value), canonicalMatchingText(anyascii.Transliterate(value)))
		}
	}
	terms = stableUniqueMatchingValues(terms)
	if len(terms) == 0 {
		return "", nil
	}
	quoted := make([]string, len(terms))
	for i, term := range terms {
		quoted[i] = `artist:"` + escapeLucenePhrase(term) + `"`
	}
	if len(quoted) == 1 {
		return quoted[0], nil
	}
	return "(" + strings.Join(quoted, " OR ") + ")", nil
}
