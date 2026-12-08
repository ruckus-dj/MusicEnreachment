//go:build integration

package persistence

import (
	"context"
	"crypto/sha256"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

// TestLibraryArtistPhotoAppleMusicPostgreSQL verifies the provider column and
// conditional URL/license constraints used by the Apple Music priority path.
func TestLibraryArtistPhotoAppleMusicPostgreSQL(t *testing.T) {
	db := testpostgres.OpenMigrated(t)
	ctx := context.Background()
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

	for _, test := range []struct {
		name   string
		record LibraryArtistPhotoRecord
	}{
		{name: "album page", record: func() LibraryArtistPhotoRecord {
			invalid := record
			invalid.ImageURL = "https://music.apple.com/us/album/mira/123"
			invalid.SourceURL = invalid.ImageURL
			return invalid
		}()},
		{name: "license URL on Apple Music", record: func() LibraryArtistPhotoRecord {
			invalid := record
			licenseURL := "https://creativecommons.org/licenses/by/4.0/"
			invalid.LicenseURL = &licenseURL
			return invalid
		}()},
		{name: "unknown provider", record: func() LibraryArtistPhotoRecord {
			invalid := record
			invalid.Provider = "audio-db"
			return invalid
		}()},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := repository.SaveLibraryArtistPhoto(ctx, test.record); err == nil {
				t.Fatal("save succeeded, want a constraint error")
			}
		})
	}
}
