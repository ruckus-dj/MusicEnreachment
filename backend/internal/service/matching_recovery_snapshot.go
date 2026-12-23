package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

// RecoveryRecordings memoizes direct recording observations for one sequential
// diagnostic run pinned to one provider configuration. A nil map disables reuse.
type RecoveryRecordings map[string]persistence.MatchingProjectionEntity

// FetchRecoverySnapshot captures live evidence for CheckRecoveryEdition only.
// It makes one release lookup and one sequential direct lookup per distinct
// uncached recording in the normalized layout. It does not create an accepted
// cache revision, a canonical dependency fence, or any database identities.
func (cache RecoveryRecordings) FetchRecoverySnapshot(
	ctx context.Context,
	provider *musicbrainz.Provider,
	releaseID string,
) (persistence.ProviderMatchingSnapshot, error) {
	var empty persistence.ProviderMatchingSnapshot
	if provider == nil {
		return empty, errors.New("musicbrainz provider is required for recovery")
	}
	releaseID = strings.ToLower(strings.TrimSpace(releaseID))
	result, err := provider.LookupRelease(ctx, releaseID)
	if err != nil {
		return empty, fmt.Errorf("lookup recovery release %q: %w", releaseID, err)
	}
	graph, err := NormalizeMusicBrainzReleaseLookup(result)
	if err != nil {
		return empty, fmt.Errorf("normalize recovery release %q: %w", releaseID, err)
	}
	release, err := recoveryReleaseLayout(graph, releaseID, result.Raw)
	if err != nil {
		return empty, err
	}

	snapshot := persistence.ProviderMatchingSnapshot{Releases: []catalogdb.MatchingRelease{release}}
	ids, err := persistence.MatchingRequiredRecordingIDs(snapshot.Releases)
	if err != nil {
		return empty, err
	}
	snapshot.ProjectionEntities = make([]persistence.MatchingProjectionEntity, 0, len(ids))
	for _, id := range ids {
		entity, found := cache[id]
		if !found {
			entity, err = fetchRecoveryRecording(ctx, provider, id)
			if err != nil {
				return empty, err
			}
			if cache != nil {
				cache[id] = entity
			}
		}
		// The snapshot owns its evidence, including when a later call reuses it.
		entity.Fields = cloneJSON(entity.Fields)
		entity.FieldEvidence = cloneJSON(entity.FieldEvidence)
		entity.RawSource = cloneJSON(entity.RawSource)
		snapshot.ProjectionEntities = append(snapshot.ProjectionEntities, entity)
	}
	if err := persistence.ProjectRecoveryTracks(&snapshot); err != nil {
		return empty, fmt.Errorf("project recovery release %q tracks: %w", releaseID, err)
	}
	return snapshot, nil
}

func recoveryReleaseLayout(
	graph persistence.ProviderGraph, id string, raw json.RawMessage,
) (catalogdb.MatchingRelease, error) {
	var release catalogdb.MatchingRelease
	entity, found := recoveryGraphEntity(graph, "release", id)
	if !found || !entity.Complete || len(graph.Releases) != 1 || graph.Releases[0].ProviderKey != id {
		return release, fmt.Errorf("%w: incomplete recovery release %q", persistence.ErrMatchingCanonicalGraphUnavailable, id)
	}
	var fields struct {
		Credits           []json.RawMessage                     `json:"artist-credit"`
		NormalizedCredits []json.RawMessage                     `json:"normalized_artist_credits"`
		Tracks            []persistence.ProviderNormalizedTrack `json:"normalized_tracks"`
	}
	if err := json.Unmarshal(entity.Fields, &fields); err != nil {
		return release, fmt.Errorf("decode recovery release %q layout: %w", id, err)
	}
	completeCredits := fields.Credits != nil && fields.NormalizedCredits != nil &&
		len(fields.Credits) == len(graph.Credits) && len(fields.NormalizedCredits) == len(graph.Credits)
	completeTracks := fields.Tracks != nil && len(fields.Tracks) == len(graph.Tracks)
	if !completeCredits || !completeTracks {
		return release, fmt.Errorf("%w: missing recovery release %q credits or tracks", persistence.ErrMatchingCanonicalGraphUnavailable, id)
	}

	release = catalogdb.MatchingRelease{
		ID: graph.Releases[0].ID, ProviderKey: id, Name: entity.Name, Complete: entity.Complete,
		Fields: entity.Fields, FieldEvidence: entity.FieldEvidence, RawSource: raw, Authority: entity.Authority,
		Credits: make([]catalogdb.MatchingReleaseCredit, 0, len(graph.Credits)),
		Tracks:  make([]catalogdb.MatchingReleaseTrack, len(fields.Tracks)),
	}
	artistKeys := make(map[string]string, len(graph.Artists))
	for _, artist := range graph.Artists {
		artistKeys[artist.ID.String()] = artist.ProviderKey
	}
	for _, credit := range graph.Credits {
		release.Credits = append(release.Credits, catalogdb.MatchingReleaseCredit{
			Position: credit.Position, ArtistProviderKey: artistKeys[credit.ArtistID.String()],
			Name: credit.Name, NameJoinPhrase: credit.NameJoinPhrase, Authority: entity.Authority,
		})
	}
	for i, track := range fields.Tracks {
		release.Tracks[i] = catalogdb.MatchingReleaseTrack{
			ID: track.ID, Medium: track.Medium, Position: track.Position, DisplayedNumber: track.DisplayedNumber,
			RecordingProviderKey: track.RecordingProviderKey, ReleaseLengthMS: track.LengthMS,
			Authority: entity.FieldEvidence["normalized_tracks"].Authority,
		}
	}
	return release, nil
}

func fetchRecoveryRecording(
	ctx context.Context, provider *musicbrainz.Provider, id string,
) (persistence.MatchingProjectionEntity, error) {
	var projection persistence.MatchingProjectionEntity
	observation, err := provider.LookupRecording(ctx, id)
	if err != nil {
		return projection, fmt.Errorf("lookup recovery recording %q: %w", id, err)
	}
	graph, err := NormalizeMusicBrainzRecordingLookup(observation)
	if err != nil {
		return projection, fmt.Errorf("normalize recovery recording %q: %w", id, err)
	}
	entity, found := recoveryGraphEntity(graph, "recording", id)
	_, direct := entity.FieldEvidence[persistence.DirectRecordingLookupEvidence]
	if !found || !direct {
		return projection, fmt.Errorf("%w: missing direct recovery recording %q", persistence.ErrMatchingRecordingCardsUnavailable, id)
	}
	evidence, err := json.Marshal(entity.FieldEvidence)
	if err != nil {
		return projection, fmt.Errorf("encode recovery recording %q evidence: %w", id, err)
	}
	return persistence.MatchingProjectionEntity{
		Kind: entity.Kind, ProviderKey: id, Name: entity.Name, Fields: entity.Fields,
		RawSource: observation.Raw, FieldEvidence: evidence, Authority: entity.Authority, Complete: entity.Complete,
	}, nil
}

func recoveryGraphEntity(graph persistence.ProviderGraph, kind, id string) (persistence.ProviderSourceEntity, bool) {
	for _, entity := range graph.Entities {
		if entity.Kind == kind && entity.ProviderKey == id {
			return entity, true
		}
	}
	return persistence.ProviderSourceEntity{}, false
}
