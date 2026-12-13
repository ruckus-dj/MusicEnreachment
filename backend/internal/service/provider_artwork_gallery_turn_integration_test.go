//go:build integration

package service

import (
	"context"
	"errors"
	"image/color"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/coverart"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestProviderArtworkGalleryTurnsRotateDurablyAndWaitForEarliestRetry(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	repo := persistence.NewLibraryRepository(db)
	edition := uuid.New()
	mbid := edition.String()
	seedProviderArtworkIntegrationRelease(t, ctx, db, mbid)
	png := providerArtworkPNG(t, color.RGBA{R: 80, A: 255})
	if err := repo.SaveCoverArtArchiveFront(ctx, mbid, "100", png, "image/png"); err != nil {
		t.Fatal(err)
	}
	busy := uuid.New()
	if err := repo.ReserveCoverArtOriginalRequest(ctx, edition, "120", busy); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		token := uuid.New()
		if err := repo.ReserveCoverArtOriginalRequest(ctx, edition, "130", token); err != nil {
			t.Fatal(err)
		}
		if err := repo.FinishCoverArtOriginalRequest(ctx, edition, "130", token, persistence.CoverArtOriginalRequestConsumed); err != nil {
			t.Fatal(err)
		}
	}
	archive := newProviderArtworkIntegrationTransport(t, mbid, `{"images":[{"id":100,"front":true},
		{"id":110},{"id":120},{"id":130},{"id":141},{"id":142},{"id":143},{"id":144},{"id":145},{"id":146},{"id":147}]}`)
	var bodies []string
	var rateLimits int
	transport := claimedArtworkRoundTripper(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "archive.org" {
			return archive.RoundTrip(req)
		}
		id := strings.TrimSuffix(req.URL.Path[strings.LastIndex(req.URL.Path, "-")+1:], ".png")
		bodies = append(bodies, id)
		if id == "110" && rateLimits < 2 {
			rateLimits++
			response := providerArtworkIntegrationResponse(req, http.StatusTooManyRequests, "", nil)
			response.Header.Set("Retry-After", "3600")
			return response, nil
		}
		return providerArtworkIntegrationResponse(req, http.StatusOK, "image/png", png), nil
	})
	execution := seedArtworkGalleryTurnExecution(t, ctx, db, mbid)
	run := func(nextBody string) error {
		t.Helper()
		before := len(bodies)
		// A new service/repository simulates a process restart between all
		// deliveries: no in-memory state may drive the cursor or timers.
		service := NewProviderArtwork(persistence.NewLibraryRepository(db), coverart.NewClient(&http.Client{Transport: transport}), nil)
		err := service.EnsureEditionGalleryTurn(ctx, mbid, EditionArtworkFrontAttempts{}, execution)
		var want []string
		if nextBody != "" {
			want = []string{nextBody}
		}
		if got := bodies[before:]; !slices.Equal(got, want) {
			t.Fatalf("bodies this turn = %v, want %v (gallery error: %v)", got, want, err)
		}
		execution = nextArtworkGalleryTurnExecution(t, ctx, db, execution)
		return err
	}
	_ = requireArtworkGalleryContinuation(t, run("110"))
	forceArtworkGalleryRetryDue(t, ctx, db, edition, "110")
	// Even when the first target is immediately made due again, the cursor
	// starts at its successor rather than letting it crowd out healthy work.
	for _, id := range []string{"141", "142", "143", "144", "145", "146", "147"} {
		_ = requireArtworkGalleryContinuation(t, run(id))
		assertArtworkOriginalRequestBudget(t, ctx, db, edition, id, 1, "succeeded")
	}
	wait := requireArtworkGalleryContinuation(t, run("110"))
	var retryAt time.Time
	if err := db.NewRaw(`SELECT retry_at FROM cover_art_original_request_budget WHERE release_mbid=? AND original_id='110'`,
		edition).Scan(ctx, &retryAt); err != nil {
		t.Fatal(err)
	}
	if !wait.WakeAt.Equal(retryAt) || wait.WakeAfter < time.Minute || wait.WakeAfter > 2*time.Minute {
		t.Fatalf("earliest bounded wake = %+v, want retry deadline %s before the busy claim expires", wait, retryAt)
	}
	again := requireArtworkGalleryContinuation(t, run(""))
	if !again.WakeAt.Equal(retryAt) {
		t.Fatalf("wake after service restart = %s, want %s", again.WakeAt, retryAt)
	}
	assertArtworkOriginalRequestBudget(t, ctx, db, edition, "110", 2, "pending")
	assertArtworkOriginalRequestBudget(t, ctx, db, edition, "120", 1, "pending")
	assertArtworkOriginalRequestBudget(t, ctx, db, edition, "130", 5, "exhausted")
	forceArtworkGalleryRetryDue(t, ctx, db, edition, "110")
	forceArtworkGalleryWakeDue(t, ctx, db, execution)
	_ = requireArtworkGalleryContinuation(t, run("110"))
	if err := repo.FinishCoverArtOriginalRequest(ctx, edition, "120", busy, persistence.CoverArtOriginalRequestNotDispatched); err != nil {
		t.Fatal(err)
	}
	forceArtworkGalleryWakeDue(t, ctx, db, execution)
	if err := run("120"); err != nil {
		t.Fatalf("only an exhausted original remains: %v", err)
	}
	assertArtworkOriginalRequestBudget(t, ctx, db, edition, "110", 3, "succeeded")
	assertArtworkOriginalRequestBudget(t, ctx, db, edition, "120", 1, "succeeded")
	for _, id := range []string{"100", "130"} {
		if got := archive.countURL(archive.imageURL(id)); got != 0 {
			t.Fatalf("cached/exhausted image %s requested %d times", id, got)
		}
	}
	if got := archive.countURL(archive.listingURL()); got != 1 {
		t.Fatalf("list requests across restarted deliveries = %d, want 1", got)
	}
	state, err := repo.ReadCoverArtArchiveRelease(ctx, mbid)
	if err != nil || state.GalleryStatus == persistence.CoverArtArchiveGalleryComplete ||
		state.FrontStatus != persistence.CoverArtArchiveFrontPresent {
		t.Fatalf("incomplete gallery changed front/readiness: front=%q gallery=%q, %v", state.FrontStatus, state.GalleryStatus, err)
	}
}

