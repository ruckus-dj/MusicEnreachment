package service

import (
	"context"
	"errors"
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

// LookupArtistURLRelationsForConfig shares the exact artist lookup and its TTL
// with the provider catalog, while retaining the caller's configuration fence.
func (service *ProviderFetchService) LookupArtistURLRelationsForConfig(ctx context.Context, config settings.MusicBrainzConfig, mbid string) ([]musicbrainz.ArtistURLRelation, error) {
	id := strings.ToLower(strings.TrimSpace(mbid))
	if !validProviderMBID(id) {
		return nil, errors.New("invalid MusicBrainz artist id")
	}
	if raw, handled, err := persistence.MediaLookupResult(ctx, config.Identity, "artist", id); handled {
		if err != nil {
			return nil, err
		}
		if len(raw) == 0 {
			return nil, musicbrainz.ErrTemporarilyUnavailable
		}
		return musicbrainz.LookupURLRelations(raw)
	}
	source, err := service.cache.ResolveMusicBrainzSource(ctx, musicBrainzEndpoint(config), config.Identity)
	if err != nil {
		return nil, err
	}
	result, err := fetchProviderResponseForConfig(service, ctx, config, source, "artist-lookup:"+id,
		func(ctx context.Context, provider *musicbrainz.Provider) (musicbrainz.LookupResult, persistence.ProviderGraph, []byte, string, error) {
			result, err := provider.LookupArtist(ctx, id)
			if err != nil {
				return result, persistence.ProviderGraph{}, nil, "", err
			}
			graph, err := NormalizeMusicBrainzArtistLookup(result)
			return result, graph, result.Raw, "", err
		})
	if err != nil {
		return nil, err
	}
	return musicbrainz.LookupURLRelations(result.Raw)
}
