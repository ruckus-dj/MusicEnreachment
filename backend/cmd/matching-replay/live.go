package main

import (
	"context"
	"errors"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

type liveReport struct {
	Errors              int          `json:"errors"`
	ParticipantSearches int          `json:"participant_searches"`
	Empty               int          `json:"participant_empty"`
	NotFit              int          `json:"participant_not_fit"`
	Catalogues          int          `json:"participant_catalogues"`
	Shortlisted         int          `json:"participant_shortlisted"`
	ParticipantLayouts  layoutReport `json:"participant_layouts"`
	AlbumSearches       int          `json:"album_searches"`
	AlbumEmpty          int          `json:"album_empty"`
	VariantSearches     int          `json:"album_variant_searches"`
	VariantHits         int          `json:"album_variant_hits"`
	AlbumShortlisted    int          `json:"album_shortlisted"`
	AlbumLayouts        layoutReport `json:"album_layouts"`
}

type layoutReport struct {
	Unavailable int `json:"unavailable"`
	Checked     int `json:"checked"`
	Passing     int `json:"passing"`
	Groups      int `json:"groups_with_passing"`
	Multiple    int `json:"groups_with_multiple_passing"`
}

// Use the configured, governed adapter directly: the application's fetch
// service would persist responses. All calls are sequential.
type liveProbe struct {
	ctx      context.Context
	provider *musicbrainz.Provider
	cache    *persistence.ProviderCacheRepository
	identity string
	stats    liveReport
}

func newLiveProbe(ctx context.Context, registry *settings.Registry, cache *persistence.ProviderCacheRepository) (*liveProbe, error) {
	config, err := registry.GetMusicBrainzConfig(ctx)
	if err != nil || config.Identity == "" || config.VerifiedAt == nil {
		return nil, errors.New("no verified MusicBrainz configuration")
	}
	factory := service.NewProviderFactory(registry, nil, new(musicbrainz.SelfHostedRateGate), nil, nil)
	provider, err := factory.MusicBrainzForConfig(ctx, config)
	if err != nil {
		return nil, err
	}
	return &liveProbe{ctx: ctx, provider: provider, identity: config.Identity, cache: cache}, nil
}

func (p *liveProbe) compare(input persistence.RecoveryDiagnosticInput, ids []string, stats *layoutReport) error {
	passing := 0
	for _, id := range ids {
		snapshot, err := p.cache.GetCanonicalMusicBrainzMatchingSnapshot(
			p.ctx, persistence.NormalizeMusicBrainzEndpoint(p.provider.Endpoint()), p.identity, []string{id}, nil,
		)
		if errors.Is(err, persistence.ErrMatchingCanonicalGraphUnavailable) || errors.Is(err, persistence.ErrMatchingRecordingCardsUnavailable) {
			stats.Unavailable++
			continue
		}
		if err != nil {
			return err
		}
		pass, err := service.CheckRecoveryEdition(p.ctx, input, snapshot)
		if err != nil {
			return err
		}
		stats.Checked++
		if pass {
			stats.Passing++
			passing++
		}
	}
	if passing > 0 {
		stats.Groups++
	}
	if passing > 1 {
		stats.Multiple++
	}
	return nil
}

func (p *liveProbe) participants(input persistence.RecoveryDiagnosticInput, stage policy.RecoveryStage) ([]string, error) {
	if input.ConfigurationIdentity != p.identity {
		return nil, settings.ErrSettingsConflict
	}
	query := policy.RecoveryParticipantQuery(stage.Inputs)
	p.stats.ParticipantSearches++
	page, err := p.provider.SearchArtists(p.ctx, query, 0, stage.Limit)
	if err != nil {
		return nil, err
	}
	if len(page.Items) == 0 {
		if page.Count != 0 {
			return nil, musicbrainz.ErrInvalidResponse
		}
		p.stats.Empty++
		return nil, nil
	}
	ids, fit, err := service.RecoveryParticipantShortlist(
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
	return ids, nil
}

func (p *liveProbe) albums(input persistence.RecoveryDiagnosticInput, stage policy.RecoveryStage) ([]string, error) {
	if input.ConfigurationIdentity != p.identity {
		return nil, settings.ErrSettingsConflict
	}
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
			if outcome == policy.RecoveryEmpty {
				p.stats.VariantHits++
			}
			return service.RankRecoveryReleases(input.Intent.CapturedMembers, page.Items)
		}
		if outcome == policy.RecoveryEmpty {
			return nil, nil
		}
		p.stats.AlbumEmpty++
		outcome = policy.RecoveryEmpty
	}
}
