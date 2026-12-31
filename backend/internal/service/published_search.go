package service

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/catalog"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

// PublishedSearch keeps catalog evaluation outside the read and completion
// transactions. Only completion can acknowledge a positive proposal.
type PublishedSearch struct {
	Cache                    *persistence.ProviderCacheRepository
	Now                      func() time.Time
	EvaluatePublishedCatalog func(context.Context, persistence.PublishedSearchArgs, persistence.PublishedAlbum) (persistence.PublishedSearchResult, error)
}

func (search PublishedSearch) SearchPublishedAlbum(ctx context.Context, args persistence.PublishedSearchArgs) error {
	if args.EditionEvent != uuid.Nil {
		return publishedSearchError(search.Cache.ReviewPublishedEditionPairs(ctx, args, search.Now().UTC(), scorePublishedChanges))
	}
	if args.LocalChanges {
		return publishedSearchError(search.Cache.ReviewPublishedLocalChanges(ctx, args, search.Now().UTC(), scorePublishedChanges))
	}
	album, err := search.Cache.ReadPublishedSearch(ctx, args, search.Now().UTC())
	if err != nil {
		return publishedSearchError(err)
	}
	if args.Code == "musicbrainz" {
		ctx, err = persistence.WithPublishedSearchInputs(ctx, album)
		if err != nil {
			return err
		}
		ctx = musicbrainz.WithBackgroundCheck(ctx, search.checkPublishedSearchPriority)
		err = search.checkPublishedSearchPriority(ctx)
	}
	var result persistence.PublishedSearchResult
	if err == nil {
		result, err = search.EvaluatePublishedCatalog(ctx, args, album)
	}
	if errors.Is(err, errPublishedSearchYield) {
		// Yield before evaluation or at the last pre-wire check. An ACK here
		// would compact pages already accepted by this delivery.
		const wait = time.Minute
		if err := persistence.RetainPublishedSearch(ctx, args, wait); err != nil {
			return publishedSearchError(err)
		}
		return river.JobSnooze(wait)
	}
	if err != nil {
		return publishedSearchError(err)
	}
	return publishedSearchError(search.Cache.CompletePublishedSearch(ctx, args, search.Now().UTC(), album, result))
}

func (fetch *ProviderFetchService) PublishedSearch(local *MatchingLocalCatalogSnapshotService) PublishedSearch {
	return PublishedSearch{Cache: fetch.cache, Now: fetch.now, EvaluatePublishedCatalog: func(ctx context.Context, args persistence.PublishedSearchArgs, album persistence.PublishedAlbum) (persistence.PublishedSearchResult, error) {
		var provider catalog.CatalogProvider
		switch args.Code {
		case "local":
			provider = local.provider
		case "musicbrainz":
			source, err := fetch.ResolveCurrentMusicBrainzSource(ctx)
			if err != nil {
				return persistence.PublishedSearchResult{}, err
			}
			if source.ID != args.SourceID || source.ConfigurationIdentity != args.ConfigurationIdentity {
				return persistence.PublishedSearchResult{}, persistence.ErrIncomingMatchConflict
			}
			scope, err := fetch.matchingLocalRecheckProviderScope(ctx, source)
			if err != nil {
				return persistence.PublishedSearchResult{}, err
			}
			provider = fetch.musicBrainzCatalog(scope)
		default:
			return persistence.PublishedSearchResult{}, catalog.ErrIncomplete
		}
		return searchPublishedCatalog(ctx, album, provider, func(input persistence.PublishedAlbum, evidence persistence.PublishedSearchResult, score persistence.PublishedChangeScorer) (persistence.PublishedSearchResult, error) {
			return fetch.cache.ScorePublishedSearch(ctx, args, fetch.now().UTC(), input, evidence, score)
		})
	}}
}

var errPublishedSearchYield = errors.New("published search yielded to foreground work")

func (search PublishedSearch) checkPublishedSearchPriority(ctx context.Context) error {
	busy, err := search.Cache.RequiredMusicBrainzWorkReady(ctx)
	if err != nil {
		return err
	}
	if busy {
		return errPublishedSearchYield
	}
	return nil
}

