//go:build integration

package persistence_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestCoverArtArchiveCacheWithPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	repository := persistence.NewLibraryRepository(db)
	ctx := context.Background()
	mbid := uuid.NewString()

	state, err := repository.ReadCoverArtArchiveRelease(ctx, mbid)
	if err != nil {
		t.Fatal(err)
	}
	if state.ReleaseMBID != mbid || state.FrontStatus != persistence.CoverArtArchiveUnchecked ||
		state.GalleryStatus != persistence.CoverArtArchiveUnchecked || len(state.Images) != 0 {
		t.Fatalf("initial cache state = %#v", state)
	}
	front, err := repository.ReadCoverArtArchiveFront(ctx, mbid)
	if err != nil || front.Status != persistence.CoverArtArchiveUnchecked || front.Data != nil {
		t.Fatalf("initial front = %#v, %v", front, err)
	}

	images := []persistence.CoverArtArchiveImage{
		{ID: "2", Front: true, Types: []string{"Front"}, Comment: "front", ThumbnailURL: "https://example.test/2-250.jpg"},
		{ID: "10", Back: true, Types: []string{"Back"}, Comment: "back", ThumbnailURL: "https://example.test/10-250.jpg"},
	}
	if err := repository.SaveCoverArtArchiveGalleryCandidates(ctx, mbid, images); err != nil {
		t.Fatal(err)
	}
	state, err = repository.ReadCoverArtArchiveRelease(ctx, mbid)
	if err != nil {
		t.Fatal(err)
	}
	if state.GalleryStatus != persistence.CoverArtArchiveUnchecked || state.GalleryCheckedAt != nil ||
		len(state.Images) != 2 || state.Images[0].ID != "2" || state.Images[1].ID != "10" ||
		!state.Images[0].Front || state.Images[0].Cached || state.Images[0].Types[0] != "Front" {
		t.Fatalf("gallery candidates = %#v", state)
	}
	if state.FrontStatus != persistence.CoverArtArchiveUnchecked {
		t.Fatalf("gallery candidate write changed front status: %#v", state)
	}

	imageData := []byte("cached-image-bytes")
	if err := repository.UpsertCoverArtArchiveImage(ctx, mbid, "2", imageData, "image/png"); err != nil {
		t.Fatal(err)
	}
	if err := repository.UpsertCoverArtArchiveImage(ctx, mbid, "10", []byte("back-image-bytes"), "image/jpeg"); err != nil {
		t.Fatal(err)
	}
	cached, err := repository.ReadCoverArtArchiveImage(ctx, mbid, "2")
	if err != nil {
		t.Fatal(err)
	}
	if !cached.Cached || !bytes.Equal(cached.Data, imageData) || cached.MIME == nil || *cached.MIME != "image/png" || cached.SizeBytes == nil || *cached.SizeBytes != int64(len(imageData)) {
		t.Fatalf("cached image = %#v", cached)
	}
	if err := repository.CompleteCoverArtArchiveGallery(ctx, mbid); err != nil {
		t.Fatal(err)
	}
	state, err = repository.ReadCoverArtArchiveRelease(ctx, mbid)
	if err != nil {
		t.Fatal(err)
	}
	if state.GalleryStatus != persistence.CoverArtArchiveGalleryComplete || state.GalleryCheckedAt == nil {
		t.Fatalf("complete gallery status = %#v", state)
	}

	// Repeating the same listing is idempotent and must not erase cached bytes.
	if err := repository.SaveCoverArtArchiveGalleryCandidates(ctx, mbid, images); err != nil {
		t.Fatal(err)
	}
	again, err := repository.ReadCoverArtArchiveImage(ctx, mbid, "2")
	if err != nil || !bytes.Equal(again.Data, imageData) {
		t.Fatalf("idempotent gallery write lost image bytes: %#v, %v", again, err)
	}
	relisted, err := repository.ReadCoverArtArchiveRelease(ctx, mbid)
	if err != nil || relisted.GalleryStatus != persistence.CoverArtArchiveUnchecked || len(relisted.Images) != 2 {
		t.Fatalf("refreshed candidates status = %#v, %v", relisted, err)
	}
	if err := repository.CompleteCoverArtArchiveGallery(ctx, mbid); err != nil {
		t.Fatal(err)
	}

	if err := repository.RecordCoverArtArchiveGalleryError(ctx, mbid, "provider timeout"); err != nil {
		t.Fatal(err)
	}
	failed, err := repository.ReadCoverArtArchiveRelease(ctx, mbid)
	if err != nil || failed.GalleryStatus != persistence.CoverArtArchiveGalleryComplete ||
		failed.GalleryError == nil || *failed.GalleryError != "provider timeout" || len(failed.Images) != 2 {
		t.Fatalf("gallery error changed usable state: %#v, %v", failed, err)
	}

	// Gallery-only bytes are not proof of the canonical original. A front with
	// the same numeric ID must not overwrite them and falls back to standalone
	// bytes, leaving the gallery row independent.
	frontData := []byte("cached-front-bytes")
	if err := repository.SaveCoverArtArchiveFront(ctx, mbid, "2", frontData, "image/jpeg"); err != nil {
		t.Fatal(err)
	}
	front, err = repository.ReadCoverArtArchiveFront(ctx, mbid)
	if err != nil || front.Status != persistence.CoverArtArchiveFrontPresent || !bytes.Equal(front.Data, frontData) || front.ImageID != nil {
		t.Fatalf("standalone fallback front = %#v, %v", front, err)
	}
	var releaseFrontBytes, imageFrontBytes []byte
	if err := db.NewRaw(`SELECT front_data FROM cover_art_archive_release WHERE release_mbid=?`, mbid).Scan(ctx, &releaseFrontBytes); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT data FROM cover_art_archive_image WHERE release_mbid=? AND image_id='2'`, mbid).Scan(ctx, &imageFrontBytes); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(releaseFrontBytes, frontData) || !bytes.Equal(imageFrontBytes, imageData) {
		t.Fatalf("front overwrote unproven gallery bytes: release=%q image=%q", releaseFrontBytes, imageFrontBytes)
	}
	if err := repository.RecordCoverArtArchiveFrontError(ctx, mbid, "temporary failure"); err != nil {
		t.Fatal(err)
	}
	front, err = repository.ReadCoverArtArchiveFront(ctx, mbid)
	if err != nil || front.Status != persistence.CoverArtArchiveFrontPresent || !bytes.Equal(front.Data, frontData) || front.LastError == nil {
		t.Fatalf("front error erased usable bytes: %#v, %v", front, err)
	}
	if err := repository.MarkCoverArtArchiveFrontAbsent(ctx, mbid); err != nil {
		t.Fatal(err)
	}
	front, err = repository.ReadCoverArtArchiveFront(ctx, mbid)
	if err != nil || front.Status != persistence.CoverArtArchiveFrontAbsent || front.Data != nil || front.CheckedAt == nil || front.ImageID != nil {
		t.Fatalf("absent front = %#v, %v", front, err)
	}
	// Absence clears the pointer but retires neither the cached original nor
	// its current listing.
	if err := repository.RecordCoverArtArchiveFrontError(ctx, mbid, "later failure"); err != nil {
		t.Fatal(err)
	}
	front, err = repository.ReadCoverArtArchiveFront(ctx, mbid)
	if err != nil || front.Status != persistence.CoverArtArchiveFrontAbsent || front.LastError == nil {
		t.Fatalf("front error changed definitive absence: %#v, %v", front, err)
	}

	if err := repository.RecordCoverArtArchiveImageError(ctx, mbid, "2", "download failed"); err != nil {
		t.Fatal(err)
	}
	cached, err = repository.ReadCoverArtArchiveImage(ctx, mbid, "2")
	if err != nil || !bytes.Equal(cached.Data, imageData) || !cached.Listed || cached.DownloadError == nil {
		t.Fatalf("image error erased cached bytes: %#v, %v", cached, err)
	}

	// A definitive empty listing hides previous entries but keeps their bytes.
	if err := repository.SaveCoverArtArchiveGallery(ctx, mbid, nil); err != nil {
		t.Fatal(err)
	}
	empty, err := repository.ReadCoverArtArchiveRelease(ctx, mbid)
	if err != nil || empty.GalleryStatus != persistence.CoverArtArchiveGalleryComplete || len(empty.Images) != 0 || empty.GalleryError != nil {
		t.Fatalf("empty complete gallery = %#v, %v", empty, err)
	}
	unlisted, err := repository.ReadCoverArtArchiveImage(ctx, mbid, "2")
	if err != nil || !bytes.Equal(unlisted.Data, imageData) || unlisted.Listed {
		t.Fatalf("unlisted image bytes = %#v, %v", unlisted, err)
	}
}

func TestCoverArtArchiveLinkedFrontWithPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	repository := persistence.NewLibraryRepository(db)
	ctx := context.Background()
	mbid := uuid.NewString()
	imageID := "7"
	frontData := []byte("linked-front-original-bytes")

	if err := repository.SaveCoverArtArchiveFront(ctx, mbid, imageID, frontData, "image/png"); err != nil {
		t.Fatal(err)
	}
	state, err := repository.ReadCoverArtArchiveRelease(ctx, mbid)
	if err != nil {
		t.Fatal(err)
	}
	if state.FrontStatus != persistence.CoverArtArchiveFrontPresent || state.FrontImageID == nil ||
		*state.FrontImageID != imageID || len(state.Images) != 0 {
		t.Fatalf("linked front before listing = %#v", state)
	}
	front, err := repository.ReadCoverArtArchiveFront(ctx, mbid)
	if err != nil || front.Status != persistence.CoverArtArchiveFrontPresent || !front.Found ||
		front.ImageID == nil || *front.ImageID != imageID || !bytes.Equal(front.Data, frontData) ||
		front.MIME == nil || *front.MIME != "image/png" || front.SizeBytes == nil || *front.SizeBytes != int64(len(frontData)) {
		t.Fatalf("linked front read = %#v, %v", front, err)
	}
	wantDigest := sha256.Sum256(frontData)
	if !bytes.Equal(front.SHA256, wantDigest[:]) {
		t.Fatalf("linked front digest = %x, want %x", front.SHA256, wantDigest)
	}
	image, err := repository.ReadCoverArtArchiveImage(ctx, mbid, imageID)
	if err != nil || !image.Cached || image.Listed || !bytes.Equal(image.Data, frontData) {
		t.Fatalf("unlisted linked image = %#v, %v", image, err)
	}
	var releaseBytes []byte
	var storedCopies int
	if err := db.NewRaw(`SELECT front_data FROM cover_art_archive_release WHERE release_mbid=?`, mbid).Scan(ctx, &releaseBytes); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM cover_art_archive_image WHERE release_mbid=? AND data IS NOT NULL`, mbid).Scan(ctx, &storedCopies); err != nil {
		t.Fatal(err)
	}
	if releaseBytes != nil || storedCopies != 1 {
		t.Fatalf("linked front storage release=%q image copies=%d; want exactly one image copy", releaseBytes, storedCopies)
	}

	// The first gallery listing adopts the existing bytes without copying them.
	listed := []persistence.CoverArtArchiveImage{{ID: imageID, Front: true, Types: []string{"Front"}}}
	if err := repository.SaveCoverArtArchiveGallery(ctx, mbid, listed); err != nil {
		t.Fatal(err)
	}
	state, err = repository.ReadCoverArtArchiveRelease(ctx, mbid)
	if err != nil || state.GalleryStatus != persistence.CoverArtArchiveGalleryComplete || len(state.Images) != 1 ||
		state.Images[0].ID != imageID || !state.Images[0].Listed || !state.Images[0].Cached || state.FrontImageID == nil || *state.FrontImageID != imageID {
		t.Fatalf("front after gallery listing = %#v, %v", state, err)
	}
	front, err = repository.ReadCoverArtArchiveFront(ctx, mbid)
	if err != nil || !bytes.Equal(front.Data, frontData) {
		t.Fatalf("gallery listing changed linked front: %#v, %v", front, err)
	}
	// Arbitrary gallery bytes must not overwrite the certified original.
	if err := repository.SaveCoverArtArchiveImageData(ctx, mbid, imageID, []byte("arbitrary-gallery-bytes"), "image/png", false); err != nil {
		t.Fatal(err)
	}
	image, err = repository.ReadCoverArtArchiveImage(ctx, mbid, imageID)
	if err != nil || !bytes.Equal(image.Data, frontData) {
		t.Fatalf("gallery bytes overwrote certified original: %#v, %v", image, err)
	}
	// Even a later canonical download must not rewrite an already certified
	// original; the existing bytes stay immutable.
	if err := repository.SaveCoverArtArchiveImageData(ctx, mbid, imageID, []byte("new-canonical-bytes"), "image/png", true); err != nil {
		t.Fatal(err)
	}
	image, err = repository.ReadCoverArtArchiveImage(ctx, mbid, imageID)
	if err != nil || !bytes.Equal(image.Data, frontData) {
		t.Fatalf("canonical upsert overwrote certified original: %#v, %v", image, err)
	}

	// A proven gallery row can appear while the front download is in flight.
	// Same MIME is not enough: differing front bytes must stay standalone.
	raceMBID := uuid.NewString()
	provenGallery := []byte("proven-gallery-original")
	differentFront := []byte("different-canonical-front")
	if err := repository.SaveCoverArtArchiveImageData(ctx, raceMBID, "12", provenGallery, "image/png", true); err != nil {
		t.Fatal(err)
	}
	if err := repository.SaveCoverArtArchiveFront(ctx, raceMBID, "12", differentFront, "image/png"); err != nil {
		t.Fatal(err)
	}
	raceFront, err := repository.ReadCoverArtArchiveFront(ctx, raceMBID)
	if err != nil || raceFront.ImageID != nil || !bytes.Equal(raceFront.Data, differentFront) {
		t.Fatalf("differing proven front = %#v, %v", raceFront, err)
	}
	raceImage, err := repository.ReadCoverArtArchiveImage(ctx, raceMBID, "12")
	if err != nil || !bytes.Equal(raceImage.Data, provenGallery) {
		t.Fatalf("differing front overwrote proven gallery bytes: %#v, %v", raceImage, err)
	}
	if err := repository.SaveCoverArtArchiveFront(ctx, raceMBID, "12", provenGallery, "image/png"); err != nil {
		t.Fatal(err)
	}
	raceFront, err = repository.ReadCoverArtArchiveFront(ctx, raceMBID)
	if err != nil || raceFront.ImageID == nil || *raceFront.ImageID != "12" || !bytes.Equal(raceFront.Data, provenGallery) {
		t.Fatalf("matching proven front = %#v, %v", raceFront, err)
	}

	// Retiring the listing keeps the original and the front link intact.
	if err := repository.SaveCoverArtArchiveGallery(ctx, mbid, nil); err != nil {
		t.Fatal(err)
	}
	image, err = repository.ReadCoverArtArchiveImage(ctx, mbid, imageID)
	if err != nil || image.Listed || !image.Cached || !bytes.Equal(image.Data, frontData) {
		t.Fatalf("retired linked image = %#v, %v", image, err)
	}
	front, err = repository.ReadCoverArtArchiveFront(ctx, mbid)
	if err != nil || !bytes.Equal(front.Data, frontData) || front.ImageID == nil || *front.ImageID != imageID {
		t.Fatalf("retired listing changed linked front: %#v, %v", front, err)
	}

	// Absence clears the pointer but leaves the verified original unlisted.
	if err := repository.MarkCoverArtArchiveFrontAbsent(ctx, mbid); err != nil {
		t.Fatal(err)
	}
	front, err = repository.ReadCoverArtArchiveFront(ctx, mbid)
	if err != nil || front.Status != persistence.CoverArtArchiveFrontAbsent || front.ImageID != nil || front.Data != nil {
		t.Fatalf("absent linked front = %#v, %v", front, err)
	}
	image, err = repository.ReadCoverArtArchiveImage(ctx, mbid, imageID)
	if err != nil || !image.Cached || !bytes.Equal(image.Data, frontData) {
		t.Fatalf("absence deleted cached original: %#v, %v", image, err)
	}

	// Link reuses an existing unlisted proven original without new bytes.
	if err := repository.LinkCoverArtArchiveFront(ctx, mbid, imageID, "image/png"); err != nil {
		t.Fatal(err)
	}
	front, err = repository.ReadCoverArtArchiveFront(ctx, mbid)
	if err != nil || front.Status != persistence.CoverArtArchiveFrontPresent || !bytes.Equal(front.Data, frontData) ||
		front.ImageID == nil || *front.ImageID != imageID {
		t.Fatalf("linked unlisted front = %#v, %v", front, err)
	}

	// Missing and unproven originals report the not-found sentinel and leave
	// the previous front untouched.
	if err := repository.LinkCoverArtArchiveFront(ctx, mbid, "999", "image/png"); !errors.Is(err, persistence.ErrCoverArtArchiveImageNotFound) {
		t.Fatalf("link missing original error = %v, want not found", err)
	}
	if err := repository.SaveCoverArtArchiveGalleryCandidates(ctx, mbid, []persistence.CoverArtArchiveImage{{ID: "9", Back: true}}); err != nil {
		t.Fatal(err)
	}
	galleryOnly := []byte("gallery-only-bytes")
	if err := repository.UpsertCoverArtArchiveImage(ctx, mbid, "9", galleryOnly, "image/png"); err != nil {
		t.Fatal(err)
	}
	if err := repository.LinkCoverArtArchiveFront(ctx, mbid, "9", "image/png"); !errors.Is(err, persistence.ErrCoverArtArchiveImageNotFound) {
		t.Fatalf("link unproven gallery original error = %v, want not found", err)
	}
	front, err = repository.ReadCoverArtArchiveFront(ctx, mbid)
	if err != nil || !bytes.Equal(front.Data, frontData) || front.ImageID == nil || *front.ImageID != imageID {
		t.Fatalf("failed link changed front = %#v, %v", front, err)
	}

	// Canonical proof makes the same cached gallery row linkable.
	if err := repository.SaveCoverArtArchiveImageData(ctx, mbid, "9", galleryOnly, "image/png", true); err != nil {
		t.Fatal(err)
	}
	if err := repository.LinkCoverArtArchiveFront(ctx, mbid, "9", "image/png"); err != nil {
		t.Fatal(err)
	}
	front, err = repository.ReadCoverArtArchiveFront(ctx, mbid)
	if err != nil || !bytes.Equal(front.Data, galleryOnly) || front.ImageID == nil || *front.ImageID != "9" {
		t.Fatalf("linked proven gallery original = %#v, %v", front, err)
	}

	// Integrity belongs to PostgreSQL, not only to callers.
	if _, err := db.NewRaw(`UPDATE cover_art_archive_release SET front_data=? WHERE release_mbid=?`, frontData, mbid).Exec(ctx); err == nil {
		t.Fatal("release accepted linked bytes and a linked image at the same time")
	}
	if _, err := db.NewRaw(`UPDATE cover_art_archive_release SET front_image_id='999' WHERE release_mbid=?`, mbid).Exec(ctx); err == nil {
		t.Fatal("release linked a front image from outside its cached rows")
	}
	if _, err := db.NewRaw(`UPDATE cover_art_archive_release SET front_image_mime='image/jpeg' WHERE release_mbid=?`, mbid).Exec(ctx); err == nil {
		t.Fatal("release linked an unproven MIME for its front image")
	}

	// A provider answer without a listing identity keeps the standalone path.
	standaloneMBID := uuid.NewString()
	standaloneData := []byte("standalone-front-bytes")
	if err := repository.SaveCoverArtArchiveFront(ctx, standaloneMBID, "", standaloneData, "image/jpeg"); err != nil {
		t.Fatal(err)
	}
	standalone, err := repository.ReadCoverArtArchiveFront(ctx, standaloneMBID)
	if err != nil || standalone.Status != persistence.CoverArtArchiveFrontPresent || standalone.ImageID != nil ||
		!bytes.Equal(standalone.Data, standaloneData) || standalone.MIME == nil || *standalone.MIME != "image/jpeg" {
		t.Fatalf("standalone front = %#v, %v", standalone, err)
	}

	// Deleting a release still cascades to its images through the existing
	// release foreign key even though the front now references an image.
	deleteMBID := uuid.NewString()
	if err := repository.SaveCoverArtArchiveFront(ctx, deleteMBID, "11", []byte("delete-me-front"), "image/png"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`DELETE FROM cover_art_archive_release WHERE release_mbid=?`, deleteMBID).Exec(ctx); err != nil {
		t.Fatalf("delete linked release: %v", err)
	}
	var remaining int
	if err := db.NewRaw(`SELECT count(*) FROM cover_art_archive_image WHERE release_mbid=?`, deleteMBID).Scan(ctx, &remaining); err != nil || remaining != 0 {
		t.Fatalf("linked release cascade left %d images: %v", remaining, err)
	}
}

