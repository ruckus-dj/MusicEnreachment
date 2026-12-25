//go:build integration

package persistence

import (
	"crypto/sha256"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

func testAppleMusicArtistPhoto(t *testing.T, db *bun.DB) {
	ctx := t.Context()
	repository := NewLibraryRepository(db)

	mbid := uuid.NewString()
	data := libraryArtistPhotoTestPNG(t, 8, 8)
	digest := sha256.Sum256(data)
	const sourceURL = "https://music.apple.com/us/artist/mira/123"
	record := LibraryArtistPhotoRecord{
		ConfigIdentity: "apple-config", ArtistMBID: uuid.MustParse(mbid),
		Provider: LibraryArtistPhotoProviderAppleMusic,
		ImageURL: sourceURL, SourceURL: sourceURL,
		Data: data, MIME: "image/png", SHA256: digest[:], SizeBytes: int64(len(data)),
		Width: 8, Height: 8, FetchedAt: time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC),
	}
	if err := repository.SaveLibraryArtistPhoto(ctx, record); err != nil {
		t.Fatalf("save Apple Music photo: %v", err)
	}
	stored, err := repository.ReadLibraryArtistPhoto(ctx, record.ConfigIdentity, mbid)
	if err != nil {
		t.Fatalf("read Apple Music photo: %v", err)
	}
	if stored.Provider != LibraryArtistPhotoProviderAppleMusic || stored.ImageURL != sourceURL ||
		stored.SourceURL != sourceURL || stored.License != "" || stored.LicenseURL != nil {
		t.Fatalf("stored Apple Music photo = %#v", stored)
	}
}
