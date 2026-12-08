//go:build integration

package persistence_test

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestCoverArtArchiveResumeWithPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	repository := persistence.NewLibraryRepository(db)
	ctx := context.Background()
	mbid := uuid.NewString()
	prefix := bytes.Repeat([]byte{0x42}, 600)

	if err := repository.SaveCoverArtArchiveResume(ctx, mbid, persistence.CoverArtArchiveResume{
		ImageID: "42", MIME: "image/png", ETag: `"strong-1"`, TotalSizeBytes: 1000, Data: prefix,
	}); err != nil {
		t.Fatalf("save resume: %v", err)
	}
	resume, found, err := repository.ReadCoverArtArchiveResume(ctx, mbid, "42", "image/png")
	if err != nil || !found || !bytes.Equal(resume.Data, prefix) || resume.ETag != `"strong-1"` ||
		resume.TotalSizeBytes != 1000 || resume.ImageID != "42" {
		t.Fatalf("read resume = %#v, found=%v, %v", resume, found, err)
	}

	// For the same validator and total, a shorter concurrent attempt must not
	// replace progress a longer attempt already stored.
	if err := repository.SaveCoverArtArchiveResume(ctx, mbid, persistence.CoverArtArchiveResume{
		ImageID: "42", MIME: "image/png", ETag: `"strong-1"`, TotalSizeBytes: 1000, Data: prefix[:300],
	}); err != nil {
		t.Fatal(err)
	}
	if resume, found, err := repository.ReadCoverArtArchiveResume(ctx, mbid, "42", "image/png"); err != nil || !found || !bytes.Equal(resume.Data, prefix) {
		t.Fatalf("shorter save replaced prefix: found=%v, len=%d, %v", found, len(resume.Data), err)
	}
	longer := bytes.Repeat([]byte{0x43}, 700)
	if err := repository.SaveCoverArtArchiveResume(ctx, mbid, persistence.CoverArtArchiveResume{
		ImageID: "42", MIME: "image/png", ETag: `"strong-1"`, TotalSizeBytes: 1000, Data: longer,
	}); err != nil {
		t.Fatal(err)
	}
	if resume, found, err := repository.ReadCoverArtArchiveResume(ctx, mbid, "42", "image/png"); err != nil || !found || !bytes.Equal(resume.Data, longer) {
		t.Fatalf("longer save was not stored: found=%v, len=%d, %v", found, len(resume.Data), err)
	}

	// A newer proof for the same image replaces a prefix carrying another MIME.
	if err := repository.SaveCoverArtArchiveResume(ctx, mbid, persistence.CoverArtArchiveResume{
		ImageID: "42", MIME: "image/jpeg", ETag: `"strong-2"`, TotalSizeBytes: 1200, Data: prefix[:500],
	}); err != nil {
		t.Fatalf("replace resume MIME: %v", err)
	}
	if _, found, err := repository.ReadCoverArtArchiveResume(ctx, mbid, "42", "image/png"); err != nil || found {
		t.Fatalf("old MIME resume found=%v, %v", found, err)
	}
	if _, found, err := repository.ReadCoverArtArchiveResume(ctx, mbid, "42", "image/jpeg"); err != nil || !found {
		t.Fatalf("new MIME resume found=%v, %v", found, err)
	}

	for _, invalid := range []persistence.CoverArtArchiveResume{
		{ImageID: "42", MIME: "image/png", ETag: `W/"weak"`, TotalSizeBytes: 1000, Data: prefix},
		{ImageID: "42", MIME: "image/png", ETag: `""`, TotalSizeBytes: 1000, Data: prefix},
		{ImageID: "42", MIME: "image/png", ETag: `"strong-3"`, TotalSizeBytes: 600, Data: prefix},
		{ImageID: "0", MIME: "image/png", ETag: `"strong-3"`, TotalSizeBytes: 1000, Data: prefix},
	} {
		if err := repository.SaveCoverArtArchiveResume(ctx, mbid, invalid); err == nil {
			t.Fatalf("accepted invalid resume: %#v", invalid)
		}
	}

	if err := repository.DeleteCoverArtArchiveResume(ctx, mbid, "42"); err != nil {
		t.Fatalf("delete resume: %v", err)
	}
	if _, found, err := repository.ReadCoverArtArchiveResume(ctx, mbid, "42", "image/jpeg"); err != nil || found {
		t.Fatalf("deleted resume found=%v, %v", found, err)
	}

	// Expired prefixes are removed before use.
	if err := repository.SaveCoverArtArchiveResume(ctx, mbid, persistence.CoverArtArchiveResume{
		ImageID: "43", MIME: "image/png", ETag: `"strong-4"`, TotalSizeBytes: 1000, Data: prefix,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`UPDATE cover_art_archive_resume SET updated_at=now()-interval '48 hours'
		WHERE release_mbid=? AND image_id='43'`, mbid).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, found, err := repository.ReadCoverArtArchiveResume(ctx, mbid, "43", "image/png"); err != nil || found {
		t.Fatalf("expired resume found=%v, %v", found, err)
	}
	var count int
	if err := db.NewRaw(`SELECT count(*) FROM cover_art_archive_resume WHERE release_mbid=?`, mbid).Scan(ctx, &count); err != nil || count != 1 {
		t.Fatalf("rows after expired read = %d, %v; expired row must wait for periodic cleanup", count, err)
	}

	// Periodic cleanup removes old rows without touching fresh progress.
	for _, id := range []string{"44", "45"} {
		if err := repository.SaveCoverArtArchiveResume(ctx, mbid, persistence.CoverArtArchiveResume{
			ImageID: id, MIME: "image/png", ETag: `"strong-5"`, TotalSizeBytes: 1000, Data: prefix,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.NewRaw(`UPDATE cover_art_archive_resume SET updated_at=now()-interval '48 hours'
		WHERE release_mbid=? AND image_id='44'`, mbid).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := repository.DeleteExpiredCoverArtArchiveResumes(ctx, time.Now().Add(-persistence.CoverArtArchiveResumeTTL)); err != nil {
		t.Fatalf("delete expired resumes: %v", err)
	}
	if _, found, err := repository.ReadCoverArtArchiveResume(ctx, mbid, "43", "image/png"); err != nil || found {
		t.Fatalf("expired cleanup left 43 found=%v, %v", found, err)
	}
	if _, found, err := repository.ReadCoverArtArchiveResume(ctx, mbid, "44", "image/png"); err != nil || found {
		t.Fatalf("expired cleanup left 44 found=%v, %v", found, err)
	}
	if _, found, err := repository.ReadCoverArtArchiveResume(ctx, mbid, "45", "image/png"); err != nil || !found {
		t.Fatalf("expired cleanup removed fresh 45 found=%v, %v", found, err)
	}

	// A committed canonical original must reject a new stale prefix under the
	// same serialized release row.
	if err := repository.SaveCoverArtArchiveImageData(ctx, mbid, "46", bytes.Repeat([]byte{0x46}, 800), "image/png", true); err != nil {
		t.Fatalf("save canonical original: %v", err)
	}
	if err := repository.SaveCoverArtArchiveResume(ctx, mbid, persistence.CoverArtArchiveResume{
		ImageID: "46", MIME: "image/png", ETag: `"strong-6"`, TotalSizeBytes: 1000, Data: prefix,
	}); err != nil {
		t.Fatalf("save resume after cached original: %v", err)
	}
	if _, found, err := repository.ReadCoverArtArchiveResume(ctx, mbid, "46", "image/png"); err != nil || found {
		t.Fatalf("resume recreated for cached original found=%v, %v", found, err)
	}
}
