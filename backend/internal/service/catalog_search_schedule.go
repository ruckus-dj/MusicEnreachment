package service

import (
	"context"
	"errors"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// Use the existing periodic wake. Local remains available even on an
// installation with no MusicBrainz endpoint.
func (sweep *MusicBrainzTTLSweep) ScheduleCatalogSearches(ctx context.Context) error {
	if sweep == nil || sweep.fetch == nil || sweep.fetch.cache == nil {
		return errors.New("catalog search schedule is unavailable")
	}
	return scheduleCatalogSearches(ctx, sweep.fetch.now().UTC(), sweep.fetch.cache, sweep.fetch.ResolveCurrentMusicBrainzSource)
}

type catalogSearchScheduler interface {
	ScheduleIncomingCatalogSearch(context.Context, string, *persistence.AutomaticFallbackProviderSource, time.Time) error
	RequiredMusicBrainzWorkReady(context.Context) (bool, error)
}

func scheduleCatalogSearches(ctx context.Context, now time.Time, cache catalogSearchScheduler,
	resolve func(context.Context) (persistence.AutomaticFallbackProviderSource, error),
) error {
	localErr := cache.ScheduleIncomingCatalogSearch(ctx, "local", nil, now)
	if ctx.Err() != nil {
		return errors.Join(localErr, ctx.Err())
	}
	busy, err := cache.RequiredMusicBrainzWorkReady(ctx)
	if err != nil || busy {
		return errors.Join(localErr, err)
	}
	source, err := resolve(ctx)
	if errors.Is(err, ErrMusicBrainzConfigurationMissing) {
		return localErr
	}
	if err != nil {
		return errors.Join(localErr, err)
	}
	return errors.Join(localErr, cache.ScheduleIncomingCatalogSearch(ctx, "musicbrainz", &source, now))
}
