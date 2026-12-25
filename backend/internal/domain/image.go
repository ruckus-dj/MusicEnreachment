package domain

import "context"

// Image describes a rendition without fetching its bytes. Zero dimensions
// and size mean the provider did not advertise them.
type Image struct {
	Width, Height int
	Format        string
	SizeBytes     int64
	OriginalURL   string
	ThumbnailURL  string
}

type Cover struct {
	Image
	ReleaseID      string
	ID             string
	Front          bool
	Back           bool
	Types          []string
	Comment        string
	RequiresSquare bool
}

type ArtistImage struct {
	Image
	Purpose    string
	SourceURL  string
	Author     string
	License    string
	LicenseURL string
}

// ImageData is transient. Search results contain descriptors only.
type ImageData struct {
	Data      []byte `json:"-"`
	MIME      string
	SourceURL string
}

// R allows a streaming archive to return a transfer receipt instead of
// allocating another copy of a potentially large original.
type CoverProvider[R any] interface {
	FindCovers(context.Context, string) ([]Cover, error)
	DownloadCover(context.Context, Cover) (R, error)
}

type ArtistImageProvider[Q any] interface {
	FindArtistImages(context.Context, Q) ([]ArtistImage, error)
	DownloadArtistImage(context.Context, ArtistImage) (ImageData, error)
}