func TestCoverArtArchiveFrontPlaceholderWithPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	repository := persistence.NewLibraryRepository(db)
	ctx := context.Background()

	// An interrupted gallery leaves a listed row without bytes. A canonical
	// front fills that row and preserves its listing metadata.
	placeholderMBID := uuid.NewString()
	listed := []persistence.CoverArtArchiveImage{{
		ID: "5", Front: true, Types: []string{"Front"}, Comment: "front cover",
		ThumbnailURL: "https://example.test/5-250.jpg",
	}}
	if err := repository.SaveCoverArtArchiveGalleryCandidates(ctx, placeholderMBID, listed); err != nil {
		t.Fatal(err)
	}
	frontData := []byte("placeholder-front-original")
	if err := repository.SaveCoverArtArchiveFront(ctx, placeholderMBID, "5", frontData, "image/png"); err != nil {
		t.Fatal(err)
	}
	state, err := repository.ReadCoverArtArchiveRelease(ctx, placeholderMBID)
	if err != nil || len(state.Images) != 1 || state.Images[0].ID != "5" ||
		!state.Images[0].Listed || !state.Images[0].Cached || !state.Images[0].Front ||
		state.Images[0].Comment != "front cover" || state.FrontImageID == nil || *state.FrontImageID != "5" {
		t.Fatalf("placeholder after front = %#v, %v", state, err)
	}
	image, err := repository.ReadCoverArtArchiveImage(ctx, placeholderMBID, "5")
	if err != nil || !image.Listed || !image.Cached || !bytes.Equal(image.Data, frontData) {
		t.Fatalf("placeholder image = %#v, %v", image, err)
	}
	var originalMIME *string
	if err := db.NewRaw(`SELECT original_mime FROM cover_art_archive_image
		WHERE release_mbid=? AND image_id='5'`, placeholderMBID).Scan(ctx, &originalMIME); err != nil ||
		originalMIME == nil || *originalMIME != "image/png" {
		t.Fatalf("placeholder provenance = %v, %v", originalMIME, err)
	}
	front, err := repository.ReadCoverArtArchiveFront(ctx, placeholderMBID)
	if err != nil || !bytes.Equal(front.Data, frontData) || front.ImageID == nil || *front.ImageID != "5" {
		t.Fatalf("placeholder front read = %#v, %v", front, err)
	}

	// Identical unproven cached bytes are promoted without a separate copy.
	promoteMBID := uuid.NewString()
	if err := repository.SaveCoverArtArchiveGalleryCandidates(ctx, promoteMBID, []persistence.CoverArtArchiveImage{{ID: "6", Front: true}}); err != nil {
		t.Fatal(err)
	}
	if err := repository.UpsertCoverArtArchiveImage(ctx, promoteMBID, "6", frontData, "image/png"); err != nil {
		t.Fatal(err)
	}
	if err := repository.SaveCoverArtArchiveFront(ctx, promoteMBID, "6", frontData, "image/png"); err != nil {
		t.Fatal(err)
	}
	state, err = repository.ReadCoverArtArchiveRelease(ctx, promoteMBID)
	if err != nil || state.FrontImageID == nil || *state.FrontImageID != "6" {
		t.Fatalf("promoted front = %#v, %v", state, err)
	}
	if err := db.NewRaw(`SELECT original_mime FROM cover_art_archive_image
		WHERE release_mbid=? AND image_id='6'`, promoteMBID).Scan(ctx, &originalMIME); err != nil ||
		originalMIME == nil || *originalMIME != "image/png" {
		t.Fatalf("promoted provenance = %v, %v", originalMIME, err)
	}
}

func TestCoverArtArchiveValidationWithPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	repository := persistence.NewLibraryRepository(db)
	ctx := context.Background()
	mbid := uuid.NewString()

	for _, test := range []struct {
		name string
		err  error
	}{
		{name: "invalid mbid", err: repository.SaveCoverArtArchiveGallery(ctx, "not-a-mbid", nil)},
		{name: "invalid image id", err: repository.SaveCoverArtArchiveGallery(ctx, mbid, []persistence.CoverArtArchiveImage{{ID: "0"}})},
		{name: "duplicate image id", err: repository.SaveCoverArtArchiveGallery(ctx, mbid, []persistence.CoverArtArchiveImage{{ID: "1"}, {ID: "1"}})},
		{name: "invalid front mime", err: repository.SaveCoverArtArchiveFront(ctx, mbid, "", []byte("image"), "image/gif")},
		{name: "empty gallery error", err: repository.RecordCoverArtArchiveGalleryError(ctx, mbid, "  ")},
		{name: "complete without candidates", err: repository.CompleteCoverArtArchiveGallery(ctx, mbid)},
	} {
		if test.err == nil {
			t.Errorf("%s was accepted", test.name)
		}
	}
	if err := repository.SaveCoverArtArchiveGalleryCandidates(ctx, mbid, []persistence.CoverArtArchiveImage{{ID: "1"}}); err != nil {
		t.Fatal(err)
	}
	if err := repository.CompleteCoverArtArchiveGallery(ctx, mbid); err == nil {
		t.Fatal("gallery completed with an undownloaded listed image")
	}
	state, err := repository.ReadCoverArtArchiveRelease(ctx, mbid)
	if err != nil || state.GalleryStatus != persistence.CoverArtArchiveUnchecked || state.GalleryCheckedAt != nil {
		t.Fatalf("failed gallery completion changed status: %#v, %v", state, err)
	}
	if err := repository.UpsertCoverArtArchiveImage(ctx, mbid, "1", []byte("image"), "image/png"); err != nil {
		t.Fatal(err)
	}
	if err := repository.CompleteCoverArtArchiveGallery(ctx, mbid); err != nil {
		t.Fatal(err)
	}
}

