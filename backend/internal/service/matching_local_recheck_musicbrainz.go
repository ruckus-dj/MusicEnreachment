package service

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/catalog"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// RetrieveMatchingLocalRecheckMusicBrainzAtSource performs the same bounded
// retrieval against the exact captured endpoint and configuration identity.
// Every request uses the captured provider; a configuration change fails closed
// before or during the exchange rather than switching endpoints.
func (service *ProviderFetchService) RetrieveMatchingLocalRecheckMusicBrainzAtSource(
	ctx context.Context,
	captures []persistence.IncomingGroupingCapture,
	_ float64,
	source persistence.AutomaticFallbackProviderSource,
) (catalog.Candidates, error) {
	if service == nil || service.registry == nil || service.cache == nil || service.factory == nil {
		return catalog.Candidates{}, fmt.Errorf("MusicBrainz provider fetch service is unavailable")
	}
	if err := ctx.Err(); err != nil {
		return catalog.Candidates{}, err
	}
	scope, err := service.matchingLocalRecheckProviderScope(ctx, source)
	if err != nil {
		return catalog.Candidates{}, err
	}
	members, err := MatchingLayoutRetrievalMembers(captures)
	if err != nil {
		return catalog.Candidates{}, err
	}
	result, err := service.musicBrainzCatalog(scope).Candidates(ctx, members, domain.Default)
	if stop := musicBrainzDeliveryInterruption(ctx, err); stop != nil {
		return catalog.Candidates{}, stop
	}
	if err != nil {
		if service.matchingLocalRecheckProviderChanged(ctx, source) {
			return catalog.Candidates{}, mbcatalog.ErrSourceChanged
		}
		return catalog.Candidates{}, err
	}
	return result, nil
}

// mbcatalog.Scope revalidates the captured source against the
// saved configuration and returns the immutable provider inputs for one run.
func (service *ProviderFetchService) matchingLocalRecheckProviderScope(
	ctx context.Context, source persistence.AutomaticFallbackProviderSource,
) (*mbcatalog.Scope, error) {
	if source.ID == uuid.Nil || source.ProviderID == uuid.Nil ||
		source.Endpoint == "" || source.ConfigurationIdentity == "" {
		return nil, mbcatalog.ErrSourceChanged
	}
	config, err := service.registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("read MusicBrainz provider configuration: %w", err)
	}
	if config.Identity == "" {
		return nil, ErrMusicBrainzConfigurationMissing
	}
	if config.Identity != source.ConfigurationIdentity || musicBrainzEndpoint(config) != source.Endpoint {
		return nil, mbcatalog.ErrSourceChanged
	}
	resolved, err := service.cache.ResolveMusicBrainzSource(ctx, source.Endpoint, source.ConfigurationIdentity)
	if err != nil {
		if service.matchingLocalRecheckProviderChanged(ctx, source) {
			return nil, mbcatalog.ErrSourceChanged
		}
		return nil, err
	}
	if resolved.ID != source.ID || resolved.ProviderID != source.ProviderID ||
		resolved.Endpoint != source.Endpoint || resolved.ConfigurationIdentity != source.ConfigurationIdentity {
		return nil, mbcatalog.ErrSourceChanged
	}
	return &mbcatalog.Scope{Config: config, Source: resolved}, nil
}

func (service *ProviderFetchService) matchingLocalRecheckProviderChanged(ctx context.Context, source persistence.AutomaticFallbackProviderSource) bool {
	config, err := service.registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		return false
	}
	return config.Identity != source.ConfigurationIdentity || musicBrainzEndpoint(config) != source.Endpoint
}

// SearchArtists runs one artist search on the captured source.
func (transport catalogTransport) SearchArtists(ctx context.Context, scope *mbcatalog.Scope, query string, offset, limit int) (musicbrainz.SearchResult, error) {
	canonicalQuery := strings.TrimSpace(query)
	return fetchProviderResponseForConfig(transport.service, ctx, scope.Config, scope.Source, mbcatalog.SearchKey("artist", offset, limit, canonicalQuery),
		func(ctx context.Context, provider *musicbrainz.Provider) (musicbrainz.SearchResult, persistence.ProviderGraph, []byte, string, error) {
			result, err := provider.SearchArtists(ctx, canonicalQuery, offset, limit)
			if err != nil {
				return result, persistence.ProviderGraph{}, nil, "", err
			}
			graph, err := NormalizeMusicBrainzArtistSearch(result)
			return result, graph, result.Raw, result.Created.UTC().Format(time.RFC3339Nano), err
		})
}

