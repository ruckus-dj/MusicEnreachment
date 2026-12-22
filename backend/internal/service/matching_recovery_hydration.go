package service

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// hydrateRecoveryShortlist fills the selected layouts and their direct
// recording cards in the same provider scope used for discovery.
func (service *ProviderFetchService) hydrateRecoveryShortlist(
	ctx context.Context,
	scope *matchingLocalRecheckProviderScope,
	ids []string,
) (persistence.ProviderMatchingSnapshot, error) {
	if len(ids) == 0 || len(ids) > MatchingReleaseShortlistLimit {
		return persistence.ProviderMatchingSnapshot{}, fmt.Errorf("%w: recovery shortlist must contain 1 to %d releases",
			ErrMatchingLocalRecheckMusicBrainzIncomplete, MatchingReleaseShortlistLimit)
	}
	return service.hydrateRecoveryUniverse(ctx, scope, ids)
}

// hydrateRecoveryUniverse hydrates each distinct release and its required
// recording cards. The discovery query limit does not bound the release set.
func (service *ProviderFetchService) hydrateRecoveryUniverse(
	ctx context.Context,
	scope *matchingLocalRecheckProviderScope,
	ids []string,
) (persistence.ProviderMatchingSnapshot, error) {
	var empty persistence.ProviderMatchingSnapshot
	if len(ids) == 0 {
		return empty, fmt.Errorf("%w: recovery universe has no releases", ErrMatchingLocalRecheckMusicBrainzIncomplete)
	}
	if scope == nil || scope.Config.Identity != scope.Source.ConfigurationIdentity ||
		musicBrainzEndpoint(scope.Config) != scope.Source.Endpoint {
		return empty, errMatchingLocalRecheckProviderChanged
	}
	canonicalScope := persistence.MatchingCanonicalScope{
		ProviderSourceID: scope.Source.ID, ConfigurationIdentity: scope.Source.ConfigurationIdentity,
	}
	releaseKeys := make([]persistence.MatchingCanonicalKey, 0, len(ids))
	cacheKeys := make([]string, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		parsed, err := uuid.Parse(id)
		if err != nil || parsed == uuid.Nil || parsed.String() != id || seen[id] {
			return empty, fmt.Errorf("%w: invalid or duplicate recovery release identity", ErrMatchingLocalRecheckMusicBrainzIncomplete)
		}
		seen[id] = true
		releaseKeys = append(releaseKeys, persistence.MatchingCanonicalKey{Kind: "release", MBID: id})
		cacheKeys = append(cacheKeys, "release-lookup:"+id)
	}
	releases, err := service.cache.ReadCanonicalMatchingData(ctx, canonicalScope, releaseKeys, nil)
	if err != nil {
		return empty, fmt.Errorf("read canonical recovery releases: %w", err)
	}
	for i, key := range releaseKeys {
		if !slices.Contains(releases.Missing, key) {
			response, err := service.cache.GetCurrentCachedResponse(ctx, scope.Source.ID, cacheKeys[i], scope.Config.Identity)
			if err != nil {
				return empty, fmt.Errorf("read recovery release lookup %s: %w", key.MBID, err)
			}
			if response != nil && musicbrainz.ValidateLookupPayload("release", key.MBID, response.Payload) == nil {
				continue
			}
		}
		if err := service.fetchRecoveryCard(ctx, scope, key); err != nil {
			return empty, err
		}
	}

	// Use only the selected layouts to discover required IDs. This preliminary
	// read does not supply scoring evidence: some direct cards may still be missing.
	layout, err := service.cache.GetMusicBrainzMatchingSnapshot(ctx, scope.Source.Endpoint, scope.Config.Identity, ids, nil)
	if err != nil {
		return empty, fmt.Errorf("read recovery release layouts: %w", err)
	}
	if layout.Source.ID != scope.Source.ID || layout.Source.ProviderID != scope.Source.ProviderID {
		return empty, errMatchingLocalRecheckProviderChanged
	}
	if err := validateLocalRecheckShortlist(layout, ids); err != nil {
		return empty, err
	}
	recordingIDs, err := persistence.MatchingRequiredRecordingIDs(layout.Releases)
	if err != nil {
		return empty, fmt.Errorf("%w: derive recovery recordings: %w", ErrMatchingLocalRecheckMusicBrainzIncomplete, err)
	}
	recordingKeys := make([]persistence.MatchingCanonicalKey, 0, len(recordingIDs))
	for _, id := range recordingIDs {
		recordingKeys = append(recordingKeys, persistence.MatchingCanonicalKey{Kind: "recording", MBID: id})
	}
	recordings, err := service.cache.ReadCanonicalMatchingData(ctx, canonicalScope, recordingKeys, nil)
	if err != nil {
		return empty, fmt.Errorf("read canonical recovery recordings: %w", err)
	}
	direct := make(map[string]bool, len(recordingIDs))
	for _, entity := range layout.ProjectionEntities {
		if entity.Kind != "recording" {
			continue
		}
		var evidence map[string]json.RawMessage
		if err := json.Unmarshal(entity.FieldEvidence, &evidence); err != nil {
			return empty, fmt.Errorf("%w: read recovery recording %s evidence: %w",
				ErrMatchingLocalRecheckMusicBrainzIncomplete, entity.ProviderKey, err)
		}
		_, direct[entity.ProviderKey] = evidence[persistence.DirectRecordingLookupEvidence]
	}
	missing := make(map[persistence.MatchingCanonicalKey]bool, len(recordings.Missing))
	for _, key := range recordings.Missing {
		missing[key] = true
	}
	for _, key := range recordingKeys {
		if direct[key.MBID] && !missing[key] {
			continue
		}
		if err := service.fetchRecoveryCard(ctx, scope, key); err != nil {
			return empty, err
		}
	}

	snapshot, err := service.cache.GetCanonicalMusicBrainzMatchingSnapshot(
		ctx, scope.Source.Endpoint, scope.Config.Identity, ids, cacheKeys,
	)
	if err != nil {
		return empty, fmt.Errorf("%w: read canonical recovery snapshot: %w", ErrMatchingLocalRecheckMusicBrainzIncomplete, err)
	}
	if snapshot.Source.ID != scope.Source.ID || snapshot.Source.ProviderID != scope.Source.ProviderID {
		return empty, errMatchingLocalRecheckProviderChanged
	}
	if err := validateLocalRecheckShortlist(snapshot, ids); err != nil {
		return empty, err
	}
	for i, key := range cacheKeys {
		response := snapshot.Responses[key]
		if response == nil || musicbrainz.ValidateLookupPayload("release", ids[i], response.Payload) != nil {
			return empty, fmt.Errorf("%w: missing or invalid accepted response %q", ErrMatchingLocalRecheckMusicBrainzIncomplete, key)
		}
	}
	finalIDs, err := persistence.MatchingRequiredRecordingIDs(snapshot.Releases)
	if err != nil || !slices.Equal(recordingIDs, finalIDs) {
		return empty, fmt.Errorf("%w: required recovery recordings changed", ErrMatchingLocalRecheckMusicBrainzIncomplete)
	}

	// The canonical snapshot can represent absent optional entities. Require all
	// selected releases and recordings to be usable at the captured revisions.
	keys := append(releaseKeys, recordingKeys...)
	data, err := service.cache.ReadCanonicalMatchingData(ctx, canonicalScope, keys, nil)
	if err != nil {
		return empty, fmt.Errorf("verify canonical recovery cards: %w", err)
	}
	if len(data.Missing) != 0 || !matchingLocalCanonicalRefsCompatible(&data.Dependencies, snapshot.CanonicalDependencies) {
		return empty, fmt.Errorf("%w: canonical recovery cards are missing or changed", ErrMatchingLocalRecheckMusicBrainzIncomplete)
	}
	// The snapshot reader initializes score entries even for lookup keys.
	// Recovery uses ranks for discovery, not search scores for scoring.
	snapshot.SearchScores = nil
	return snapshot, nil
}

func (service *ProviderFetchService) fetchRecoveryCard(
	ctx context.Context, scope *matchingLocalRecheckProviderScope, key persistence.MatchingCanonicalKey,
) error {
	_, err := fetchProviderResponseForConfig(
		service, ctx, scope.Config, scope.Source, key.Kind+"-lookup:"+key.MBID,
		func(provider *musicbrainz.Provider) (musicbrainz.LookupResult, persistence.ProviderGraph, []byte, string, error) {
			lookup := provider.LookupRelease
			normalize := NormalizeMusicBrainzReleaseLookup
			if key.Kind == "recording" {
				lookup = provider.LookupRecording
				normalize = NormalizeMusicBrainzRecordingLookup
			}
			result, err := lookup(ctx, key.MBID)
			if err != nil {
				return result, persistence.ProviderGraph{}, nil, "", err
			}
			graph, err := normalize(result)
			return result, graph, result.Raw, "", err
		},
	)
	if err != nil {
		return fmt.Errorf("look up recovery %s %s: %w", key.Kind, key.MBID, err)
	}
	return nil
}
