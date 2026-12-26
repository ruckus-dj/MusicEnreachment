package service

import (
	"context"
	"errors"

	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"github.com/ruckus/MusicEnreachment/backend/internal/mediacache"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

type publicationLyricsSettings interface {
	GetMediaPolicy(context.Context) (domain.MediaPolicy, error)
}

// PublicationLyricsLookup deliberately excludes Search: automatic acquisition
// may request only the exact metadata lookup, never choose an alternative match.
type PublicationLyricsLookup interface {
	Lookup(context.Context, lrclib.Metadata) (lrclib.LookupResult, error)
}

type PublicationLyricsResolver struct {
	settings publicationLyricsSettings
	provider lrclib.Provider
}

// PublicationLyricsResolutionRequest must contain tags read from the held,
// selected audio source, not another linked source or pending manual metadata.
// Duration is already expressed in the exact lookup client's units; the resolver
// does not invent rounding, retiming or missing metadata.
type PublicationLyricsResolutionRequest struct {
	SelectedSourceTags map[string][]string
	Metadata           lrclib.Metadata
	LyricsMode         string
	CatalogMode        domain.CatalogMode
	capturedEnabled    *bool
}

// PublicationLyricsResolution is acquisition evidence, not a publication receipt.
// The stage writer still must validate the actual embedded bytes independently.
type PublicationLyricsResolution struct {
	LookupKey   string
	Source      string
	Lyrics      string
	SHA256      string
	WarningCode string
}

func NewPublicationLyricsResolver(settings publicationLyricsSettings, lookup PublicationLyricsLookup) *PublicationLyricsResolver {
	resolver := &PublicationLyricsResolver{settings: settings}
	if lookup != nil {
		resolver.provider.Load = func(ctx context.Context, query lrclib.Metadata, mode domain.CatalogMode) (lrclib.LookupResult, error) {
			if mode == domain.CacheOnly {
				return lrclib.LookupResult{}, mediacache.ErrMiss
			}
			return lookup.Lookup(ctx, query)
		}
	}
	return resolver
}

func NewCachedPublicationLyricsResolver(registry *settings.Registry, client *lrclib.Client, cache *mediacache.Cache) *PublicationLyricsResolver {
	resolver := NewPublicationLyricsResolver(registry, nil)
	resolver.provider.Load = mediacache.Bind(cache, "lyrics", "lrclib", client.Lookup)
	return resolver
}

// Check each reply before fallback selection can hide a failed lookup
// behind an earlier instrumental match.
func (resolver *PublicationLyricsResolver) withConfirmedReplies() *PublicationLyricsResolver {
	if resolver == nil {
		return nil
	}
	confirmed := *resolver
	if load := resolver.provider.Load; load != nil {
		confirmed.provider.Load = func(ctx context.Context, query lrclib.Metadata, mode domain.CatalogMode) (lrclib.LookupResult, error) {
			reply, err := load(ctx, query, mode)
			if err != nil || reply.Found || reply.Track.Instrumental {
				return reply, err
			}
			switch reply.Outcome {
			case lrclib.LookupFound, lrclib.LookupNotFound, lrclib.LookupNoSyncedLyrics, lrclib.LookupInstrumental:
				return reply, nil
			default:
				return reply, errors.New("unconfirmed LRCLIB response")
			}
		}
	}
	return &confirmed
}

func (resolver *PublicationLyricsResolver) Resolve(ctx context.Context, request PublicationLyricsResolutionRequest) (PublicationLyricsResolution, error) {
	capturedEnabled := request.capturedEnabled
	if err := ctx.Err(); err != nil {
		return PublicationLyricsResolution{}, err
	}
	mode := request.LyricsMode
	var order []string
	if capturedEnabled != nil {
		if *capturedEnabled {
			order = []string{"lrclib"}
		}
	} else {
		if resolver == nil || resolver.settings == nil {
			return PublicationLyricsResolution{Source: "none", WarningCode: "lyrics_settings_unavailable"}, nil
		}
		policy, err := resolver.settings.GetMediaPolicy(ctx)
		if ctx.Err() != nil {
			return PublicationLyricsResolution{}, ctx.Err()
		}
		if err != nil {
			return PublicationLyricsResolution{Source: "none", WarningCode: "lyrics_settings_unavailable"}, nil
		}
		mode, order = policy.LyricsMode, policy.Lyrics
	}
	if mode == "" {
		mode = domain.DefaultLyricsMode
	}
	if text, warning := sourceLyricsForMode(request.SelectedSourceTags, mode); text != "" || warning != "" {
		if warning != "" {
			return PublicationLyricsResolution{Source: "none", WarningCode: warning}, nil
		}
		return resolvedPublicationLyrics("source", text), nil
	}
	if len(order) == 0 {
		return PublicationLyricsResolution{Source: "none"}, nil
	}
	metadata := request.Metadata
	if reason := firstPublicationLyricsProviderReason(true, metadata); reason != "" {
		return PublicationLyricsResolution{Source: "none", WarningCode: reason}, nil
	}
	if resolver == nil || resolver.provider.Load == nil {
		return PublicationLyricsResolution{Source: "none", WarningCode: "lyrics_provider_unavailable"}, nil
	}
	var providers []domain.LyricsProvider
	for _, code := range order {
		if code == "lrclib" {
			providers = append(providers, resolver.provider)
		}
	}
	result, err := domain.FindLyrics(ctx, providers, domain.LyricsTrack{
		Artist: metadata.Artist, FallbackArtist: metadata.FallbackArtist, Title: metadata.Title, Album: metadata.Album,
		Duration: metadata.Duration, Mode: request.CatalogMode,
	}, domain.LyricsType(mode))
	if ctx.Err() != nil {
		return PublicationLyricsResolution{}, ctx.Err()
	}
	if errors.Is(err, mediacache.ErrMiss) {
		return PublicationLyricsResolution{}, err
	}
	if errors.Is(err, lrclib.ErrInvalidLyrics) {
		return PublicationLyricsResolution{Source: "none", WarningCode: "lyrics_lookup_invalid_synced_text"}, nil
	}
	if err != nil {
		return PublicationLyricsResolution{Source: "none", WarningCode: "lyrics_lookup_failed"}, nil
	}
	resolved := PublicationLyricsResolution{Source: "none"}
	if result.Instrumental {
		resolved.WarningCode = "lyrics_instrumental"
	} else if result.Text != "" {
		resolved = resolvedPublicationLyrics(result.Provider, result.Text)
	}
	if len(providers) == 1 {
		resolved.LookupKey = persistence.PublicationLyricsKey(metadata, mode)
	}
	return resolved, nil
}

// ResolveWithEnabled applies the resolver policy using a setting captured by
// the caller's planning snapshot. It intentionally does not reread settings.
func (resolver *PublicationLyricsResolver) ResolveWithEnabled(ctx context.Context, request PublicationLyricsResolutionRequest, enabled bool) (PublicationLyricsResolution, error) {
	request.capturedEnabled = &enabled
	return resolver.Resolve(ctx, request)
}

func resolvedPublicationLyrics(source, lyrics string) PublicationLyricsResolution {
	return PublicationLyricsResolution{Source: source, Lyrics: lyrics, SHA256: lyricsSHA256(lyrics)}
}
