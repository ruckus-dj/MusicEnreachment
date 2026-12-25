package coverart

import (
	"context"
	"io"

	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
)

// Provider binds the destination and durable request budget to one transfer.
// Only the exact release and numeric ID are used to construct the request.
type Provider struct {
	Client interface {
		ListImages(context.Context, string) ([]Image, error)
		DownloadImageWithOptions(context.Context, string, string, io.Writer, Options) (Result, error)
	}
	Destination io.Writer
	Options     Options
}

var _ domain.CoverProvider[Result] = Provider{}

func (p Provider) FindCovers(ctx context.Context, mbid string) ([]domain.Cover, error) {
	images, err := p.Client.ListImages(ctx, mbid)
	if err != nil {
		return nil, err
	}
	return DescribeCovers(mbid, images), nil
}

func DescribeCovers(mbid string, images []Image) []domain.Cover {
	covers := make([]domain.Cover, 0, len(images))
	for _, image := range images {
		covers = append(covers, domain.Cover{
			ReleaseID: mbid, ID: image.ID, Front: image.Front, Back: image.Back,
			Types: image.Types, Comment: image.Comment,
			Image: domain.Image{OriginalURL: image.OriginalURL, ThumbnailURL: image.ThumbnailURL},
		})
	}
	return covers
}

func (p Provider) DownloadCover(ctx context.Context, cover domain.Cover) (Result, error) {
	return p.Client.DownloadImageWithOptions(ctx, cover.ReleaseID, cover.ID, p.Destination, p.Options)
}