func TestProviderArtworkGalleryTurnYieldsRejectedRangeAndCompletes(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	repo := persistence.NewLibraryRepository(db)
	edition := uuid.New()
	mbid := edition.String()
	local := seedProviderArtworkIntegrationRelease(t, ctx, db, mbid)
	png := providerArtworkPNG(t, color.RGBA{R: 80, A: 255})
	prefix := persistence.CoverArtArchiveResume{ImageID: "100", MIME: "image/png", ETag: `"original"`, TotalSizeBytes: int64(len(png)), Data: png[:24]}
	if err := repo.SaveCoverArtArchiveResume(ctx, mbid, prefix); err != nil {
		t.Fatal(err)
	}
	archive := newProviderArtworkIntegrationTransport(t, mbid, `{"images":[{"id":100},{"id":200}]}`)
	var exchanged []string
	transport := claimedArtworkRoundTripper(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "archive.org" {
			return archive.RoundTrip(req)
		}
		id := strings.TrimSuffix(req.URL.Path[strings.LastIndex(req.URL.Path, "-")+1:], ".png")
		rng := req.Header.Get("Range")
		exchanged = append(exchanged, id+":"+rng)
		if rng != "" {
			return providerArtworkIntegrationResponse(req, http.StatusRequestedRangeNotSatisfiable, "", nil), nil
		}
		return providerArtworkIntegrationResponse(req, http.StatusOK, "image/png", png), nil
	})
	service := NewProviderArtwork(repo, coverart.NewClient(&http.Client{Transport: transport}), nil)
	execution := seedArtworkGalleryTurnExecution(t, ctx, db, mbid)
	run := func(attempts EditionArtworkFrontAttempts) error {
		t.Helper()
		err := service.EnsureEditionGalleryTurn(ctx, mbid, attempts, execution)
		execution = nextArtworkGalleryTurnExecution(t, ctx, db, execution)
		return err
	}
	witness := EditionArtworkFrontAttempts{originals: []coverart.CanonicalOriginal{{ReleaseMBID: mbid, ID: "100", MIME: "image/png"}}}
	_ = requireArtworkGalleryContinuation(t, run(witness))
	if len(exchanged) != 0 {
		t.Fatalf("same-delivery front witness allowed a gallery body: %v", exchanged)
	}
	_ = requireArtworkGalleryContinuation(t, run(EditionArtworkFrontAttempts{}))
	if got := exchanged; !slices.Equal(got, []string{"200:"}) {
		t.Fatalf("rotation after canonical deferral = %v, want the next listed original", got)
	}
	wait := requireArtworkGalleryContinuation(t, run(EditionArtworkFrontAttempts{}))
	if got := exchanged; !slices.Equal(got, []string{"200:", "100:bytes=24-"}) || wait.WakeAt.IsZero() {
		t.Fatalf("rejected range did not yield with a persisted retry: %v, %+v", got, wait)
	}
	assertArtworkOriginalRequestBudget(t, ctx, db, edition, "100", 1, "pending")
	view, err := NewReleaseCoverGallery(repo, nil).Read(ctx, local)
	if err != nil || len(view.Items) != 2 || view.Items[0].LastFailure == nil ||
		view.Items[0].LastFailure.HTTPStatus == nil || *view.Items[0].LastFailure.HTTPStatus != 416 {
		t.Fatalf("rejected range did not retain the 416 from its own debit: %+v, %v", view, err)
	}
	archive.frontImageID = "100"
	frontErr := service.EnsureFront(ctx, mbid)
	notDue, ok := errors.AsType[persistence.CoverArtOriginalRequestNotDueError](frontErr)
	if !ok || !notDue.RetryAt.Equal(wait.WakeAt) || len(exchanged) != 2 {
		t.Fatalf("front lookup during the original cooldown = %v, bodies = %v", frontErr, exchanged)
	}
	frontState, err := repo.ReadCoverArtArchiveRelease(ctx, mbid)
	if err != nil || frontState.FrontStatus != persistence.CoverArtArchiveUnchecked || frontState.FrontError != nil {
		t.Fatalf("front cooldown changed front readiness: status=%q front error=%v read error=%v", frontState.FrontStatus, frontState.FrontError, err)
	}
	if _, found, err := repo.ReadCoverArtArchiveResume(ctx, mbid, "100", "image/png"); err != nil || found {
		t.Fatalf("rejected range checkpoint found=%v, %v", found, err)
	}
	forceArtworkGalleryRetryDue(t, ctx, db, edition, "100")
	forceArtworkGalleryWakeDue(t, ctx, db, execution)
	if err := run(EditionArtworkFrontAttempts{}); err != nil {
		t.Fatalf("last gallery turn: %v", err)
	}
	if got := exchanged; !slices.Equal(got, []string{"200:", "100:bytes=24-", "100:"}) {
		t.Fatalf("full fallback did not run in its own turn: %v", got)
	}
	assertArtworkOriginalRequestBudget(t, ctx, db, edition, "100", 2, "succeeded")
	state, err := repo.ReadCoverArtArchiveRelease(ctx, mbid)
	if err != nil || state.GalleryStatus != persistence.CoverArtArchiveGalleryComplete {
		t.Fatalf("all listed originals cached: gallery status = %q, %v", state.GalleryStatus, err)
	}
}

