//go:build integration

package migrations_test

import (
	"context"
	"crypto/sha256"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

// TestLibraryArtistPhotoOriginalSchemaPostgreSQL checks the baseline table
// carries the optional provider original columns and that their SQL constraint
// only admits an all-null or a consistent, stored quartet.
func TestLibraryArtistPhotoOriginalSchemaPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	assertLibraryArtistPhotoOriginalSchema(t, db)
	assertLibraryArtistPhotoOriginalConstraint(t, db)
}

func assertLibraryArtistPhotoOriginalSchema(t *testing.T, db *bun.DB) {
	t.Helper()
	ctx := context.Background()
	var columns int
	if err := db.NewRaw(`SELECT count(*) FROM information_schema.columns
		WHERE table_schema='public' AND table_name='library_artist_photo' AND is_nullable='YES'
		AND (
			(column_name='original_data' AND data_type='bytea') OR
			(column_name='original_mime' AND data_type='text') OR
			(column_name='original_sha256' AND data_type='bytea') OR
			(column_name='original_size_bytes' AND data_type='bigint')
		)`).Scan(ctx, &columns); err != nil || columns != 4 {
		t.Fatalf("library artist photo original columns = %d, %v; want 4", columns, err)
	}
	var constraint int
	if err := db.NewRaw(`SELECT count(*) FROM pg_constraint
		WHERE conrelid='public.library_artist_photo'::regclass
		AND conname='library_artist_photo_original_check' AND contype='c'
		AND pg_get_constraintdef(oid) LIKE '%16777216%'
		AND pg_get_constraintdef(oid) LIKE '%sha256%'`).Scan(ctx, &constraint); err != nil || constraint != 1 {
		t.Fatalf("library artist photo original constraint = %d, %v; want 1", constraint, err)
	}
}

func assertLibraryArtistPhotoOriginalConstraint(t *testing.T, db *bun.DB) {
	t.Helper()
	ctx := context.Background()
	thumbnail := []byte("\x89PNG\r\n\x1a\nthumbnail")
	thumbnailDigest := sha256.Sum256(thumbnail)
	original := []byte("\x89PNG\r\n\x1a\noriginal")
	originalDigest := sha256.Sum256(original)
	insert := func(data, mime, digest any, size any) error {
		t.Helper()
		_, err := db.NewRaw(`INSERT INTO library_artist_photo
			(config_identity, artist_mbid, image_url, source_url, author, license, license_url,
			 image_data, image_mime, image_sha256, image_size_bytes, image_width, image_height,
			 original_data, original_mime, original_sha256, original_size_bytes)
			VALUES (?, ?, 'https://upload.wikimedia.org/wikipedia/commons/thumb/a/ab/Photo.png/330px-Photo.png',
				'https://commons.wikimedia.org/wiki/File:Photo.png', '', 'CC BY-SA 4.0',
				'https://creativecommons.org/licenses/by-sa/4.0/', ?, 'image/png', ?, ?, 8, 6, ?, ?, ?, ?)`,
			uuid.NewString(), uuid.New(), thumbnail, thumbnailDigest[:], int64(len(thumbnail)),
			data, mime, digest, size).Exec(ctx)
		return err
	}
	if err := insert(nil, nil, nil, nil); err != nil {
		t.Fatalf("insert thumbnail-only artist photo: %v", err)
	}
	if err := insert(original, "image/png", originalDigest[:], int64(len(original))); err != nil {
		t.Fatalf("insert artist photo with original: %v", err)
	}
	if err := insert(original, nil, originalDigest[:], int64(len(original))); err == nil {
		t.Fatal("partial original columns inserted; want all-null or all-present")
	}
	if err := insert(original, "image/png", originalDigest[:], int64(len(original)+1)); err == nil {
		t.Fatal("inconsistent original byte size inserted")
	}
	if err := insert(original, "image/png", thumbnailDigest[:], int64(len(original))); err == nil {
		t.Fatal("original digest of different bytes inserted")
	}
	if err := insert(original, "image/png", originalDigest[:1], int64(len(original))); err == nil {
		t.Fatal("truncated original digest inserted")
	}
}
