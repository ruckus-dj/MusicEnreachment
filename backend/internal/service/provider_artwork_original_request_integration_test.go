//go:build integration

package service

import (
	"bytes"
	"context"
	"errors"
	"image/color"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/coverart"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestProviderArtworkSharesOriginalRequestBudgetWithPostgreSQL(t *testing.T) {
	t.Parallel()

	for _, terminal := range []struct {
		name        string
		valid       bool
		rejectWrite bool
		state       string
	}{
		{name: "invalid final body", state: "exhausted"},
		{name: "cache write failed", valid: true, rejectWrite: true, state: "exhausted"},
		{name: "last body committed", valid: true, state: "succeeded"},
	} {
		t.Run(terminal.name, func(t *testing.T) {
			t.Parallel()
			db := testpostgres.OpenMigrated(t)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			mbid := uuid.New()
			releaseID := seedProviderArtworkIntegrationRelease(t, ctx, db, mbid.String())
			const imageID = "1001"
			transport := newProviderArtworkIntegrationTransport(t, mbid.String(), `{"images":[{"id":1001,"front":true}]}`)
			transport.frontImageID = imageID
			validPNG := providerArtworkPNG(t, color.RGBA{R: 255, A: 255})
			// A valid PNG signature passes HTTP sniffing; the missing IEND
			// fails the service's complete-original validation.
			transport.addArchive(imageID, validPNG[:len(validPNG)-12], false)
			newService := func() *ProviderArtwork {
				repository := persistence.NewLibraryRepository(db)
				return NewProviderArtwork(repository, coverart.NewClient(&http.Client{Transport: transport}), nil)
			}

			// The separate automatic first-cover path consumes the first debit
			// on exactly the same numeric original later used by the gallery.
			if err := newService().AcquireAutomaticFirstCover(ctx, releaseID, mbid); !errors.Is(err, errProviderArtworkInvalidOriginal) {
				t.Fatalf("first-cover acquisition error = %v, want invalid original", err)
			}
			assertArtworkOriginalRequestBudget(t, ctx, db, mbid, imageID, 1, "pending")
			assertArtworkOriginalRequestBudget(t, ctx, db, mbid, persistence.CoverArtOriginalUnresolvedFront, 0, "pending")

			provider := newService()
			for attempt := 2; attempt <= 4; attempt++ {
				if err := provider.EnsureGallery(ctx, mbid.String()); !errors.Is(err, errProviderArtworkInvalidOriginal) {
					t.Fatalf("gallery attempt %d error = %v, want invalid original", attempt, err)
				}
			}
			// Simulate older charged requests with intervening progress. The
			// next request is both the 30th total and the potential fifth miss.
			if _, err := db.NewRaw(`UPDATE cover_art_original_request_budget SET request_count=?
				WHERE release_mbid=? AND original_id=? AND no_progress_streak=4`,
				persistence.CoverArtOriginalMaxRequests-1, mbid, imageID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			assertArtworkOriginalRequestBudget(t, ctx, db, mbid, imageID, persistence.CoverArtOriginalMaxRequests-1, "pending")

			if terminal.valid {
				transport.addArchive(imageID, validPNG, false)
			}
			provider = newService()
			rejectWrite := errors.New("injected gallery cache write error")
			if terminal.rejectWrite {
				provider.store = rejectingProviderArtworkImageStore{providerArtworkStore: provider.store, err: rejectWrite}
			}
			err := provider.EnsureGallery(ctx, mbid.String())
			switch {
			case terminal.rejectWrite && !errors.Is(err, rejectWrite):
				t.Fatalf("last gallery attempt error = %v, want cache write error", err)
			case terminal.valid && !terminal.rejectWrite && err != nil:
				t.Fatalf("last gallery attempt should commit: %v", err)
			case !terminal.valid && !errors.Is(err, errProviderArtworkInvalidOriginal):
				t.Fatalf("last gallery attempt error = %v, want invalid original", err)
			}
			assertArtworkOriginalRequestBudget(t, ctx, db, mbid, imageID, persistence.CoverArtOriginalMaxRequests, terminal.state)

			numericBefore := transport.countURL(transport.imageURL(imageID))
			provider = newService()
			err = provider.EnsureGallery(ctx, mbid.String())
			if terminal.state == "succeeded" {
				if err != nil {
					t.Fatalf("completed gallery after restart: %v", err)
				}
				if err := provider.EnsureFront(ctx, mbid.String()); err != nil {
					t.Fatalf("front should reuse the last authorized gallery original: %v", err)
				}
				front, err := persistence.NewLibraryRepository(db).ReadCoverArtArchiveFront(ctx, mbid.String())
				if err != nil || !front.Found || !bytes.Equal(front.Data, validPNG) {
					t.Fatalf("cached front found=%v, bytes=%d: %v", front.Found, len(front.Data), err)
				}
			} else {
				if !errors.Is(err, persistence.ErrCoverArtOriginalRequestExhausted) {
					t.Fatalf("gallery retry error = %v, want exhausted", err)
				}
				if err := provider.EnsureFront(ctx, mbid.String()); !errors.Is(err, persistence.ErrCoverArtOriginalRequestExhausted) {
					t.Fatalf("front retry error = %v, want shared exhaustion", err)
				}
			}
			if got := transport.countURL(transport.imageURL(imageID)); got != numericBefore {
				t.Fatalf("retry dispatched %d additional numeric requests", got-numericBefore)
			}
			if got := transport.countURL(transport.archiveURL(imageID)); got != 5 {
				t.Fatalf("archive requests = %d, want 5", got)
			}
			assertArtworkOriginalRequestBudget(t, ctx, db, mbid, imageID, persistence.CoverArtOriginalMaxRequests, terminal.state)
			assertArtworkOriginalRequestBudget(t, ctx, db, mbid, persistence.CoverArtOriginalUnresolvedFront, 0, "pending")
		})
	}
}

func TestProviderArtworkRecoversCacheCommittedDuringAdmissionWithPostgreSQL(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		proven bool
		front  bool
	}{
		{name: "front current redirect proof", proven: true, front: true},
		{name: "front cannot reuse unproven gallery bytes", front: true},
		{name: "gallery cached listed image", proven: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			db := testpostgres.OpenMigrated(t)
			repository := persistence.NewLibraryRepository(db)
			mbid := uuid.New()
			seedProviderArtworkIntegrationRelease(t, ctx, db, mbid.String())
			const id = "1001"
			for range 5 {
				token := uuid.New()
				if err := repository.ReserveCoverArtOriginalRequest(ctx, mbid, id, token); err != nil {
					t.Fatal(err)
				}
				if err := repository.FinishCoverArtOriginalRequest(ctx, mbid, id, token, persistence.CoverArtOriginalRequestConsumed); err != nil {
					t.Fatal(err)
				}
			}
			body := providerArtworkPNG(t, color.RGBA{R: 110, A: 255})
			transport := newProviderArtworkIntegrationTransport(t, mbid.String(), `{"images":[{"id":1001,"front":true}]}`)
			transport.frontImageID = id
			provider := NewProviderArtwork(repository, coverart.NewClient(&http.Client{Transport: transport}), nil)
			published := false
			provider.originals = racingArtworkOriginalStore{
				LibraryRepository: repository,
				afterDenied: func(ctx context.Context) error {
					published = true
					return repository.SaveCoverArtArchiveImageData(ctx, mbid.String(), id, body, "image/png", tt.proven)
				},
			}
			run := provider.EnsureGallery
			if tt.front {
				run = provider.EnsureFront
			}
			err := run(ctx, mbid.String())
			if tt.proven && err != nil || !tt.proven && !errors.Is(err, persistence.ErrCoverArtOriginalRequestExhausted) {
				t.Fatalf("original acquisition with racing cache commit returned %v", err)
			}
			if got := transport.countURL(transport.archiveURL(id)); !published || got != 0 {
				t.Fatalf("cache committed during denial=%v, archive requests=%d", published, got)
			}
			if tt.front {
				front, err := repository.ReadCoverArtArchiveFront(ctx, mbid.String())
				if err != nil || front.Found != tt.proven || tt.proven && (!bytes.Equal(front.Data, body) || front.LastError != nil) {
					t.Fatalf("recovered front found=%v, bytes=%d, error=%v (%v)", front.Found, len(front.Data), front.LastError, err)
				}
			} else {
				state, err := repository.ReadCoverArtArchiveRelease(ctx, mbid.String())
				if err != nil || state.GalleryStatus != persistence.CoverArtArchiveGalleryComplete || state.GalleryError != nil {
					t.Fatalf("gallery recovery state=%q, error=%v (%v)", state.GalleryStatus, state.GalleryError, err)
				}
			}
			assertArtworkOriginalRequestBudget(t, ctx, db, mbid, id, 5, "exhausted")
		})
	}
}