func TestProviderArtworkGalleryTurnPersistsListingCooldownWithoutDebit(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	repo := persistence.NewLibraryRepository(db)
	edition := uuid.New()
	mbid := edition.String()
	seedProviderArtworkIntegrationRelease(t, ctx, db, mbid)
	archive := newProviderArtworkIntegrationTransport(t, mbid, `{"images":[]}`)
	var listings int
	transport := claimedArtworkRoundTripper(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() == archive.listingURL() {
			listings++
			if listings == 1 {
				response := providerArtworkIntegrationResponse(req, http.StatusTooManyRequests, "", nil)
				response.Header.Set("Retry-After", "3600")
				return response, nil
			}
		}
		return archive.RoundTrip(req)
	})
	run := func(execution persistence.ReleaseArtworkExecution) error {
		t.Helper()
		service := NewProviderArtwork(repo, coverart.NewClient(&http.Client{Transport: transport}), nil)
		return service.EnsureEditionGalleryTurn(ctx, mbid, EditionArtworkFrontAttempts{}, execution)
	}
	execution := seedArtworkGalleryTurnExecution(t, ctx, db, mbid)
	wait := requireArtworkGalleryContinuation(t, run(execution))
	if wait.WakeAt.IsZero() || wait.WakeAfter < time.Minute || wait.WakeAfter > 2*time.Minute {
		t.Fatalf("listing cooldown = %+v, want bounded provider delay", wait)
	}
	execution = nextArtworkGalleryTurnExecution(t, ctx, db, execution)
	again := requireArtworkGalleryContinuation(t, run(execution))
	if listings != 1 || !again.WakeAt.Equal(wait.WakeAt) {
		t.Fatalf("early execution repeated a listing or changed its deadline: listings=%d, wait=%+v", listings, again)
	}
	var committed time.Time
	if err := db.NewRaw(`SELECT committed_attempted_at FROM library_artwork_delivery WHERE river_job_id=?`, execution.JobID).Scan(ctx, &committed); err != nil {
		t.Fatal(err)
	}
	if !committed.Equal(execution.AttemptedAt) {
		t.Fatalf("early execution handoff fenced by %s, want %s", committed, execution.AttemptedAt)
	}
	forceArtworkGalleryWakeDue(t, ctx, db, execution)
	execution = nextArtworkGalleryTurnExecution(t, ctx, db, execution)
	if err := run(execution); err != nil || listings != 2 {
		t.Fatalf("due listing should finish on the empty response: listings=%d, %v", listings, err)
	}
	if _, err := db.NewRaw(`UPDATE river_job SET state='completed', finalized_at=clock_timestamp()
		WHERE id=?`, execution.JobID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := run(seedArtworkGalleryTurnExecution(t, ctx, db, mbid)); err != nil || listings != 2 {
		t.Fatalf("new demand relisted a complete gallery: listings=%d, %v", listings, err)
	}
	var requests int
	if err := db.NewRaw(`SELECT count(*) FROM cover_art_original_request_budget WHERE release_mbid=?`, edition).Scan(ctx, &requests); err != nil {
		t.Fatal(err)
	}
	if requests != 0 {
		t.Fatalf("listing consumed %d original request budgets", requests)
	}
}

