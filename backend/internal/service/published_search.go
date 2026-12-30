package service

import (
	"context"
	"errors"
	"slices"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/catalog"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

// SearchPublishedAlbum dispatches catalog discovery and pair updates for CURRENT.
// Binding admission owns the coverage check and any change of catalog.
func (fetch *ProviderFetchService) SearchPublishedAlbum(ctx context.Context, args persistence.PublishedSearchArgs, local *MatchingLocalCatalogSnapshotService) error {
	if args.EditionEvent != uuid.Nil {
		return publishedSearchError(fetch.cache.ReviewPublishedEditionPairs(ctx, args, fetch.now().UTC(), scorePublishedChanges))
	}
	if args.LocalChanges {
		return publishedSearchError(fetch.cache.ReviewPublishedLocalChanges(ctx, args, fetch.now().UTC(), scorePublishedChanges))
	}
	album, err := fetch.cache.ReadPublishedSearch(ctx, args, fetch.now().UTC())
	if err != nil {
		return publishedSearchError(err)
	}
	var provider catalog.CatalogProvider
	switch args.Code {
	case "local":
		provider = local.provider
	case "musicbrainz":
		ctx, err = persistence.WithPublishedSearchInputs(ctx, album)
		if err != nil {
			return err
		}
		if err := fetch.checkPublishedSearchPriority(ctx); err != nil {
			return publishedSearchError(err)
		}
		ctx = musicbrainz.WithBackgroundCheck(ctx, fetch.checkPublishedSearchPriority)
		source, err := fetch.ResolveCurrentMusicBrainzSource(ctx)
		if err != nil {
			return err
		}
		if source.ID != args.SourceID || source.ConfigurationIdentity != args.ConfigurationIdentity {
			return nil
		}
		scope, err := fetch.matchingLocalRecheckProviderScope(ctx, source)
		if err != nil {
			return err
		}
		provider = fetch.musicBrainzCatalog(scope)
	default:
		return catalog.ErrIncomplete
	}
	result, err := searchPublishedCatalog(ctx, album, provider, func(input persistence.PublishedAlbum, evidence persistence.PublishedSearchResult, score persistence.PublishedChangeScorer) (persistence.PublishedSearchResult, error) {
		return fetch.cache.ScorePublishedSearch(ctx, args, fetch.now().UTC(), input, evidence, score)
	})
	if err != nil {
		return publishedSearchError(err)
	}
	return publishedSearchError(fetch.cache.CompletePublishedSearch(ctx, args, fetch.now().UTC(), album, result))
}

var errPublishedSearchYield = errors.New("published search yielded to foreground work")

func (fetch *ProviderFetchService) checkPublishedSearchPriority(ctx context.Context) error {
	busy, err := fetch.cache.RequiredMusicBrainzWorkReady(ctx)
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
	if errors.Is(err, persistence.ErrIncomingMatchConflict) || errors.Is(err, persistence.ErrMatchingAlbumReview) || errors.Is(err, errPublishedSearchYield) {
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
