package catalog

import (
	"context"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// HydrateShortlist fills the selected layouts and their independent
// recording cards in the same provider scope used for discovery.
func (service *Catalog) HydrateShortlist(
	ctx context.Context,
	scope *Scope,
	ids []string,
) (persistence.ProviderMatchingSnapshot, error) {
	if len(ids) == 0 || len(ids) > persistence.MatchingReleaseShortlistLimit {
		return persistence.ProviderMatchingSnapshot{}, fmt.Errorf("%w: recovery shortlist must contain 1 to %d releases",
			ErrIncomplete, persistence.MatchingReleaseShortlistLimit)
	}
	return service.hydrateRecoveryUniverse(ctx, scope, ids)
}

// hydrateRecoveryUniverse hydrates each distinct release and its required
// recording cards. The discovery query limit does not bound the release set.
func (service *Catalog) hydrateRecoveryUniverse(
	ctx context.Context,
	scope *Scope,
	ids []string,
) (persistence.ProviderMatchingSnapshot, error) {
	var empty persistence.ProviderMatchingSnapshot
	if len(ids) == 0 {
		return empty, fmt.Errorf("%w: recovery universe has no releases", ErrIncomplete)
	}
	if scope == nil || scope.Config.Identity != scope.Source.ConfigurationIdentity ||
		scope.Source.Endpoint != Endpoint(scope.Config) {
		return empty, ErrSourceChanged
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
			return empty, fmt.Errorf("%w: invalid or duplicate recovery release identity", ErrIncomplete)
		}
		seen[id] = true
		releaseKeys = append(releaseKeys, persistence.MatchingCanonicalKey{Kind: "release", MBID: id})
		cacheKeys = append(cacheKeys, "release-lookup:"+id)
	}
	releases, err := service.Cache.ReadCanonicalMatchingData(ctx, canonicalScope, releaseKeys, nil)
	if err != nil {
		return empty, fmt.Errorf("read canonical recovery releases: %w", err)
	}
	for i, key := range releaseKeys {
		if (!service.force || service.refreshed[key.MBID]) && !slices.Contains(releases.Missing, key) {
			response, err := service.Cache.GetCurrentCachedResponse(ctx, scope.Source.ID, cacheKeys[i], scope.Config.Identity)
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
	// read does not supply scoring evidence: some recording cards may still be missing.
	layout, err := service.Cache.GetMusicBrainzMatchingSnapshot(ctx, scope.Source.Endpoint, scope.Config.Identity, ids, nil)
	if err != nil {
		return empty, fmt.Errorf("read recovery release layouts: %w", err)
	}
	if layout.Source.ID != scope.Source.ID || layout.Source.ProviderID != scope.Source.ProviderID {
		return empty, ErrSourceChanged
	}
	if err := validateLocalRecheckShortlist(layout, ids); err != nil {
		return empty, err
	}
	recordingIDs, err := persistence.MatchingRequiredRecordingIDs(layout.Releases)
	if err != nil {
		return empty, fmt.Errorf("%w: derive recovery recordings: %w", ErrIncomplete, err)
	}
	recordingKeys := make([]persistence.MatchingCanonicalKey, 0, len(recordingIDs))
	for _, id := range recordingIDs {
		recordingKeys = append(recordingKeys, persistence.MatchingCanonicalKey{Kind: "recording", MBID: id})
	}
	recordings, err := service.Cache.ReadCanonicalMatchingData(ctx, canonicalScope, recordingKeys, nil)
	if err != nil {
		return empty, fmt.Errorf("read canonical recovery recordings: %w", err)
	}
	cards := make(map[string]bool, len(recordingIDs))
	for _, entity := range layout.ProjectionEntities {
		if entity.IsStoredRecording() {
			cards[entity.ProviderKey] = true
		}
	}
	missing := make(map[persistence.MatchingCanonicalKey]bool, len(recordings.Missing))
	for _, key := range recordings.Missing {
		missing[key] = true
	}
	var needed []string
	for _, key := range recordingKeys {
		if service.force || !cards[key.MBID] || missing[key] {
			needed = append(needed, key.MBID)
		}
	}
	if browser, ok := service.Transport.(interface {
		BrowseMissingRecordings(context.Context, persistence.MatchingCanonicalScope, []string, []string, bool) ([]string, error)
	}); ok && len(needed) > 0 {
		needed, err = browser.BrowseMissingRecordings(ctx, canonicalScope, ids, needed, service.force)
		if err != nil {
			return empty, err
		}
	}
	for _, id := range needed {
		if err := service.fetchRecoveryCard(ctx, scope, persistence.MatchingCanonicalKey{Kind: "recording", MBID: id}); err != nil {
			return empty, err
		}
	}

	snapshot, err := service.Cache.GetCanonicalMusicBrainzMatchingSnapshot(
		ctx, scope.Source.Endpoint, scope.Config.Identity, ids, cacheKeys,
	)
	if err != nil {
		return empty, fmt.Errorf("%w: read canonical recovery snapshot: %w", ErrIncomplete, err)
	}
	if snapshot.Source.ID != scope.Source.ID || snapshot.Source.ProviderID != scope.Source.ProviderID {
		return empty, ErrSourceChanged
	}
	if err := validateLocalRecheckShortlist(snapshot, ids); err != nil {
		return empty, err
	}
	for i, key := range cacheKeys {
		response := snapshot.Responses[key]
		if response == nil || musicbrainz.ValidateLookupPayload("release", ids[i], response.Payload) != nil {
			return empty, fmt.Errorf("%w: missing or invalid accepted response %q", ErrIncomplete, key)
		}
	}
	finalIDs, err := persistence.MatchingRequiredRecordingIDs(snapshot.Releases)
	if err != nil || !slices.Equal(recordingIDs, finalIDs) {
		return empty, fmt.Errorf("%w: required recovery recordings changed", ErrIncomplete)
	}

	if err := requireRecordingCards(snapshot); err != nil {
		return empty, err
	}
	// The canonical snapshot can represent absent optional entities. Require all
	// selected releases and recordings to be usable at the captured revisions.
	keys := append(releaseKeys, recordingKeys...)
	data, err := service.Cache.ReadCanonicalMatchingData(ctx, canonicalScope, keys, nil)
	if err != nil {
		return empty, fmt.Errorf("verify canonical recovery cards: %w", err)
	}
	if len(data.Missing) != 0 || !Compatible(&data.Dependencies, snapshot.CanonicalDependencies) {
		return empty, fmt.Errorf("%w: canonical recovery cards are missing or changed", ErrIncomplete)
	}
	// The snapshot reader initializes score entries even for lookup keys.
	// Recovery uses ranks for discovery, not search scores for scoring.
	snapshot.SearchScores = nil
	return snapshot, nil
}

func (service *Catalog) fetchRecoveryCard(
	ctx context.Context, scope *Scope, key persistence.MatchingCanonicalKey,
) error {
	_, err := service.Transport.Lookup(ctx, scope, key.Kind, key.MBID, service.force)
	if err != nil {
		return fmt.Errorf("look up recovery %s %s: %w", key.Kind, key.MBID, err)
	}
	return nil
}

// A canonical projection may describe absent recordings. Matching requires
// every recording on the selected tracklists to be present in that projection.
func requireRecordingCards(snapshot persistence.ProviderMatchingSnapshot) error {
	if snapshot.CanonicalDependencies == nil {
		return ErrIncomplete
	}
	present := make(map[string]bool)
	for _, ref := range snapshot.CanonicalDependencies.Entities {
		if ref.Kind == "recording" && !ref.Absent && ref.ContentRevision > 0 {
			present[ref.MBID] = true
		}
	}
	for _, release := range snapshot.Releases {
		for _, track := range release.Tracks {
			if !present[track.RecordingProviderKey] {
				return fmt.Errorf("%w: missing recording %q", ErrIncomplete, track.RecordingProviderKey)
			}
		}
	}
	return nil
}
