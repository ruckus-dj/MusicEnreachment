package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

type enrichmentDispatcherRepository interface {
	ResolveMusicBrainzSource(context.Context, string, string) (persistence.ProviderSource, error)
	DispatchMusicBrainzEnrichmentPage(context.Context, persistence.RiverInserter, persistence.ProviderSource, int) (int, error)
}

// ProviderEnrichmentDispatcher delivers existing outbox intents without
// discovering work or making provider requests.
type ProviderEnrichmentDispatcher struct {
	registry *settings.Registry
	cache    enrichmentDispatcherRepository
	river    persistence.RiverInserter
}

func NewProviderEnrichmentDispatcher(registry *settings.Registry, cache enrichmentDispatcherRepository, client persistence.RiverInserter) *ProviderEnrichmentDispatcher {
	return &ProviderEnrichmentDispatcher{registry: registry, cache: cache, river: client}
}

func (dispatcher *ProviderEnrichmentDispatcher) Dispatch(ctx context.Context) error {
	config, err := dispatcher.registry.GetMusicBrainzConfig(ctx)
	if errors.Is(err, ErrMusicBrainzConfigurationMissing) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read MusicBrainz enrichment configuration: %w", err)
	}
	if config.Identity == "" {
		return nil
	}
	source, err := dispatcher.cache.ResolveMusicBrainzSource(ctx, musicBrainzEndpoint(config), config.Identity)
	if errors.Is(err, ErrMusicBrainzConfigurationMissing) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("resolve MusicBrainz enrichment source: %w", err)
	}
	if _, err := dispatcher.cache.DispatchMusicBrainzEnrichmentPage(ctx, dispatcher.river, source, 64); err != nil {
		return fmt.Errorf("dispatch MusicBrainz enrichment page: %w", err)
	}
	return nil
}
