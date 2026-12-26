//go:build integration

package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/color"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/coverart"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestProviderArtworkRangeSettlementWithPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	for _, tt := range []struct {
		name        string
		status      int
		replacement bool
		invalid     bool
	}{
		{name: "accepted full range", status: http.StatusPartialContent},
		{name: "invalid decoded replacement", status: http.StatusOK, invalid: true},
		{name: "redirected not found leaves prefix", status: http.StatusNotFound},
		{name: "stale range rejection leaves newer prefix", status: http.StatusRequestedRangeNotSatisfiable, replacement: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			repository := persistence.NewLibraryRepository(db)
			edition := uuid.New()
			seedProviderArtworkIntegrationRelease(t, ctx, db, edition.String())
			const id = "1001"
			png := providerArtworkPNG(t, color.RGBA{R: 80, A: 255})
			prefix := persistence.CoverArtArchiveResume{ImageID: id, MIME: "image/png", ETag: `"original"`, TotalSizeBytes: int64(len(png)), Data: png[:24]}
			if err := repository.SaveCoverArtArchiveResume(ctx, edition.String(), prefix); err != nil {
				t.Fatal(err)
			}
			otherMIME := persistence.CoverArtArchiveResume{ImageID: id, MIME: "image/jpeg", ETag: `"jpeg"`, TotalSizeBytes: 100, Data: []byte{0xff, 0xd8, 0xff}}
			if err := repository.SaveCoverArtArchiveResume(ctx, edition.String(), otherMIME); err != nil {
				t.Fatal(err)
			}
			archive := newProviderArtworkIntegrationTransport(t, edition.String(), `{"images":[{"id":1001,"front":true}]}`)
			archive.frontImageID = id
			load := func(mime string, wantFound bool) persistence.CoverArtArchiveResume {
				t.Helper()
				resume, found, err := repository.ReadCoverArtArchiveResume(ctx, edition.String(), id, mime)
				if err != nil || found != wantFound {
					t.Fatalf("resume %s found=%v, error=%v; want found=%v", mime, found, err, wantFound)
				}
				return resume
			}
			original := load("image/png", true)
			sibling := load("image/jpeg", true)
			want := original
			var bodies int
			transport := claimedArtworkRoundTripper(func(req *http.Request) (*http.Response, error) {
				if req.URL.String() != archive.archiveURL(id) {
					return archive.RoundTrip(req)
				}
				bodies++
				if bodies == 2 && tt.replacement {
					if req.Header.Get("Range") != "" || req.Header.Get("If-Range") != "" {
						t.Error("range fallback sent a conditional request")
					}
					return providerArtworkIntegrationResponse(req, http.StatusNotFound, "text/plain", nil), nil
				}
				if req.Header.Get("Range") != "bytes=24-" || req.Header.Get("If-Range") != original.ETag {
					t.Fatalf("request did not resume the observed checkpoint: %v", req.Header)
				}
				switch tt.status {
				case http.StatusPartialContent:
					resp := providerArtworkIntegrationResponse(req, tt.status, "image/png", png[24:])
					resp.Header.Set("Content-Range", fmt.Sprintf("bytes 24-%d/%d", len(png)-1, len(png)))
					resp.Header.Set("ETag", original.ETag)
					return resp, nil
				case http.StatusOK:
					resp := providerArtworkIntegrationResponse(req, tt.status, "image/png", png[:len(png)-12])
					resp.Header.Set("ETag", `"changed"`)
					return resp, nil
				case http.StatusRequestedRangeNotSatisfiable:
					prefix.Data = png[:40]
					if err := repository.SaveCoverArtArchiveResume(ctx, edition.String(), prefix); err != nil {
						t.Fatal(err)
					}
					want = load("image/png", true)
					if want.Generation == original.Generation {
						t.Fatal("new checkpoint did not supersede the observed generation")
					}
				}
				return providerArtworkIntegrationResponse(req, tt.status, "text/plain", nil), nil
			})
			provider := NewProviderArtwork(repository, coverart.NewClient(&http.Client{Transport: transport}), nil)
			err := provider.EnsureFront(ctx, edition.String())
			success := tt.status == http.StatusPartialContent
			if (err == nil) != success || tt.invalid && !errors.Is(err, errProviderArtworkInvalidOriginal) {
				t.Fatalf("front result = %v, want success=%v", err, success)
			}
			front, err := repository.ReadCoverArtArchiveFront(ctx, edition.String())
			if err != nil || front.Found != success || front.Checked != success ||
				success && (front.ImageID == nil || *front.ImageID != id || !bytes.Equal(front.Data, png)) {
				t.Fatalf("unexpected front readiness: found=%v checked=%v linked=%v, error=%v", front.Found, front.Checked, front.ImageID, err)
			}
			if got := load("image/jpeg", true); got.Generation != sibling.Generation {
				t.Fatal("settlement changed an unrelated MIME checkpoint")
			}
			wantResume := !success && !tt.invalid
			if got := load("image/png", wantResume); wantResume && (got.Generation != want.Generation || !bytes.Equal(got.Data, want.Data)) {
				t.Fatal("settlement changed a checkpoint that it did not contradict")
			}
			wantBodies, state := 1, "pending"
			if tt.replacement {
				wantBodies = 2
			}
			if success {
				state = "succeeded"
			}
			if bodies != wantBodies {
				t.Fatalf("archive requests = %d, want %d", bodies, wantBodies)
			}
			assertArtworkOriginalRequestBudget(t, ctx, db, edition, id, wantBodies, state)
		})
	}
}