func TestProviderArtworkGalleryTurnFencesDispatchAndSettlementAgainstSupersession(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name         string
		beforeSend   bool
		cancelJob    bool
		status       int
		wantRequests int
	}{
		{name: "after selection", beforeSend: true},
		{name: "cancelled before saving original", cancelJob: true, status: http.StatusOK, wantRequests: 1},
		{name: "before saving cooldown", status: http.StatusTooManyRequests, wantRequests: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			db := testpostgres.OpenMigratedWithRiver(t)
			ctx := t.Context()
			repo := persistence.NewLibraryRepository(db)
			edition := uuid.New()
			mbid := edition.String()
			seedProviderArtworkIntegrationRelease(t, ctx, db, mbid)
			execution := seedArtworkGalleryTurnExecution(t, ctx, db, mbid)
			supersede := func(ctx context.Context) error {
				if tt.cancelJob {
					_, err := db.NewRaw(`UPDATE river_job SET state='cancelled', finalized_at=clock_timestamp()
						WHERE id=?`, execution.JobID).Exec(ctx)
					return err
				}
				_, err := db.NewRaw(`UPDATE river_job SET attempted_at=attempted_at+interval '1 microsecond'
					WHERE id=?`, execution.JobID).Exec(ctx)
				return err
			}
			png := providerArtworkPNG(t, color.White)
			archive := newProviderArtworkIntegrationTransport(t, mbid, `{"images":[{"id":100}]}`)
			var bodies int
			transport := claimedArtworkRoundTripper(func(req *http.Request) (*http.Response, error) {
				if req.URL.String() != archive.imageURL("100") {
					return archive.RoundTrip(req)
				}
				bodies++
				if tt.beforeSend {
					t.Error("superseded execution sent an original request")
					return providerArtworkIntegrationResponse(req, http.StatusBadGateway, "", nil), nil
				}
				if err := supersede(req.Context()); err != nil {
					return nil, err
				}
				if tt.status == http.StatusTooManyRequests {
					response := providerArtworkIntegrationResponse(req, tt.status, "", nil)
					response.Header.Set("Retry-After", "90")
					return response, nil
				}
				return providerArtworkIntegrationResponse(req, tt.status, "image/png", png), nil
			})
			service := NewProviderArtwork(repo, coverart.NewClient(&http.Client{Transport: transport}), nil)
			if tt.beforeSend {
				service.store = artworkGallerySelectionStore{LibraryRepository: repo, afterSelection: supersede}
			}
			err := service.EnsureEditionGalleryTurn(ctx, mbid, EditionArtworkFrontAttempts{}, execution)
			if !errors.Is(err, persistence.ErrReleaseArtworkExecutionStale) || bodies != tt.wantRequests {
				t.Fatalf("superseded gallery turn: bodies=%d, error=%v; want bodies=%d and stale", bodies, err, tt.wantRequests)
			}
			image, err := repo.ReadCoverArtArchiveImage(ctx, mbid, "100")
			if err != nil || image.Cached {
				t.Fatalf("superseded execution changed gallery cache: cached=%v, error=%v", image.Cached, err)
			}
			var count, settled int
			err = db.NewRaw(`SELECT COALESCE(sum(request_count), 0),
					count(*) FILTER (WHERE retry_at IS NOT NULL OR claim_expires_at IS NULL)
				FROM cover_art_original_request_budget WHERE release_mbid=?`, edition).Scan(ctx, &count, &settled)
			if err != nil || count != tt.wantRequests || settled != 0 {
				t.Fatalf("superseded gallery ledger: count=%d, settled=%d, error=%v", count, settled, err)
			}
		})
	}
}

