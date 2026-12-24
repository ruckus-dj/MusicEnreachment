package catalog

import (
	"context"
	"errors"
	"fmt"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func (service *Catalog) recoveryParticipantCatalog(
	ctx context.Context,
	scope *Scope,
	members []persistence.MatchingAcquisitionCapturedMember,
	artistID string,
) ([]MatchingReleaseHeader, *persistence.MatchingCanonicalDependencies, error) {
	if scope == nil {
		return nil, nil, ErrSourceChanged
	}
	artistID, err := CanonicalMBID(artistID)
	if err != nil || !ValidMBID(artistID) {
		return nil, nil, fmt.Errorf("%w: accepted top artist has an invalid identity", ErrIncomplete)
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
	catalog, err := service.Transport.Discography(ctx, key, service.force)
	if err != nil {
		if errors.Is(err, persistence.ErrArtistDiscographyBusy) || errors.Is(err, ErrInvalidArtistDiscographyEvidence) {
			return nil, nil, fmt.Errorf("%w: %w", ErrIncomplete, err)
		}
		return nil, nil, fmt.Errorf("ensure MusicBrainz artist catalog: %w", err)
	}
	if catalog == nil || catalog.Key != key {
		return nil, nil, fmt.Errorf("%w: artist catalog source changed", ErrIncomplete)
	}
	headers, err := DiscographyHeaders(catalog)
	if err != nil {
		return nil, nil, err
	}

	data, err := service.Cache.ReadCanonicalMatchingData(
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
		return nil, nil, fmt.Errorf("%w: participant artist changed", ErrIncomplete)
	}
	discographyRefs := data.Dependencies.Discographies
	expectedRef := persistence.MatchingCanonicalDiscographyRef{
		ArtistMBID: artistID, ContentRevision: catalog.ContentRevision,
	}
	if len(discographyRefs) != 1 || discographyRefs[0] != expectedRef {
		return nil, nil, fmt.Errorf("%w: participant artist catalog changed", ErrIncomplete)
	}
	return headers, &data.Dependencies, nil
}

func (service *Catalog) matchingCatalogArtistFit(
	ctx context.Context,
	scope *Scope,
	members []persistence.MatchingAcquisitionCapturedMember,
	artistID string,
) (persistence.MatchingCanonicalData, bool, error) {
	canonicalScope := persistence.MatchingCanonicalScope{
		ProviderSourceID:      scope.Source.ID,
		ConfigurationIdentity: scope.Source.ConfigurationIdentity,
	}
	keys := []persistence.MatchingCanonicalKey{{Kind: "artist", MBID: artistID}}
	artistData, err := service.Cache.ReadCanonicalMatchingData(ctx, canonicalScope, keys, nil)
	if err != nil {
		return persistence.MatchingCanonicalData{}, false, err
	}
	if service.force || len(artistData.Missing) != 0 {
		_, err = service.Transport.Lookup(ctx, scope, "artist", artistID, service.force)
		if err != nil {
			return persistence.MatchingCanonicalData{}, false, fmt.Errorf("look up MusicBrainz artist: %w", err)
		}
		artistData, err = service.Cache.ReadCanonicalMatchingData(ctx, canonicalScope, keys, nil)
		if err != nil {
			return persistence.MatchingCanonicalData{}, false, err
		}
	}
	if len(artistData.Missing) != 0 || len(artistData.Entities) != 1 {
		return persistence.MatchingCanonicalData{}, false, ErrIncomplete
	}
	name, err := ArtistName(artistData.Entities[0])
	if err != nil {
		return persistence.MatchingCanonicalData{}, false, fmt.Errorf("%w: %v", ErrIncomplete, err)
	}
	fit, available, err := persistence.MatchingCapturedArtistFit(members, name)
	if err != nil {
		return persistence.MatchingCanonicalData{}, false, fmt.Errorf("score MusicBrainz artist fit: %w", err)
	}
	return artistData, available && fit >= ArtistFitMinimum, nil
}
