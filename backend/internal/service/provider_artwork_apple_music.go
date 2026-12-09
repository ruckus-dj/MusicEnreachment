package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/applemusic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/coverart"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
)

type releaseArtworkURLReader interface {
	LookupReleaseURLRelations(context.Context, string) ([]musicbrainz.URLRelation, error)
}

type appleMusicCoverDownloader interface {
	DownloadAlbum(context.Context, string) (applemusic.Image, error)
}

type appleMusicFrontStore interface {
	SaveAppleMusicReleaseFront(context.Context, string, string, []byte, string) error
}

// WithAppleMusic tries the exact edition's Apple Music artwork before CAA.
func (service *ProviderArtwork) WithAppleMusic(releaseURLs releaseArtworkURLReader, downloader appleMusicCoverDownloader) *ProviderArtwork {
	service.releaseURLs = releaseURLs
	service.appleMusic = downloader
	return service
}

// An unresolved check allows a real CAA front to win, but not a negative CAA
// response to certify provider-wide absence.
func (service *ProviderArtwork) ensureAppleMusicFront(ctx context.Context, mbid string) (found bool, unresolved, writeErr error) {
	store, ok := service.store.(appleMusicFrontStore)
	if !ok || service.releaseURLs == nil || service.appleMusic == nil {
		return false, nil, nil
	}

	// Reserve the fallback's usual request budget even when MusicBrainz or
	// Apple Music is slow. An unavailable Apple image is not provider absence.
	lookupCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	relations, err := service.releaseURLs.LookupReleaseURLRelations(lookupCtx, mbid)
	if err != nil {
		return false, fmt.Errorf("check exact edition Apple Music link: %w", err), nil
	}
	for _, relation := range relations {
		sourceURL, isAlbum := applemusic.NormalizeAlbumURL(relation.URL)
		if relation.Ended || !isAlbum {
			continue
		}
		data, result, err := service.download(lookupCtx, func(destination io.Writer) (coverart.Result, error) {
			image, err := service.appleMusic.DownloadAlbum(lookupCtx, sourceURL)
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
