package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/applemusic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/coverart"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type releaseArtworkURLReader interface {
	LookupReleaseURLRelations(context.Context, string) ([]musicbrainz.URLRelation, error)
}

type appleMusicFrontStore interface {
	SaveAppleMusicReleaseFront(context.Context, string, string, []byte, string) error
}

// WithAppleMusic enables exact-edition Apple Music artwork.
func (service *ProviderArtwork) WithAppleMusic(releaseURLs releaseArtworkURLReader, downloader domain.CoverProvider[domain.ImageData]) *ProviderArtwork {
	service.releaseURLs = releaseURLs
	service.appleMusic = downloader
	return service
}

// An unresolved check allows a real CAA front to win, but not a negative CAA
// response to certify provider-wide absence.
func (service *ProviderArtwork) ensureAppleMusicFront(ctx context.Context, mbid string, mode domain.CatalogMode) (found bool, unresolved, writeErr error) {
	store, ok := service.store.(appleMusicFrontStore)
	if !ok || service.releaseURLs == nil || service.appleMusic == nil {
		return false, errors.New("cover lookup for Apple Music is unavailable"), nil
	}

	// Reserve the fallback's usual request budget even when MusicBrainz or
	// Apple Music is slow. An unavailable Apple image is not provider absence.
	lookupCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	relations, err := service.releaseURLs.LookupReleaseURLRelations(lookupCtx, mbid)
	if errors.Is(err, persistence.ErrMediaHandoff) || errors.Is(err, persistence.ErrMediaStorage) || errors.Is(err, persistence.ErrCoverFrontStale) {
		return false, nil, err
	}
	if err != nil {
		return false, fmt.Errorf("check exact edition Apple Music link: %w", err), nil
	}
	for _, relation := range relations {
		sourceURL, isAlbum := applemusic.NormalizeAlbumURL(relation.URL)
		if relation.Ended || !isAlbum {
			continue
		}
		covers, err := service.FindCovers(lookupCtx, "apple_music", sourceURL, mode)
		if err != nil {
			unresolved = fmt.Errorf("list exact edition Apple Music artwork: %w", err)
			continue
		}
		if len(covers) == 0 {
			continue
		}
		data, result, err := service.download(lookupCtx, func(destination io.Writer) (coverart.Result, error) {
			image, err := service.appleMusic.DownloadCover(lookupCtx, covers[0])
			if err != nil {
				return coverart.Result{}, err
			}
			size, err := destination.Write(image.Data)
			return coverart.Result{Found: true, MIME: image.MIME, Size: int64(size)}, err
		})
		if err != nil {
			if !errors.Is(err, applemusic.ErrArtworkNotFound) {
				unresolved = fmt.Errorf("check exact edition Apple Music artwork: %w", err)
			}
			if lookupCtx.Err() != nil {
				break
			}
			continue
		}
		if err := store.SaveAppleMusicReleaseFront(ctx, mbid, sourceURL, data, result.MIME); err != nil {
			return false, nil, fmt.Errorf("save Apple Music release front: %w", err)
		}
		return true, nil, nil
	}
	return false, unresolved, nil
}
