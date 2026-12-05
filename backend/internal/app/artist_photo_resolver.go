package app

import (
	"context"
	"errors"
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/applemusic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/artistphoto"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

// libraryArtistPhotoResolver adapts the integration photo projection to the
// service's detached projection. An empty license URL means "not available",
// matching the optional API field.
type libraryArtistPhotoResolver struct {
	resolver *artistphoto.Resolver
}

// newLibraryArtistPhotoResolver uses the shared Apple Music client so artist
// portraits and release artwork obey the same transport. Pass nil to keep the
// Wikimedia-only behavior.
func newLibraryArtistPhotoResolver(appleMusic *applemusic.Client) service.ArtistPhotoResolver {
	resolver := artistphoto.NewResolver(nil)
	if appleMusic != nil {
		resolver = resolver.WithAppleMusic(appleMusic)
	}
	return libraryArtistPhotoResolver{resolver: resolver}
}

func (adapter libraryArtistPhotoResolver) Resolve(ctx context.Context, relations []musicbrainz.ArtistURLRelation, _ string) (*service.LibraryArtistPhoto, error) {
	photo, err := adapter.resolver.ResolveRelations(ctx, relations)
	if err != nil || photo == nil {
		return nil, err
	}
	result := &service.LibraryArtistPhoto{
		ImageURL: photo.ImageURL, OriginalURL: photo.OriginalURL, SourceURL: photo.SourceURL,
		Author: photo.Author, License: photo.License, Provider: photo.Provider,
	}
	if photo.DownloadedImage != nil {
		result.ProviderImage = &service.ArtistPhotoProviderImage{
			Data: append([]byte(nil), photo.DownloadedImage.Data...),
			MIME: photo.DownloadedImage.MIME,
		}
	}
	if licenseURL := strings.TrimSpace(photo.LicenseURL); licenseURL != "" {
		result.LicenseURL = &licenseURL
	}
	return result, nil
}

func (adapter libraryArtistPhotoResolver) DownloadImage(ctx context.Context, imageURL string) ([]byte, string, error) {
	image, err := adapter.resolver.DownloadImage(ctx, imageURL)
	if err != nil {
		return nil, "", err
	}
	return image.Data, image.MIME, nil
}

func (adapter libraryArtistPhotoResolver) DownloadOriginal(ctx context.Context, imageURL string) ([]byte, string, error) {
	image, err := adapter.resolver.DownloadOriginal(ctx, imageURL)
	if errors.Is(err, artistphoto.ErrOriginalTooLarge) {
		return nil, "", service.ErrArtistPhotoOriginalTooLarge
	}
	if err != nil {
		return nil, "", err
	}
	return image.Data, image.MIME, nil
}
