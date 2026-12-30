package main

import (
	"context"
	"errors"
	"sync/atomic"

	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

type liveReport struct {
	Errors              int            `json:"errors"`
	ParticipantSearches int            `json:"participant_searches"`
	Empty               int            `json:"participant_empty"`
	NotFit              int            `json:"participant_not_fit"`
	Catalogues          int            `json:"participant_catalogues"`
	Requests            int64          `json:"requests"`
	ElapsedMS           int64          `json:"elapsed_ms"`
	RecordingSearches   int            `json:"recording_searches"`
	AlbumSearches       int            `json:"album_searches"`
	AlbumEmpty          int            `json:"album_empty"`
	VariantSearches     int            `json:"album_variant_searches"`
	VariantHits         int            `json:"album_variant_hits"`
	Combined            combinedReport `json:"combined"`
}

// Use the configured, governed adapter directly: the application's fetch
// service would persist responses. All calls are sequential.
type liveProbe struct {
	ctx        context.Context
	provider   *musicbrainz.Provider
	cache      *persistence.ProviderCacheRepository
	identity   string
	stats      liveReport
	full       bool
	requests   atomic.Int64
	recordings service.RecoveryRecordings
	truncated  bool // album or recording results omitted for the current group
}

func newLiveProbe(ctx context.Context, registry *settings.Registry, cache *persistence.ProviderCacheRepository) (*liveProbe, error) {
	config, err := registry.GetMusicBrainzConfig(ctx)
	if err != nil || config.Identity == "" || config.VerifiedAt == nil {
		return nil, errors.New("no verified MusicBrainz configuration")
	}
	client := musicbrainz.NewCatalogHTTPClientWithCooldown(musicbrainz.NewPublicRateGate(), nil, nil, cache)
	factory := service.NewProviderFactory(registry, nil, new(musicbrainz.SelfHostedRateGate), client, nil)
	provider, err := factory.MusicBrainzForConfig(ctx, config)
	if err != nil {
		return nil, err
	}
	p := &liveProbe{provider: provider, identity: config.Identity, cache: cache}
	p.recordings = make(service.RecoveryRecordings)
	p.ctx = musicbrainz.WithPreWireCheck(ctx, func(ctx context.Context) error {
		p.requests.Add(1)
		return ctx.Err()
	})
	return p, nil
}

func (p *liveProbe) participants(input persistence.RecoveryDiagnosticInput, stage policy.RecoveryStage) ([]service.MatchingReleaseHeader, error) {
	query := policy.RecoveryParticipantQuery(stage.Inputs)
	p.stats.ParticipantSearches++
	page, err := p.provider.SearchArtists(p.ctx, query, 0, stage.Limit)
	if err != nil {
		return nil, err
	}
	if page.Offset != 0 || page.Count < len(page.Items) || len(page.Items) > stage.Limit {
		return nil, musicbrainz.ErrInvalidResponse
	}
	if len(page.Items) == 0 {
		if page.Count != 0 {
			return nil, musicbrainz.ErrInvalidResponse
		}
		p.stats.Empty++
		return nil, nil
	}
	headers, fit, err := mbcatalog.RecoveryParticipantHeaders(
		p.ctx, p.provider, input.Intent.CapturedMembers, page.Items[0].ID,
	)
	if err != nil {
		return nil, err
	}
	if !fit {
		p.stats.NotFit++
		return nil, nil
	}
	p.stats.Catalogues++
	return headers, nil
}

func (p *liveProbe) albums(stage policy.RecoveryStage) ([]service.MatchingReleaseHeader, error) {
	var outcome policy.RecoveryOutcome
	for {
		query := policy.RecoveryAlbumQuery(stage.Inputs, outcome)
		if query == "" {
			return nil, nil
		}
		if outcome == policy.RecoveryEmpty {
			p.stats.VariantSearches++
		} else {
			p.stats.AlbumSearches++
		}
		page, err := p.provider.SearchReleases(p.ctx, query, 0, stage.Limit)
		if err != nil {
			return nil, err
		}
		if page.Offset != 0 || page.Count < len(page.Items) || len(page.Items) > stage.Limit ||
			(len(page.Items) == 0 && page.Count != 0) {
			return nil, musicbrainz.ErrInvalidResponse
		}
		if len(page.Items) != 0 {
			p.truncated = p.truncated || page.Count > len(page.Items)
			if outcome == policy.RecoveryEmpty {
				p.stats.VariantHits++
			}
			return mbcatalog.RecoveryReleaseHeaders(page.Items)
		}
		if outcome == policy.RecoveryEmpty {
			return nil, nil
		}
		p.stats.AlbumEmpty++
		outcome = policy.RecoveryEmpty
	}
}