type claimedArtworkRoundTripper func(*http.Request) (*http.Response, error)

func (roundTrip claimedArtworkRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return roundTrip(req)
}

func TestProviderArtworkAcceptsFrontAndSettlesClaimAtomically(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name           string
		rollback       bool
		identicalApple bool
		cancel         bool
	}{
		{name: "committed despite ambiguous reply"},
		{name: "rolled back with failed settlement", rollback: true},
		{name: "rolled back over identical Apple front", rollback: true, identicalApple: true},
		{name: "committed despite ambiguous reply to cancelled caller", cancel: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			callCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			db := testpostgres.OpenMigrated(t)
			repository := persistence.NewLibraryRepository(db)
			edition := uuid.New()
			const id = "1001"
			png := providerArtworkPNG(t, color.RGBA{R: 80, A: 255})
			if tt.identicalApple {
				png = providerArtworkPNG(t, color.White) // Same bytes as seedAppleFrontForCAARefresh.
			}
			if err := repository.SaveCoverArtArchiveResume(ctx, edition.String(), persistence.CoverArtArchiveResume{
				ImageID: id, MIME: "image/png", ETag: `"original"`, TotalSizeBytes: int64(len(png)), Data: png[:24],
			}); err != nil {
				t.Fatal(err)
			}
			if tt.rollback {
				if _, err := db.ExecContext(ctx, `CREATE FUNCTION refuse_artwork_success() RETURNS trigger LANGUAGE plpgsql
					AS $$ BEGIN RAISE EXCEPTION 'injected budget success failure'; END; $$;
					CREATE TRIGGER refuse_artwork_success BEFORE UPDATE ON cover_art_original_request_budget
					FOR EACH ROW WHEN (NEW.state = 'succeeded') EXECUTE FUNCTION refuse_artwork_success()`); err != nil {
					t.Fatal(err)
				}
			}
			transport := newProviderArtworkIntegrationTransport(t, edition.String(), `{"images":[]}`)
			transport.frontImageID = id
			transport.addArchive(id, png, false)
			provider := NewProviderArtwork(repository, coverart.NewClient(&http.Client{Transport: transport}), nil)
			if !tt.rollback {
				store := ambiguousArtworkCompletionStore{LibraryRepository: repository}
				if tt.cancel {
					store.afterCommit = cancel
				}
				provider.originals = store
			}
			run := provider.EnsureFront
			if tt.identicalApple || !tt.rollback && !tt.cancel {
				seedAppleFrontForCAARefresh(t, db, provider, edition.String())
				run = provider.RefreshFront
			}
			err := run(callCtx, edition.String())
			if (err != nil) != (tt.rollback || tt.cancel) || tt.cancel && !errors.Is(err, context.Canceled) {
				t.Fatalf("front completion returned %v; rollback=%v cancelled=%v", err, tt.rollback, tt.cancel)
			}
			if tt.rollback && !strings.Contains(err.Error(), "injected budget success failure") {
				t.Fatalf("expected settlement trigger failure, got %v", err)
			}
			front, err := repository.ReadCoverArtArchiveFront(ctx, edition.String())
			wantFront := !tt.rollback || tt.identicalApple
			if err != nil || front.Found != wantFront || wantFront && !bytes.Equal(front.Data, png) {
				t.Fatalf("front cache found=%v, error=%v; rollback=%v", front.Found, err, tt.rollback)
			}
			if tt.identicalApple {
				var apple bool
				if err := db.NewRaw(`SELECT front_apple_music_url IS NOT NULL FROM cover_art_archive_release WHERE release_mbid=?`,
					edition).Scan(ctx, &apple); err != nil || !apple {
					t.Fatalf("rollback lost Apple front: %v", err)
				}
			}
			prefix, found, err := repository.ReadCoverArtArchiveResume(ctx, edition.String(), id, "image/png")
			if err != nil || found != tt.rollback || found && !bytes.Equal(prefix.Data, png[:24]) {
				t.Fatalf("checkpoint found=%v, error=%v; rollback=%v", found, err, tt.rollback)
			}
			state := "succeeded"
			if tt.rollback {
				state = "pending"
			}
			assertArtworkOriginalRequestBudget(t, ctx, db, edition, id, 1, state)
			var claimed bool
			if err := db.NewRaw(`SELECT claim_expires_at IS NOT NULL FROM cover_art_original_request_budget WHERE release_mbid=? AND original_id=?`,
				edition, id).Scan(ctx, &claimed); err != nil || claimed != tt.rollback {
				t.Fatalf("claim active=%v, error=%v; rollback=%v", claimed, err, tt.rollback)
			}
			if got := transport.countURL(transport.archiveURL(id)); got != 1 {
				t.Fatalf("completion performed %d archive transfers, want one", got)
			}
		})
	}
}