type racingArtworkOriginalStore struct {
	*persistence.LibraryRepository
	afterDenied func(context.Context) error
}

func (store racingArtworkOriginalStore) ReserveCoverArtOriginalRequest(ctx context.Context, release uuid.UUID, originalID string, token uuid.UUID) error {
	err := store.LibraryRepository.ReserveCoverArtOriginalRequest(ctx, release, originalID, token)
	if errors.Is(err, persistence.ErrCoverArtOriginalRequestExhausted) {
		if writeErr := store.afterDenied(ctx); writeErr != nil {
			return writeErr
		}
	}
	return err
}

func TestProviderArtworkDefersOnlyBusyGalleryOriginals(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	repository := persistence.NewLibraryRepository(db)
	mbid := uuid.New()
	seedProviderArtworkIntegrationRelease(t, ctx, db, mbid.String())
	transport := newProviderArtworkIntegrationTransport(t, mbid.String(), `{"images":[{"id":1001},{"id":1003}]}`)
	provider := NewProviderArtwork(repository, coverart.NewClient(&http.Client{Transport: transport}), nil)
	for _, id := range []string{"1001", "1003"} {
		if err := repository.ReserveCoverArtOriginalRequest(ctx, mbid, id, uuid.New()); err != nil {
			t.Fatal(err)
		}
	}
	var lastExpiry time.Time
	if err := db.NewRaw(`SELECT max(claim_expires_at) FROM cover_art_original_request_budget
		WHERE release_mbid=?`, mbid).Scan(ctx, &lastExpiry); err != nil {
		t.Fatal(err)
	}
	assertBusy := func(err error) {
		t.Helper()
		busy, ok := errors.AsType[persistence.CoverArtOriginalRequestBusyError](err)
		if !ok || !errors.Is(err, persistence.ErrCoverArtOriginalRequestBusy) || !busy.ExpiresAt.Equal(lastExpiry) {
			t.Fatalf("gallery returned %v, want live busy through %v", err, lastExpiry)
		}
		for _, id := range []string{"1001", "1003"} {
			if got := transport.countURL(transport.imageURL(id)); got != 0 {
				t.Fatalf("busy image %s dispatched %d times", id, got)
			}
			image, err := repository.ReadCoverArtArchiveImage(ctx, mbid.String(), id)
			if err != nil || image.DownloadError != nil {
				t.Fatalf("busy image %s acquired a false error: %v, %v", id, image.DownloadError, err)
			}
		}
	}
	assertBusy(provider.EnsureGallery(ctx, mbid.String()))
	state, err := repository.ReadCoverArtArchiveRelease(ctx, mbid.String())
	if err != nil || state.GalleryError != nil || state.GalleryStatus == persistence.CoverArtArchiveGalleryComplete {
		t.Fatalf("busy-only gallery changed readiness: %+v, %v", state, err)
	}

	// A genuine failure in a different image still gets recorded, without
	// losing the deferred claim or blocking work on other listed images.
	transport.listing = `{"images":[{"id":1001},{"id":1002},{"id":1003},{"id":1004}]}`
	original := providerArtworkPNG(t, color.RGBA{R: 255, A: 255})
	transport.addArchive("1002", original, true)
	transport.addArchive("1004", original, false)
	assertBusy(provider.EnsureGallery(ctx, mbid.String()))
	state, err = repository.ReadCoverArtArchiveRelease(ctx, mbid.String())
	if err != nil || state.GalleryError == nil || state.GalleryStatus == persistence.CoverArtArchiveGalleryComplete {
		t.Fatalf("mixed gallery lost its genuine failure: %+v, %v", state, err)
	}
	failed, err := repository.ReadCoverArtArchiveImage(ctx, mbid.String(), "1002")
	if err != nil || failed.DownloadError == nil {
		t.Fatalf("genuine image failure was not recorded: %+v, %v", failed, err)
	}
	saved, err := repository.ReadCoverArtArchiveImage(ctx, mbid.String(), "1004")
	if err != nil || !bytes.Equal(saved.Data, original) {
		t.Fatalf("independent image did not complete: cached=%v, %v", saved.Cached, err)
	}
}

type rejectingProviderArtworkImageStore struct {
	providerArtworkStore
	err error
}

func (store rejectingProviderArtworkImageStore) SaveCoverArtArchiveImageData(context.Context, string, string, []byte, string, bool) error {
	return store.err
}

func assertArtworkOriginalRequestBudget(t *testing.T, ctx context.Context, db *bun.DB, mbid uuid.UUID, originalID string, wantCount int, wantState string) {
	t.Helper()
	var count int
	var state string
	err := db.NewRaw(`SELECT request_count, state FROM cover_art_original_request_budget
		WHERE release_mbid=? AND original_id=?`, mbid, originalID).Scan(ctx, &count, &state)
	if err != nil || count != wantCount || state != wantState {
		t.Fatalf("original %q ledger = %d/%q, %v; want %d/%q", originalID, count, state, err, wantCount, wantState)
	}
}