func TestProviderArtworkGalleryRetrySkipsTargetChangedAfterSelection(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"removed", "superseded", "cached by ordinary turn"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			db := testpostgres.OpenMigratedWithRiver(t)
			ctx := t.Context()
			repo := persistence.NewLibraryRepository(db)
			edition := uuid.New()
			mbid := edition.String()
			releaseID := seedProviderArtworkIntegrationRelease(t, ctx, db, mbid)
			listing := []persistence.CoverArtArchiveImage{{ID: "100"}, {ID: "200"}}
			if err := repo.SaveCoverArtArchiveGalleryCandidates(ctx, mbid, listing); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"100", "200"} {
				token := uuid.New()
				if err := repo.ReserveCoverArtOriginalRequest(ctx, edition, id, token); err != nil {
					t.Fatal(err)
				}
				if err := repo.FinishCoverArtOriginalRequest(ctx, edition, id, token, persistence.CoverArtOriginalRequestNotDispatched); err != nil {
					t.Fatal(err)
				}
			}
			execution := seedArtworkGalleryTurnExecution(t, ctx, db, mbid)
			const scope = `[{"image_id":"100","epoch":1},{"image_id":"200","epoch":1}]`
			if _, err := db.ExecContext(ctx, `WITH batch AS (
				UPDATE river_job SET args=args||jsonb_build_object('gallery_retry', ?::jsonb, 'gallery_retry_release_id', ?::uuid)
				WHERE id=? RETURNING args
			) UPDATE library_artwork_delivery SET job_args=batch.args
				FROM batch WHERE river_job_id=?`, scope, releaseID, execution.JobID, execution.JobID); err != nil {
				t.Fatal(err)
			}
			png := providerArtworkPNG(t, color.White)
			var paths []string
			client := coverart.NewClient(&http.Client{Transport: claimedArtworkRoundTripper(func(req *http.Request) (*http.Response, error) {
				paths = append(paths, req.URL.Path)
				return providerArtworkIntegrationResponse(req, http.StatusOK, "image/png", png), nil
			})})
			var ordinaryExecution persistence.ReleaseArtworkExecution
			if change == "cached by ordinary turn" {
				ordinaryExecution = seedArtworkGalleryTurnExecution(t, ctx, db, mbid)
				if err := repo.InitializeReleaseArtworkGallery(ctx, mbid, ordinaryExecution, listing); err != nil {
					t.Fatal(err)
				}
			}
			provider := NewProviderArtwork(repo, client, nil)
			selectionChanged := false
			provider.store = artworkGallerySelectionStore{LibraryRepository: repo, afterSelection: func(ctx context.Context) error {
				if selectionChanged {
					return nil
				}
				selectionChanged = true
				switch change {
				case "removed":
					return repo.SaveCoverArtArchiveGalleryCandidates(ctx, mbid, []persistence.CoverArtArchiveImage{{ID: "200"}})
				case "cached by ordinary turn":
					// The separate ordinary turn can acquire the same exact image
					// while the batch is between selection and dispatch.
					ordinary := NewProviderArtwork(repo, client, nil)
					err := ordinary.EnsureEditionGalleryTurn(ctx, mbid, EditionArtworkFrontAttempts{}, ordinaryExecution)
					_ = requireArtworkGalleryContinuation(t, err)
					return nil
				default:
					_, err := db.ExecContext(ctx, `UPDATE cover_art_original_request_budget SET epoch=epoch+1
						WHERE release_mbid=? AND original_id='100'`, edition)
					return err
				}
			}}
			continuation := requireArtworkGalleryContinuation(t, provider.EnsureEditionGalleryRetryTurn(ctx, mbid, execution))
			var wantPaths []string
			if change == "cached by ordinary turn" {
				wantPaths = append(wantPaths, "/release/"+mbid+"/100")
				// A direct (unproven) numbered response can supply cached
				// bytes without recording canonical success in the ledger.
				assertArtworkOriginalRequestBudget(t, ctx, db, edition, "100", 1, "pending")
				image, err := repo.ReadCoverArtArchiveImage(ctx, mbid, "100")
				if err != nil || !image.Cached {
					t.Fatalf("ordinary turn did not cache the selected target: %v", err)
				}
			} else {
				assertArtworkOriginalRequestBudget(t, ctx, db, edition, "100", 0, "pending")
			}
			if !slices.Equal(paths, wantPaths) || !selectionChanged || continuation.WakeAfter > 0 {
				t.Fatalf("changed target was not skipped immediately: paths=%v changed=%v continuation=%+v", paths, selectionChanged, continuation)
			}
			execution = nextArtworkGalleryTurnExecution(t, ctx, db, execution)
			if err := provider.EnsureEditionGalleryRetryTurn(ctx, mbid, execution); err != nil {
				t.Fatalf("next due target did not complete: %v", err)
			}
			wantPaths = append(wantPaths, "/release/"+mbid+"/200")
			if !slices.Equal(paths, wantPaths) {
				t.Fatalf("provider paths=%v, want %v", paths, wantPaths)
			}
			state, err := repo.ReadCoverArtArchiveRelease(ctx, mbid)
			if complete := state.GalleryStatus == persistence.CoverArtArchiveGalleryComplete; err != nil || complete != (change != "superseded") {
				t.Fatalf("gallery completion must use the current listing: status=%q, error=%v", state.GalleryStatus, err)
			}
		})
	}
}

