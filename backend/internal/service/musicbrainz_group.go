package service

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

type groupListStore interface {
	GroupDue(context.Context, persistence.MusicBrainzGroupArgs, time.Time) (time.Time, bool, error)
	SaveGroupList(context.Context, persistence.MusicBrainzGroupArgs, time.Time, time.Time, []string) error
	RequiredMusicBrainzWorkReady(context.Context) (bool, error)
}

type groupListSettings interface {
	GetMusicBrainzConfig(context.Context) (settings.MusicBrainzConfig, error)
	GetMusicBrainzMetadataTTLHours(context.Context) (int, error)
}

type groupListRefresh struct {
	store    groupListStore
	registry groupListSettings
	now      func() time.Time
	browse   func(context.Context, string, int, int) (musicbrainz.SearchResult, error)
}

func (service *ProviderFetchService) RefreshMusicBrainzGroup(ctx context.Context, args persistence.MusicBrainzGroupArgs) error {
	if args.SourceID == uuid.Nil || args.ConfigurationIdentity == "" || !validProviderMBID(args.GroupMBID) {
		return errors.New("invalid MusicBrainz release group job")
	}
	config, err := service.registry.GetMusicBrainzConfig(ctx)
	if err != nil || config.Identity != args.ConfigurationIdentity {
		return err
	}
	provider, err := service.factory.MusicBrainzForConfig(ctx, config)
	if err != nil {
		return err
	}
	refresh := groupListRefresh{store: service.cache, registry: service.registry, now: service.now, browse: provider.BrowseReleasesByGroup}
	err = refresh.run(ctx, args)
	if stop := musicBrainzDeliveryInterruption(ctx, err); stop != nil {
		return stop
	}
	if musicbrainz.TerminalRequestFailure(err) || errors.Is(err, ErrInvalidArtistDiscographyEvidence) {
		return river.JobCancel(err)
	}
	if errors.Is(err, persistence.ErrCatalogDisabled) || errors.Is(err, ErrMusicBrainzMetadataFresh) {
		return nil
	}
	return err
}

// Recheck queued work after transport admission and before publishing the list.
// A new successful check, a changed TTL or a detached group can obsolete a job.
func (r groupListRefresh) due(ctx context.Context, args persistence.MusicBrainzGroupArgs) (time.Time, error) {
	config, err := r.registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		return time.Time{}, err
	}
	if config.Identity != args.ConfigurationIdentity {
		return time.Time{}, ErrMusicBrainzMetadataFresh
	}
	hours, err := r.registry.GetMusicBrainzMetadataTTLHours(ctx)
	if err != nil {
		return time.Time{}, err
	}
	previous, due, err := r.store.GroupDue(ctx, args, r.now().Add(-time.Duration(hours)*time.Hour))
	if err == nil && !due {
		err = ErrMusicBrainzMetadataFresh
	}
	return previous, err
}

func (r groupListRefresh) run(ctx context.Context, args persistence.MusicBrainzGroupArgs) error {
	previous, err := r.due(ctx, args)
	if err != nil {
		return err
	}
	check := func(ctx context.Context) error {
		current, err := r.due(ctx, args)
		if err != nil {
			return err
		}
		if !current.Equal(previous) {
			return ErrMusicBrainzMetadataFresh
		}
		return nil
	}
	ctx = musicbrainz.WithPreWireCheck(persistence.WithMusicBrainzTickets(ctx), check)
	seen := make(map[string]struct{})
	keys := make([]string, 0)
	total := -1
	for len(keys) != total {
		ready, err := r.store.RequiredMusicBrainzWorkReady(ctx)
		if err != nil {
			return err
		}
		pageCtx := ctx
		if ready {
			if !musicbrainz.HasDelivery(ctx) {
				return river.JobSnooze(time.Minute)
			}
			// Replaying accepted pages is free. Defer the first unsent page.
			pageCtx = musicbrainz.WithRequestLimits(ctx, 0, time.Time{}, r.now().Add(time.Minute))
		}
		page, err := r.browse(pageCtx, args.GroupMBID, len(keys), mbcatalog.ArtistDiscographyPageSize)
		if err != nil {
			return err
		}
		if _, err := validateDiscographyPage(page, len(keys), total, seen, false); err != nil {
			return err
		}
		total = page.Count
		for _, item := range page.Items {
			key := strings.ToLower(item.ID)
			seen[key] = struct{}{}
			keys = append(keys, key)
		}
	}
	if err := check(ctx); err != nil {
		return err
	}
	slices.Sort(keys)
	return r.store.SaveGroupList(ctx, args, previous, persistence.MusicBrainzFetchedAt(ctx, r.now().UTC()), keys)
}
