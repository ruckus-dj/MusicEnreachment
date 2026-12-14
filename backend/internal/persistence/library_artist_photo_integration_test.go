//go:build integration

package persistence

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"image"
	"image/color"
	"image/png"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func libraryArtistPhotoTestPNG(t *testing.T, width, height int) []byte {
	t.Helper()
	value := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			value.Set(x, y, color.RGBA{R: 10, G: 20, B: 30, A: 255})
		}
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, value); err != nil {
		t.Fatalf("encode artist photo: %v", err)
	}
	return encoded.Bytes()
}

func TestLibraryArtistPhotoStoragePostgreSQL(t *testing.T) {
	db := testpostgres.OpenMigrated(t)
	ctx := context.Background()
	repository := NewLibraryRepository(db)

	mbid := uuid.NewString()
	data := libraryArtistPhotoTestPNG(t, 8, 8)
	digest := sha256.Sum256(data)
	original := libraryArtistPhotoTestPNG(t, 512, 320)
	originalDigest := sha256.Sum256(original)
	licenseURL := "https://creativecommons.org/licenses/by-sa/4.0/"
	record := LibraryArtistPhotoRecord{
		ConfigIdentity: "config-identity-1", ArtistMBID: uuid.MustParse(mbid),
		ImageURL:  "https://upload.wikimedia.org/wikipedia/commons/thumb/a/ab/Photo.png/330px-Photo.png",
		SourceURL: "https://commons.wikimedia.org/wiki/File:Photo.png", Author: "Photographer",
		License: "CC BY-SA 4.0", LicenseURL: &licenseURL,
		Data: data, MIME: "image/png", SHA256: digest[:], SizeBytes: int64(len(data)),
		Width: 8, Height: 8, OriginalData: original, OriginalMIME: "image/png",
		FetchedAt: time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC),
	}
	if err := repository.SaveLibraryArtistPhoto(ctx, record); err != nil {
		t.Fatalf("save: %v", err)
	}
	stored, err := repository.ReadLibraryArtistPhoto(ctx, record.ConfigIdentity, mbid)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if stored.ArtistMBID != record.ArtistMBID || stored.ImageURL != record.ImageURL ||
		stored.SourceURL != record.SourceURL || stored.Author != record.Author ||
		stored.License != record.License || stored.LicenseURL == nil || *stored.LicenseURL != licenseURL ||
		!bytes.Equal(stored.Data, data) || stored.MIME != "image/png" ||
		!bytes.Equal(stored.SHA256, digest[:]) || stored.SizeBytes != int64(len(data)) ||
		stored.Width != 8 || stored.Height != 8 || stored.FetchedAt.IsZero() {
		t.Fatalf("stored record = %#v", stored)
	}
	if stored.OriginalData != nil || stored.OriginalMIME != "" {
		t.Fatalf("read returned original bytes = %d, %q; want thumbnail-only projection",
			len(stored.OriginalData), stored.OriginalMIME)
	}

	var storedOriginal []byte
	var storedOriginalMIME string
	var storedOriginalDigest []byte
	var storedOriginalSize int64
	if err := db.NewRaw(`SELECT original_data, original_mime, original_sha256, original_size_bytes
		FROM library_artist_photo WHERE config_identity=? AND artist_mbid=?`, record.ConfigIdentity, mbid).
		Scan(ctx, &storedOriginal, &storedOriginalMIME, &storedOriginalDigest, &storedOriginalSize); err != nil {
		t.Fatalf("read stored original: %v", err)
	}
	if !bytes.Equal(storedOriginal, original) || storedOriginalMIME != "image/png" ||
		!bytes.Equal(storedOriginalDigest, originalDigest[:]) || storedOriginalSize != int64(len(original)) {
		t.Fatalf("stored original = %d bytes, %q, digest %x, size %d", len(storedOriginal),
			storedOriginalMIME, storedOriginalDigest, storedOriginalSize)
	}

	// Direct SQL must not be able to commit an original that disagrees with its
	// checksum or size mirror.
	if _, err := db.ExecContext(ctx, `UPDATE library_artist_photo SET original_size_bytes=original_size_bytes+1
		WHERE config_identity=? AND artist_mbid=?`, record.ConfigIdentity, mbid); err == nil {
		t.Fatal("original size mismatch was accepted by the database")
	}
	if _, err := db.ExecContext(ctx, `UPDATE library_artist_photo SET original_data=original_data || '\x00'::bytea
		WHERE config_identity=? AND artist_mbid=?`, record.ConfigIdentity, mbid); err == nil {
		t.Fatal("original checksum mismatch was accepted by the database")
	}

	replacement := libraryArtistPhotoTestPNG(t, 4, 6)
	replacementDigest := sha256.Sum256(replacement)
	record.Data = replacement
	record.MIME = "image/png"
	record.SHA256 = replacementDigest[:]
	record.SizeBytes = int64(len(replacement))
	record.Width, record.Height = 4, 6
	record.Author = "Another Photographer"
	record.OriginalData = nil
	record.OriginalMIME = ""
	if err := repository.SaveLibraryArtistPhoto(ctx, record); err != nil {
		t.Fatalf("replace: %v", err)
	}
	stored, err = repository.ReadLibraryArtistPhoto(ctx, record.ConfigIdentity, mbid)
	if err != nil {
		t.Fatalf("read replacement: %v", err)
	}
	if stored.Author != "Another Photographer" || !bytes.Equal(stored.Data, replacement) ||
		stored.Width != 4 || stored.Height != 6 {
		t.Fatalf("replacement record = %#v", stored)
	}
	var remainingOriginals int
	if err := db.NewRaw(`SELECT count(*) FROM library_artist_photo
		WHERE config_identity=? AND artist_mbid=? AND (
			original_data IS NOT NULL OR original_mime IS NOT NULL OR
			original_sha256 IS NOT NULL OR original_size_bytes IS NOT NULL
		)`, record.ConfigIdentity, mbid).Scan(ctx, &remainingOriginals); err != nil || remainingOriginals != 0 {
		t.Fatalf("originals after thumbnail-only replacement = %d, %v; want none", remainingOriginals, err)
	}

	otherIdentity, err := repository.ReadLibraryArtistPhoto(ctx, "config-identity-2", mbid)
	if !errors.Is(err, ErrLibraryArtistPhotoNotFound) {
		t.Fatalf("other identity record = %#v, %v", otherIdentity, err)
	}
	otherMBID, err := repository.ReadLibraryArtistPhoto(ctx, record.ConfigIdentity, uuid.NewString())
	if !errors.Is(err, ErrLibraryArtistPhotoNotFound) {
		t.Fatalf("other MBID record = %#v, %v", otherMBID, err)
	}

	for _, test := range []struct {
		name  string
		apply func(*LibraryArtistPhotoRecord)
	}{
		{name: "unverified image URL", apply: func(record *LibraryArtistPhotoRecord) {
			record.ImageURL = "https://example.invalid/photo.png"
		}},
		{name: "unverified source URL", apply: func(record *LibraryArtistPhotoRecord) {
			record.SourceURL = "https://example.invalid/photo"
		}},
		{name: "unsupported MIME", apply: func(record *LibraryArtistPhotoRecord) {
			record.MIME = "text/html"
		}},
		{name: "oversized dimensions", apply: func(record *LibraryArtistPhotoRecord) {
			record.Width = MaxLibraryArtistPhotoDimension + 1
		}},
		{name: "empty image", apply: func(record *LibraryArtistPhotoRecord) {
			record.Data = nil
		}},
		{name: "missing license", apply: func(record *LibraryArtistPhotoRecord) {
			record.License = " "
		}},
		{name: "original bytes without MIME", apply: func(record *LibraryArtistPhotoRecord) {
			record.OriginalData = data
		}},
		{name: "original MIME without bytes", apply: func(record *LibraryArtistPhotoRecord) {
			record.OriginalMIME = "image/png"
		}},
		{name: "unsupported original MIME", apply: func(record *LibraryArtistPhotoRecord) {
			record.OriginalData = data
			record.OriginalMIME = "text/html"
		}},
		{name: "corrupt original envelope", apply: func(record *LibraryArtistPhotoRecord) {
			record.OriginalData = []byte("not an image")
			record.OriginalMIME = "image/png"
		}},
		{name: "oversized original", apply: func(record *LibraryArtistPhotoRecord) {
			record.OriginalData = make([]byte, MaxLibraryArtistPhotoOriginalBytes+1)
			record.OriginalMIME = "image/png"
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			invalid := record
			test.apply(&invalid)
			if err := repository.SaveLibraryArtistPhoto(ctx, invalid); err == nil {
				t.Fatal("save succeeded, want an error")
			}
		})
	}
}