type artworkGallerySelectionStore struct {
	*persistence.LibraryRepository
	afterSelection func(context.Context) error
}

func (store artworkGallerySelectionStore) ReadReleaseArtworkTurn(
	ctx context.Context,
	mbid string,
	execution persistence.ReleaseArtworkExecution,
) (persistence.ReleaseArtworkTurn, error) {
	turn, err := store.LibraryRepository.ReadReleaseArtworkTurn(ctx, mbid, execution)
	if err != nil || turn.Image == nil {
		return turn, err
	}
	return turn, store.afterSelection(ctx)
}

func requireArtworkGalleryContinuation(t *testing.T, err error) EditionArtworkGalleryContinuation {
	t.Helper()
	continuation, ok := errors.AsType[EditionArtworkGalleryContinuation](err)
	if !ok {
		t.Fatalf("gallery turn = %v, want typed continuation", err)
	}
	return continuation
}

func seedArtworkGalleryTurnExecution(t *testing.T, ctx context.Context, db *bun.DB, mbid string) persistence.ReleaseArtworkExecution {
	t.Helper()
	var execution persistence.ReleaseArtworkExecution
	err := db.NewRaw(`INSERT INTO river_job(kind, args, queue, state, attempt, attempted_at)
		VALUES (?, jsonb_build_object('release_mbid', ?::text), ?, 'running', 1, clock_timestamp())
		RETURNING id, attempted_at`, (LibraryEditionArtworkArgs{}).Kind(), mbid, LibraryReleaseCoversQueue).
		Scan(ctx, &execution.JobID, &execution.AttemptedAt)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.NewRaw(`INSERT INTO library_artwork_delivery(river_job_id, job_kind, job_args, priority)
		SELECT id, kind, args, priority FROM river_job WHERE id=?`, execution.JobID).Exec(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return execution
}

func nextArtworkGalleryTurnExecution(t *testing.T, ctx context.Context, db *bun.DB, execution persistence.ReleaseArtworkExecution) persistence.ReleaseArtworkExecution {
	t.Helper()
	if err := db.NewRaw(`UPDATE river_job SET attempted_at=attempted_at+interval '1 microsecond'
		WHERE id=? RETURNING attempted_at`, execution.JobID).Scan(ctx, &execution.AttemptedAt); err != nil {
		t.Fatal(err)
	}
	return execution
}

func forceArtworkGalleryRetryDue(t *testing.T, ctx context.Context, db *bun.DB, edition uuid.UUID, id string) {
	t.Helper()
	if _, err := db.NewRaw(`UPDATE cover_art_original_request_budget SET retry_at=clock_timestamp() - interval '1 second'
		WHERE release_mbid=? AND original_id=? AND retry_at IS NOT NULL`, edition, id).Exec(ctx); err != nil {
		t.Fatal(err)
	}
}

func forceArtworkGalleryWakeDue(t *testing.T, ctx context.Context, db *bun.DB, execution persistence.ReleaseArtworkExecution) {
	t.Helper()
	if _, err := db.NewRaw(`UPDATE library_artwork_delivery SET next_wake_at=clock_timestamp() - interval '1 second'
		WHERE river_job_id=? AND next_wake_at IS NOT NULL`, execution.JobID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
}