type ambiguousArtworkCompletionStore struct {
	*persistence.LibraryRepository
	afterCommit func()
}

func (store ambiguousArtworkCompletionStore) SaveClaimedCoverArtArchiveFront(ctx context.Context, edition uuid.UUID, id string, token uuid.UUID, data []byte, mime string, witness *persistence.CoverArtArchiveResumeWitness) (bool, error) {
	applied, err := store.LibraryRepository.SaveClaimedCoverArtArchiveFront(ctx, edition, id, token, data, mime, witness)
	if err != nil || !applied {
		return applied, err
	}
	if store.afterCommit != nil {
		store.afterCommit()
	}
	return false, errors.New("injected connection loss after commit")
}

func TestProviderArtworkUnprovenCacheWriteRequiresLiveClaim(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	for _, tt := range []struct {
		name        string
		front, live bool
	}{
		{name: "expired direct gallery original"},
		{name: "expired front original with mismatched MIME", front: true},
		{name: "live front original with mismatched MIME", front: true, live: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			repository := persistence.NewLibraryRepository(db)
			edition := uuid.New()
			seedProviderArtworkIntegrationRelease(t, ctx, db, edition.String())
			const id = "1001"
			png := providerArtworkPNG(t, color.RGBA{R: 80, A: 255})
			archive := newProviderArtworkIntegrationTransport(t, edition.String(), `{"images":[{"id":1001,"front":true}]}`)
			jpegURL := strings.TrimSuffix(archive.archiveURL(id), ".png") + ".jpg"
			if err := repository.SaveCoverArtArchiveResume(ctx, edition.String(), persistence.CoverArtArchiveResume{
				ImageID: id, MIME: "image/jpeg", ETag: `"canonical"`, TotalSizeBytes: 100, Data: []byte{0xff, 0xd8, 0xff},
			}); err != nil {
				t.Fatal(err)
			}
			checkpoint, found, err := repository.ReadCoverArtArchiveResume(ctx, edition.String(), id, "image/jpeg")
			if err != nil || !found {
				t.Fatalf("seeded checkpoint found=%v, error=%v", found, err)
			}
			var bodies int
			transport := claimedArtworkRoundTripper(func(req *http.Request) (*http.Response, error) {
				switch req.URL.String() {
				case archive.frontURL():
					return providerArtworkIntegrationRedirect(req, jpegURL), nil
				case archive.imageURL(id), jpegURL:
					bodies++
					if tt.front && req.Header.Get("Range") != "bytes=3-" {
						t.Errorf("front original did not observe the original checkpoint")
					}
					if !tt.live {
						if _, err := db.ExecContext(ctx, `UPDATE cover_art_original_request_budget SET claim_expires_at = clock_timestamp() - interval '1 second'
							WHERE release_mbid=? AND original_id=?`, edition, id); err != nil {
							return nil, err
						}
					}
					return providerArtworkIntegrationResponse(req, http.StatusOK, "image/png", png), nil
				default:
					return archive.RoundTrip(req)
				}
			})
			provider := NewProviderArtwork(repository, coverart.NewClient(&http.Client{Transport: transport}), nil)
			run := provider.EnsureGallery
			if tt.front {
				run = provider.EnsureFront
			}
			if err := run(ctx, edition.String()); tt.live && err != nil || !tt.live && !errors.Is(err, errArtworkOriginalNotApplied) {
				t.Fatalf("claim returned %v; live=%v", err, tt.live)
			}
			current, found, err := repository.ReadCoverArtArchiveResume(ctx, edition.String(), id, "image/jpeg")
			if err != nil || found == tt.live || found && current.Generation != checkpoint.Generation {
				t.Fatalf("checkpoint found=%v, error=%v; live=%v", found, err, tt.live)
			}
			state, err := repository.ReadCoverArtArchiveRelease(ctx, edition.String())
			wantFront := persistence.CoverArtArchiveUnchecked
			if tt.live {
				wantFront = persistence.CoverArtArchiveFrontPresent
				front, err := repository.ReadCoverArtArchiveFront(ctx, edition.String())
				if err != nil || front.ImageID != nil || !bytes.Equal(front.Data, png) {
					t.Fatalf("mismatched MIME did not create an independent front: found=%v image=%v error=%v", front.Found, front.ImageID, err)
				}
			}
			if err != nil || state.FrontStatus != wantFront ||
				state.GalleryStatus == persistence.CoverArtArchiveGalleryComplete || len(state.Images) != 0 && state.Images[0].Cached {
				t.Fatalf("claim changed readiness or cache unexpectedly: %+v, error=%v", state, err)
			}
			assertArtworkOriginalRequestBudget(t, ctx, db, edition, id, 1, "pending")
			var claimed bool
			var misses int
			if err := db.NewRaw(`SELECT claim_expires_at IS NOT NULL, no_progress_streak FROM cover_art_original_request_budget
				WHERE release_mbid=? AND original_id=?`, edition, id).Scan(ctx, &claimed, &misses); err != nil ||
				claimed == tt.live || tt.live && misses != 1 || !tt.live && misses != 0 {
				t.Fatalf("claim active=%v misses=%d error=%v; live=%v", claimed, misses, err, tt.live)
			}
			if bodies != 1 {
				t.Fatalf("claim attempted %d body requests; want one", bodies)
			}
		})
	}
}

func TestProviderArtworkSharesOriginalRequestBudgetWithPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)

	for _, terminal := range []struct {
		name  string
		valid bool
		state string
	}{
		{name: "invalid final body", state: "exhausted"},
		{name: "last body committed", valid: true, state: "succeeded"},
	} {
		t.Run(terminal.name, func(t *testing.T) {
			t.Parallel()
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
			err := provider.EnsureGallery(ctx, mbid.String())
			switch {
			case terminal.valid && err != nil:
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
	db := testpostgres.OpenMigrated(t)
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