func TestLibraryArtistPhotoNotifiesOnlyOnVisibleChange(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	providerID, providerArtistID, artistID, mbid := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	for _, row := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO provider(id,code) VALUES (?,'musicbrainz')`, []any{providerID}},
		{`INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'Artist')`, []any{providerArtistID, providerID, mbid.String()}},
		{`INSERT INTO local_artist(id,name) VALUES (?,'Artist')`, []any{artistID}},
		{testpostgres.ManualBindingSQL("artist", 1), []any{providerID, providerArtistID, artistID}},
	} {
		if _, err := db.ExecContext(ctx, row.query, row.args...); err != nil {
			t.Fatal(err)
		}
	}
	listener := newDataChangeListener(t, db)
	data := libraryArtistPhotoTestPNG(t, 8, 8)
	digest := sha256.Sum256(data)
	record := LibraryArtistPhotoRecord{
		ConfigIdentity: "photo-config", ArtistMBID: mbid,
		ImageURL:  "https://upload.wikimedia.org/wikipedia/commons/thumb/a/ab/Photo.png/330px-Photo.png",
		SourceURL: "https://commons.wikimedia.org/wiki/File:Photo.png",
		Author:    "Photographer", License: "CC BY-SA 4.0", Data: data, MIME: "image/png",
		SHA256: digest[:], SizeBytes: int64(len(data)), Width: 8, Height: 8,
		FetchedAt: time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC),
	}
	repository := NewLibraryRepository(db)
	if err := repository.SaveLibraryArtistPhoto(ctx, record); err != nil {
		t.Fatal(err)
	}
	listener.expect(t, libraryListChange(), artistChange(artistID))
	if err := repository.SaveLibraryArtistPhoto(ctx, record); err != nil {
		t.Fatal(err)
	}
	listener.expectNone(t)
	record.Author = "Updated author"
	if err := repository.SaveLibraryArtistPhoto(ctx, record); err != nil {
		t.Fatal(err)
	}
	listener.expect(t, libraryListChange(), artistChange(artistID))
}

func TestLibraryArtistPhotoLegacyRowRemainsReadablePostgreSQL(t *testing.T) {
	db := testpostgres.OpenMigrated(t)
	ctx := context.Background()
	repository := NewLibraryRepository(db)

	mbid := uuid.NewString()
	data := libraryArtistPhotoTestPNG(t, 6, 6)
	digest := sha256.Sum256(data)
	const (
		configIdentity = "legacy-config"
		imageURL       = "https://upload.wikimedia.org/wikipedia/commons/thumb/a/ab/Photo.png/330px-Photo.png"
		sourceURL      = "https://commons.wikimedia.org/wiki/File:Photo.png"
		licenseURL     = "https://creativecommons.org/licenses/by/4.0/"
	)
	if _, err := db.NewRaw(`INSERT INTO library_artist_photo
		(config_identity, artist_mbid, image_url, source_url, author, license, license_url,
		 image_data, image_mime, image_sha256, image_size_bytes, image_width, image_height, fetched_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		configIdentity, mbid, imageURL, sourceURL, "Photographer", "CC BY 4.0", licenseURL,
		data, "image/png", digest[:], int64(len(data)), 6, 6,
		time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)).Exec(ctx); err != nil {
		t.Fatalf("insert legacy row: %v", err)
	}

	stored, err := repository.ReadLibraryArtistPhoto(ctx, configIdentity, mbid)
	if err != nil {
		t.Fatalf("read legacy row: %v", err)
	}
	if stored.ImageURL != imageURL || stored.SourceURL != sourceURL || stored.Author != "Photographer" ||
		stored.License != "CC BY 4.0" || stored.LicenseURL == nil || *stored.LicenseURL != licenseURL ||
		!bytes.Equal(stored.Data, data) || stored.MIME != "image/png" ||
		!bytes.Equal(stored.SHA256, digest[:]) || stored.SizeBytes != int64(len(data)) ||
		stored.Width != 6 || stored.Height != 6 {
		t.Fatalf("legacy record = %#v", stored)
	}
	if stored.OriginalData != nil || stored.OriginalMIME != "" {
		t.Fatalf("legacy read returned original bytes = %d, %q", len(stored.OriginalData), stored.OriginalMIME)
	}

	var nullOriginals int
	if err := db.NewRaw(`SELECT count(*) FROM library_artist_photo
		WHERE config_identity=? AND artist_mbid=? AND original_data IS NULL AND original_mime IS NULL
		AND original_sha256 IS NULL AND original_size_bytes IS NULL`, configIdentity, mbid).
		Scan(ctx, &nullOriginals); err != nil || nullOriginals != 1 {
		t.Fatalf("legacy original columns null = %d, %v; want 1", nullOriginals, err)
	}
}
