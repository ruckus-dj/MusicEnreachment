package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func (service *ProviderFetchService) recoveryParticipantCatalog(
	ctx context.Context,
	scope *matchingLocalRecheckProviderScope,
	members []persistence.MatchingAcquisitionCapturedMember,
	artistID string,
) ([]MatchingReleaseHeader, *persistence.MatchingCanonicalDependencies, error) {
	if scope == nil {
		return nil, nil, errMatchingLocalRecheckProviderChanged
	}
	artistID, err := canonicalMBID(artistID)
	if err != nil || !validProviderMBID(artistID) {
		return nil, nil, fmt.Errorf("%w: accepted top artist has an invalid identity", ErrMatchingLocalRecheckMusicBrainzIncomplete)
	}
	artistData, fits, err := service.matchingCatalogArtistFit(ctx, scope, members, artistID)
	if err != nil {
		return nil, nil, err
	}
	if !fits {
		return nil, &artistData.Dependencies, nil
	}

	key := persistence.ArtistDiscographyKey{
		ProviderSourceID:      scope.Source.ID,
		ConfigurationIdentity: scope.Source.ConfigurationIdentity,
		ArtistMBID:            artistID,
	}
	catalog, err := service.EnsureArtistDiscographySnapshotForSource(ctx, key)
	if err != nil {
		if errors.Is(err, persistence.ErrArtistDiscographyBusy) || errors.Is(err, ErrInvalidArtistDiscographyEvidence) {
			return nil, nil, fmt.Errorf("%w: %w", ErrMatchingLocalRecheckMusicBrainzIncomplete, err)
		}
		return nil, nil, fmt.Errorf("ensure MusicBrainz artist catalog: %w", err)
	}
	if catalog == nil || catalog.Key != key {
		return nil, nil, fmt.Errorf("%w: artist catalog source changed", ErrMatchingLocalRecheckMusicBrainzIncomplete)
	}
	headers, err := matchingDiscographyHeaders(catalog)
	if err != nil {
		return nil, nil, err
	}

	data, err := service.ReadCanonicalMatchingData(
		ctx,
		artistData.Dependencies.Scope,
		[]persistence.MatchingCanonicalKey{{Kind: "artist", MBID: artistID}},
		[]string{artistID},
	)
	if err != nil {
		return nil, nil, fmt.Errorf("read MusicBrainz participant catalog dependencies: %w", err)
	}
	artistRefs := data.Dependencies.Entities
	if len(artistRefs) != 1 || artistRefs[0] != artistData.Entities[0].Ref {
		return nil, nil, fmt.Errorf("%w: participant artist changed", ErrMatchingLocalRecheckMusicBrainzIncomplete)
	}
	discographyRefs := data.Dependencies.Discographies
	expectedRef := persistence.MatchingCanonicalDiscographyRef{
		ArtistMBID: artistID, ContentRevision: catalog.ContentRevision,
	}
	if len(discographyRefs) != 1 || discographyRefs[0] != expectedRef {
		return nil, nil, fmt.Errorf("%w: participant artist catalog changed", ErrMatchingLocalRecheckMusicBrainzIncomplete)
	}
	return headers, &data.Dependencies, nil
}

func (service *ProviderFetchService) matchingCatalogArtistFit(
	ctx context.Context,
	scope *matchingLocalRecheckProviderScope,
	members []persistence.MatchingAcquisitionCapturedMember,
	artistID string,
) (persistence.MatchingCanonicalData, bool, error) {
	canonicalScope := persistence.MatchingCanonicalScope{
		ProviderSourceID:      scope.Source.ID,
		ConfigurationIdentity: scope.Source.ConfigurationIdentity,
	}
	keys := []persistence.MatchingCanonicalKey{{Kind: "artist", MBID: artistID}}
	artistData, err := service.ReadCanonicalMatchingData(ctx, canonicalScope, keys, nil)
	if err != nil {
		return persistence.MatchingCanonicalData{}, false, err
	}
	if len(artistData.Missing) != 0 {
		_, err = fetchProviderResponseForConfig(
			service, ctx, scope.Config, scope.Source, "artist-lookup:"+artistID,
			func(provider *musicbrainz.Provider) (musicbrainz.LookupResult, persistence.ProviderGraph, []byte, string, error) {
				lookup, err := provider.LookupArtist(ctx, artistID)
				if err != nil {
					return lookup, persistence.ProviderGraph{}, nil, "", err
				}
				graph, err := NormalizeMusicBrainzArtistLookup(lookup)
				return lookup, graph, lookup.Raw, "", err
			},
		)
		if err != nil {
			return persistence.MatchingCanonicalData{}, false, fmt.Errorf("look up MusicBrainz artist: %w", err)
		}
		artistData, err = service.ReadCanonicalMatchingData(ctx, canonicalScope, keys, nil)
		if err != nil {
			return persistence.MatchingCanonicalData{}, false, err
		}
	}
	if len(artistData.Missing) != 0 || len(artistData.Entities) != 1 {
		return persistence.MatchingCanonicalData{}, false, ErrMatchingLocalRecheckMusicBrainzIncomplete
	}
	name, err := matchingCanonicalArtistName(artistData.Entities[0])
	if err != nil {
		return persistence.MatchingCanonicalData{}, false, fmt.Errorf("%w: %v", ErrMatchingLocalRecheckMusicBrainzIncomplete, err)
	}
	fit, available, err := MatchingArtistFit(members, name)
	if err != nil {
		return persistence.MatchingCanonicalData{}, false, fmt.Errorf("score MusicBrainz artist fit: %w", err)
	}
	return artistData, available && fit >= matchingLocalRecheckArtistFitMinimum, nil
}
