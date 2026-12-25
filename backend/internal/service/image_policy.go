package service

import (
	"context"
	"errors"
	"io"
	"slices"

	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/coverart"
	"github.com/ruckus/MusicEnreachment/backend/internal/mediacache"
)

type imagePolicyReader interface {
	GetMediaPolicy(context.Context) (domain.MediaPolicy, error)
}

// WithCoverPolicy registers metadata loaders once at startup. Downloads retain
// their delivery-specific reservation, resume and cancellation semantics.
func (service *ProviderArtwork) WithCoverPolicy(policy imagePolicyReader, cache *mediacache.Cache) *ProviderArtwork {
	service.policy = policy
	service.findArchive = mediacache.Bind(cache, "covers", "caa", service.archive.FindCovers)
	if service.appleMusic != nil {
		service.findApple = mediacache.Bind(cache, "covers", "apple_music", service.appleMusic.FindCovers)
	}
	return service
}

func (service *ProviderArtwork) coverOrder(ctx context.Context) ([]string, error) {
	if service.policy == nil {
		if service.appleMusic == nil {
			return []string{"caa"}, nil
		}
		return []string{"apple_music", "caa"}, nil
	}
	policy, err := service.policy.GetMediaPolicy(ctx)
	return policy.Covers, err
}

func (service *ProviderArtwork) archiveEnabled(ctx context.Context) (bool, error) {
	order, err := service.coverOrder(ctx)
	return slices.Contains(order, "caa"), err
}

func downloadArchiveCover(ctx context.Context, client providerArtworkOptionsClient, mbid, id string, dst io.Writer, options coverart.Options) (coverart.Result, error) {
	provider := coverart.Provider{Client: client, Destination: dst, Options: options}
	return provider.DownloadCover(ctx, domain.Cover{ReleaseID: mbid, ID: id})
}

// FindCovers looks up descriptors for an exact provider key (a normalized
// album page or release MBID). It never resolves links or downloads originals.
func (service *ProviderArtwork) FindCovers(ctx context.Context, code, key string, mode domain.CatalogMode) ([]domain.Cover, error) {
	switch code {
	case "apple_music":
		if service.findApple != nil {
			return service.findApple(ctx, key, mode)
		}
		if service.appleMusic == nil {
			return nil, mediacache.ErrDisabled
		}
		if mode == domain.CacheOnly {
			return nil, mediacache.ErrMiss
		}
		return service.appleMusic.FindCovers(ctx, key)
	case "caa":
		if service.findArchive != nil {
			return service.findArchive(ctx, key, mode)
		}
		if mode == domain.CacheOnly {
			return nil, mediacache.ErrMiss
		}
		images, err := service.client.ListImages(ctx, key)
		if err != nil {
			return nil, err
		}
		return coverart.DescribeCovers(key, images), nil
	default:
		return nil, errors.New("unknown cover provider")
	}
}
