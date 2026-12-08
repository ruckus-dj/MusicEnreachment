package artwork

import "context"

func Thumbnail(ctx context.Context, inputPath, outputPath string) error {
	return ThumbnailSized(ctx, inputPath, outputPath, MaxPublishedDimension)
}