// A stale delivery must not retry against new inputs. Its reservation expires
// independently of River, with the previous successful clock intact.
func publishedSearchError(err error) error {
	if errors.Is(err, persistence.ErrEditionScoreBlocked) || errors.Is(err, persistence.ErrEditionOutcomeWrite) {
		return err
	}
	// NOWAIT can carry the same domain sentinel as a stale delivery. River
	// must retain the accepted pages until the same owner can retry.
	if deliverydiagnostic.SQLStateOf(err) == "55P03" || persistence.IsPublishedBindingBusy(err) {
		return err
	}
	if errors.Is(err, persistence.ErrIncomingMatchConflict) || errors.Is(err, persistence.ErrMatchingAlbumReview) {
		return nil
	}
	return err
}

func searchPublishedCatalog(ctx context.Context, album persistence.PublishedAlbum, provider catalog.CatalogProvider,
	run func(persistence.PublishedAlbum, persistence.PublishedSearchResult, persistence.PublishedChangeScorer) (persistence.PublishedSearchResult, error),
) (persistence.PublishedSearchResult, error) {
	var result persistence.PublishedSearchResult
	// CURRENT can outlive every location of its original file.
	members := persistence.MatchingMembersFromCaptures(album.Captures)
	if !matchingGroupAudioReady(album.Captures) || len(members) == 0 || len(members) != len(album.Positions) {
		return result, catalog.ErrIncomplete
	}
	candidates, err := provider.Candidates(ctx, members, domain.Default)
	if err != nil {
		return result, err
	}
	if provider.Code() == "musicbrainz" {
		if len(candidates.Evidence) == 0 || candidates.NoResult != (len(candidates.Shortlist) == 0) {
			return result, catalog.ErrIncomplete
		}
		result.Evidence = append([]persistence.MatchingProviderLayoutEvidence(nil), candidates.Evidence...)
		if candidates.CanonicalDependencies != nil {
			last := &result.Evidence[len(result.Evidence)-1]
			last.CanonicalDependencies = candidates.CanonicalDependencies
			last.CanonicalScoringDependencies = candidates.CanonicalScoringDependencies
		}
	} else {
		result.Local = candidates.Local
	}
	if len(candidates.Shortlist) != len(candidates.Layouts) {
		return result, catalog.ErrIncomplete
	}
	if candidates.Recovery != nil && candidates.Recovery.Truncated {
		return result, catalog.ErrIncomplete
	}
	for _, receipt := range candidates.AlbumFirst {
		if receipt.Artist != nil && receipt.Artist.Recovery != nil && receipt.Artist.Recovery.Truncated {
			return result, catalog.ErrIncomplete
		}
	}
	album.Snapshot.Releases = candidates.Layouts
	return run(album, result, func(ctx context.Context, _ string, input persistence.PublishedAlbum) (persistence.PublishedSearchResult, error) {
		result.Target, result.Pairs, err = rankPublishedEditions(ctx, input, candidates.Layouts, candidates.Releases)
		return result, err
	})
}

// Score only the supplied artist list or changed secondary edition. Never
// widen it through catalog search or compare it against another catalog's edition.
func scorePublishedChanges(ctx context.Context, code string, album persistence.PublishedAlbum) (persistence.PublishedSearchResult, error) {
	var result persistence.PublishedSearchResult
	if (album.CurrentKey != "" && code != "local" && code != "musicbrainz") || !matchingGroupAudioReady(album.Captures) {
		return result, persistence.ErrMatchingAlbumReview
	}
	rows := album.Snapshot.Releases
	if album.CurrentKey != "" && code == "local" {
		// Local saves may precede the first track. Keep the incumbent mandatory.
		rows = slices.DeleteFunc(slices.Clone(rows), func(row catalogdb.MatchingRelease) bool {
			return row.ProviderKey != album.CurrentKey && len(row.Tracks) == 0
		})
	}
	reader := catalogdb.SnapshotReader{ProviderCode: code}
	releases, err := reader.LoadReleases(album.Snapshot.Source.ProviderID, rows, domain.ReleaseMatching())
	if err != nil {
		return result, err
	}
	result.Target, result.Pairs, err = rankPublishedEditions(ctx, album, rows, releases)
	return result, err
}