func TestReadLibraryArtistCoverArtReleaseMBIDsWithPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	repository := persistence.NewLibraryRepository(db)
	ctx := context.Background()

	configIdentity := "musicbrainz-config-1"
	artistMBID := uuid.NewString()
	providerID := uuid.New()
	sourceID := uuid.New()
	providerArtistID := uuid.New()
	localArtistID := uuid.New()
	otherLocalArtistID := uuid.New()
	providerDiscographyRelease := uuid.NewString()
	providerOtherArtistRelease := uuid.NewString()
	providerRemovedRelease := uuid.NewString()
	providerInvalidRelease := "not-a-release-mbid"
	localReleaseMBID := uuid.NewString()
	localNoSourceMBID := uuid.NewString()
	localOtherArtistMBID := uuid.NewString()

	if _, err := db.NewRaw(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity', ?)`, configIdentity).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO provider(id,code) VALUES (?, 'musicbrainz')`, providerID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity) VALUES (?,?,'musicbrainz','https://musicbrainz.test',?)`,
		sourceID, providerID, configIdentity).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO provider_artist(id,provider_id,provider_key,name) VALUES (?,?,?,'Discography Artist')`,
		providerArtistID, providerID, artistMBID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO local_artist(id,name) VALUES (?, 'Discography Artist'), (?, 'Other Artist')`,
		localArtistID, otherLocalArtistID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(testpostgres.ManualBindingSQL("artist", 1),
		providerID, providerArtistID, localArtistID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO provider_artist_discography(provider_source_id,provider_id,configuration_identity,artist_mbid,release_count,completed_at,release_mbids,release_hints,content_revision,last_verified_at)
		VALUES (?,?,?,?,1,now(),jsonb_build_array(?::text),jsonb_build_array(jsonb_build_object('release_id',?::text,'title','Release','artist_credit','Discography Artist')),1,now())`,
		sourceID, providerID, configIdentity, artistMBID, providerDiscographyRelease, providerDiscographyRelease).Exec(ctx); err != nil {
		t.Fatal(err)
	}

	credit := `{"artist-credit":[{"artist":{"id":"` + artistMBID + `"}}]}`
	evidence := `{"artist-credit":{"authority":1,"fetch_order":1}}`
	otherCredit := `{"artist-credit":[{"artist":{"id":"` + uuid.NewString() + `"}}]}`
	for _, entity := range []struct {
		key      string
		fields   string
		evidence string
	}{
		{providerOtherArtistRelease, otherCredit, evidence},
		{providerRemovedRelease, credit, evidence},
		{providerInvalidRelease, credit, evidence},
	} {
		if _, err := db.NewRaw(`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,fields,field_evidence,raw_source,authority,fetch_order)
			VALUES (?,?,'release',?,?::jsonb,?::jsonb,'{}'::jsonb,1,1)`,
			sourceID, providerID, entity.key, entity.fields, entity.evidence).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}

	insertLocalRelease := func(localReleaseID uuid.UUID, releaseMBID string, artistID uuid.UUID, withSource bool) {
		t.Helper()
		err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			providerReleaseID := uuid.New()
			if _, err := tx.NewRaw(`INSERT INTO local_release(id,title) VALUES (?, 'Release')`, localReleaseID).Exec(ctx); err != nil {
				return err
			}
			if _, err := tx.NewRaw(`INSERT INTO release_artist(release_id,position,artist_id) VALUES (?,0,?)`, localReleaseID, artistID).Exec(ctx); err != nil {
				return err
			}
			if _, err := tx.NewRaw(`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'Release')`,
				providerReleaseID, providerID, releaseMBID).Exec(ctx); err != nil {
				return err
			}
			if _, err := tx.NewRaw(testpostgres.ManualBindingSQL("release", 1),
				providerID, providerReleaseID, localReleaseID).Exec(ctx); err != nil {
				return err
			}
			if !withSource {
				return nil
			}
			trackID, variantID := uuid.New(), uuid.New()
			if _, err := tx.NewRaw(`INSERT INTO local_track(id,title) VALUES (?, 'Track')`, trackID).Exec(ctx); err != nil {
				return err
			}
			if _, err := tx.NewRaw(`WITH fixture_position AS (
				INSERT INTO release_track(id,release_id,track_id,medium,position,displayed_number) VALUES (?,?,?,0,0,'A1') RETURNING release_id, medium
			), fixture_medium AS (
				INSERT INTO release_medium(release_id,medium)
				SELECT DISTINCT release_id, medium FROM fixture_position
				ON CONFLICT (release_id,medium) DO NOTHING
			) SELECT 1 FROM fixture_position`,
				uuid.New(), localReleaseID, trackID).Exec(ctx); err != nil {
				return err
			}
			if _, err := tx.NewRaw(`INSERT INTO media_variant(id,size_bytes) VALUES (?,1)`, variantID).Exec(ctx); err != nil {
				return err
			}
			if _, err := tx.NewRaw(`INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method) VALUES (?,?,?,false,true,'manual')`,
				uuid.New(), trackID, variantID).Exec(ctx); err != nil {
				return err
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	insertLocalRelease(uuid.MustParse(localReleaseMBID), localReleaseMBID, localArtistID, true)
	noSourceID := uuid.MustParse(localNoSourceMBID)
	insertLocalRelease(noSourceID, localNoSourceMBID, localArtistID, false)
	otherArtistID := uuid.MustParse(localOtherArtistMBID)
	insertLocalRelease(otherArtistID, localOtherArtistMBID, otherLocalArtistID, true)

	got, err := repository.ReadLibraryArtistCoverArtReleaseMBIDs(ctx, localArtistID)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{providerDiscographyRelease, localReleaseMBID}
	slices.Sort(want)
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("cover art projection = %#v, want %#v", got, want)
	}
	for mbid, expected := range map[string]bool{
		localReleaseMBID:           true,
		localNoSourceMBID:          false,
		localOtherArtistMBID:       true,
		providerDiscographyRelease: false,
	} {
		eligible, err := repository.CoverArtArchiveGalleryEligible(ctx, mbid)
		if err != nil || eligible != expected {
			t.Fatalf("gallery eligibility for %s = %t, %v; want %t", mbid, eligible, err, expected)
		}
	}

	// A verified empty catalog contributes no provider releases, even when
	// matching credit projections remain.
	if _, err := db.NewRaw(`UPDATE provider_artist_discography SET release_mbids='[]'::jsonb, release_hints='[]'::jsonb, release_count=0 WHERE provider_source_id=?`, sourceID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	got, err = repository.ReadLibraryArtistCoverArtReleaseMBIDs(ctx, localArtistID)
	if err != nil || len(got) != 1 || got[0] != localReleaseMBID {
		t.Fatalf("projection with empty discography = %#v, %v", got, err)
	}

	// A missing discography does not authorize provider
	// releases, but a source-linked local release remains eligible.
	if _, err := db.NewRaw(`DELETE FROM provider_artist_discography WHERE provider_source_id=?`, sourceID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	got, err = repository.ReadLibraryArtistCoverArtReleaseMBIDs(ctx, localArtistID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != localReleaseMBID {
		t.Fatalf("projection without complete discography = %#v", got)
	}

	// A configuration change invalidates the cached discography scope.
	if _, err := db.NewRaw(`INSERT INTO provider_artist_discography(provider_source_id,provider_id,configuration_identity,artist_mbid,release_count,completed_at,release_mbids,release_hints,content_revision,last_verified_at)
		VALUES (?,?,?,?,1,now(),jsonb_build_array(?::text),jsonb_build_array(jsonb_build_object('release_id',?::text,'title','Release','artist_credit','Discography Artist')),1,now())`,
		sourceID, providerID, configIdentity, artistMBID, providerDiscographyRelease, providerDiscographyRelease).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`UPDATE app_setting SET setting_value='musicbrainz-config-2' WHERE setting_name='musicbrainz_config_identity'`).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	got, err = repository.ReadLibraryArtistCoverArtReleaseMBIDs(ctx, localArtistID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != localReleaseMBID {
		t.Fatalf("projection with changed configuration = %#v", got)
	}
}