// Search runs one artistless fallback stage.
func (transport catalogTransport) Search(ctx context.Context, scope *mbcatalog.Scope, kind, query string, offset, limit int) (musicbrainz.SearchResult, error) {
	if kind == "provider_recording_search" {
		return fetchProviderResponseForConfig(transport.service, ctx, scope.Config, scope.Source, mbcatalog.SearchKey("recording", offset, limit, query),
			func(ctx context.Context, provider *musicbrainz.Provider) (musicbrainz.SearchResult, persistence.ProviderGraph, []byte, string, error) {
				result, err := provider.SearchRecordings(ctx, query, offset, limit)
				if err != nil {
					return result, persistence.ProviderGraph{}, nil, "", err
				}
				graph, err := NormalizeMusicBrainzRecordingSearch(result)
				return result, graph, result.Raw, result.Created.UTC().Format(time.RFC3339Nano), err
			})
	}
	return fetchProviderResponseForConfig(transport.service, ctx, scope.Config, scope.Source, mbcatalog.SearchKey("release", offset, limit, query),
		func(ctx context.Context, provider *musicbrainz.Provider) (musicbrainz.SearchResult, persistence.ProviderGraph, []byte, string, error) {
			result, err := provider.SearchReleases(ctx, query, offset, limit)
			if err != nil {
				return result, persistence.ProviderGraph{}, nil, "", err
			}
			graph, err := NormalizeMusicBrainzReleaseSearch(result)
			return result, graph, result.Raw, result.Created.UTC().Format(time.RFC3339Nano), err
		})
}

type MatchingLocalRecheckRetrievalResult = mbcatalog.Continuation
type MatchingLocalRecheckTargetWitness = mbcatalog.TargetWitness
type MatchingLocalRecheckContinuationOwner = mbcatalog.Owner

var ErrMatchingLocalRecheckMusicBrainzIncomplete = mbcatalog.ErrIncomplete

type catalogTransport struct {
	service  *ProviderFetchService
	recovery bool
}

func (service *ProviderFetchService) musicBrainzCatalog(scope *mbcatalog.Scope) *mbcatalog.Catalog {
	return &mbcatalog.Catalog{Scope: scope, Cache: service.cache, Transport: catalogTransport{service: service}}
}

func (service *ProviderFetchService) ResumeMatchingLocalRecheckMusicBrainz(ctx context.Context, source persistence.AutomaticFallbackProviderSource, captures []persistence.IncomingGroupingCapture, result mbcatalog.Continuation) (catalog.Candidates, error) {
	members, err := MatchingLayoutRetrievalMembers(captures)
	if err != nil {
		return catalog.Candidates{}, mbcatalog.ErrCacheMiss
	}
	if err := mbcatalog.ValidateContinuation(result); err != nil {
		return catalog.Candidates{}, fmt.Errorf("%w: %w", mbcatalog.ErrCacheMiss, err)
	}
	if service == nil || service.registry == nil || service.cache == nil {
		return catalog.Candidates{}, mbcatalog.ErrCacheMiss
	}
	scope, err := service.matchingLocalRecheckProviderScope(ctx, source)
	if err != nil {
		return catalog.Candidates{}, err
	}
	accepted := mbcatalog.Catalog{Scope: scope, Cache: service.cache, Accepted: &result}
	retrieval, err := accepted.Candidates(ctx, members, domain.CacheOnly)
	if err != nil && service.matchingLocalRecheckProviderChanged(ctx, source) {
		return catalog.Candidates{}, mbcatalog.ErrSourceChanged
	}
	return retrieval, err
}

func (transport catalogTransport) Lookup(ctx context.Context, scope *mbcatalog.Scope, kind, id string, fresh bool) ([]byte, error) {
	mode := providerReadReuse
	if fresh {
		mode = providerReadFresh
	}
	var accepted []byte
	_, err := fetchProviderResponsePinnedWithMode(transport.service, ctx, scope.Config, scope.Source, mbcatalog.LookupKey(kind, id),
		func(ctx context.Context, provider *musicbrainz.Provider) (musicbrainz.LookupResult, persistence.ProviderGraph, []byte, string, error) {
			lookup, normalize := provider.LookupRelease, NormalizeMusicBrainzReleaseLookup
			switch kind {
			case "artist":
				lookup, normalize = provider.LookupArtist, NormalizeMusicBrainzArtistLookup
			case "recording":
				lookup, normalize = provider.LookupRecording, NormalizeMusicBrainzRecordingLookup
			case "release":
			default:
				return musicbrainz.LookupResult{}, persistence.ProviderGraph{}, nil, "", fmt.Errorf("invalid lookup kind %q", kind)
			}
			result, err := lookup(ctx, id)
			if err != nil {
				return result, persistence.ProviderGraph{}, nil, "", err
			}
			graph, err := normalize(result)
			return result, graph, result.Raw, "", err
		}, &accepted, mode)
	return accepted, err
}

func (transport catalogTransport) Discography(ctx context.Context, key persistence.ArtistDiscographyKey, force bool) (*persistence.ArtistDiscographySnapshot, error) {
	return transport.service.ensureCatalogDiscography(ctx, key, force)
}
