//go:build integration

package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/coverart"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

// TestProviderArtworkResumesInterruptedFrontWithPostgreSQL cancels the job
// after verified bytes arrive. A restarted worker must continue the exact
// original using the prefix atomically settled during cancellation.
func TestProviderArtworkResumesInterruptedFrontWithPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	repository := persistence.NewLibraryRepository(testpostgres.CheckOptimisticSQL(t, db))
	release := uuid.New()
	mbid := release.String()
	seedProviderArtworkIntegrationRelease(t, ctx, db, mbid)

	body := providerArtworkResumePNG(t)
	split := len(body) / 2
	if split <= 512 {
		t.Fatalf("resume fixture is too small: %d bytes", len(body))
	}
	transport := newProviderArtworkResumeTransport(t, mbid, `{"images":[{"id":1001,"front":true}]}`, "1001", body, split)
	transport.interrupt = true
	jobCtx, cancelJob := context.WithCancel(ctx)
	defer cancelJob()
	transport.onInterrupt = cancelJob
	first := NewProviderArtwork(repository, coverart.NewClient(&http.Client{Transport: transport}), nil)
	if err := first.EnsureFront(jobCtx, mbid); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted front returned %v, want cancellation", err)
	}
	assertArtworkOriginalRequestBudget(t, ctx, db, release, "1001", 1, "pending")
	front, err := repository.ReadCoverArtArchiveFront(ctx, mbid)
	if err != nil || front.Checked || front.Found {
		t.Fatalf("front after interruption = %#v, %v", front, err)
	}
	resume, found, err := repository.ReadCoverArtArchiveResume(ctx, mbid, "1001", "image/png")
	if err != nil || !found || !bytes.Equal(resume.Data, body[:split]) ||
		resume.ETag != `"archive-resume"` || resume.TotalSizeBytes != int64(len(body)) {
		t.Fatalf("stored resume = %#v, found=%v, %v", resume, found, err)
	}

	transport.interrupt = false
	restarted := NewProviderArtwork(repository, coverart.NewClient(&http.Client{Transport: transport}), nil)
	if err := restarted.EnsureFront(ctx, mbid); err != nil {
		t.Fatalf("resume front after service restart: %v", err)
	}
	front, err = repository.ReadCoverArtArchiveFront(ctx, mbid)
	if err != nil || !front.Found || !bytes.Equal(front.Data, body) {
		t.Fatalf("resumed front = %#v, %v", front, err)
	}
	if _, found, err := repository.ReadCoverArtArchiveResume(ctx, mbid, "1001", "image/png"); err != nil || found {
		t.Fatalf("resume after completion found=%v, %v", found, err)
	}
	transport.assertResumedRequest(t, split, `"archive-resume"`)
	assertArtworkOriginalRequestBudget(t, ctx, db, release, "1001", 2, "succeeded")
}

func TestProviderArtworkRefusesFullFallbackAfterFifthMissWithPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	repository := persistence.NewLibraryRepository(db)
	release := uuid.New()
	mbid := release.String()
	seedProviderArtworkIntegrationRelease(t, ctx, db, mbid)

	const id = "1001"
	body := providerArtworkResumePNG(t)
	split := len(body) / 2
	transport := newProviderArtworkResumeTransport(t, mbid, `{"images":[{"id":1001,"front":true}]}`, id, body, split)
	transport.interrupt = true
	run := func() error {
		provider := NewProviderArtwork(repository, coverart.NewClient(&http.Client{Transport: transport}), nil)
		return provider.EnsureFront(ctx, mbid)
	}
	assertMisses := func(count, misses int, state, reason string) {
		t.Helper()
		assertArtworkOriginalRequestBudget(t, ctx, db, release, id, count, state)
		var actualMisses int
		var actualReason string
		err := db.NewRaw(`SELECT no_progress_streak, COALESCE(reason, '')
			FROM cover_art_original_request_budget WHERE release_mbid=? AND original_id=?`,
			release, id).Scan(ctx, &actualMisses, &actualReason)
		if err != nil || actualMisses != misses || actualReason != reason {
			t.Fatalf("miss streak/reason = %d/%q, %v; want %d/%q", actualMisses, actualReason, err, misses, reason)
		}
	}
	if err := run(); err == nil {
		t.Fatal("interrupted initial transfer succeeded")
	}
	// The first prefix establishes a baseline. Persisting a longer prefix
	// of that representation resets the miss streak.
	assertMisses(1, 1, "pending", "")
	split += (len(body) - split) / 2
	transport.split = split
	if err := run(); err == nil {
		t.Fatal("interrupted transfer with progress succeeded")
	}
	assertMisses(2, 0, "pending", "")
	for miss := 1; miss <= 4; miss++ {
		// The provider ignores Range and returns the same interrupted 200.
		// Its prefix is still usable, but does not advance the high-water mark.
		if err := run(); err == nil {
			t.Fatalf("no-progress transfer %d succeeded", miss)
		}
		assertMisses(miss+2, miss, "pending", "")
	}
	prefix, found, err := repository.ReadCoverArtArchiveResume(ctx, mbid, id, "image/png")
	if err != nil || !found || !bytes.Equal(prefix.Data, body[:split]) {
		t.Fatalf("no-op lost prefix: found=%v, bytes=%d, %v", found, len(prefix.Data), err)
	}
	transport.interrupt = false
	transport.rejectRange = true
	if err := run(); !errors.Is(err, persistence.ErrCoverArtOriginalRequestExhausted) {
		t.Fatalf("rejected Range returned %v, want denied fifth-miss fallback", err)
	}
	assertMisses(7, 5, "exhausted", "no_progress_limit")
	if transport.archive != 7 || transport.ranges[6] != fmt.Sprintf("bytes=%d-", split) {
		t.Fatalf("archive requests=%d, Range headers=%v; fallback must not dispatch", transport.archive, transport.ranges)
	}
}

func TestProviderArtworkResumesInterruptedGalleryWithPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	repository := persistence.NewLibraryRepository(db)
	mbid := uuid.NewString()
	seedProviderArtworkIntegrationRelease(t, ctx, db, mbid)

	body := providerArtworkResumePNG(t)
	split := len(body) / 2
	transport := newProviderArtworkResumeTransport(t, mbid, `{"images":[{"id":2002}]}`, "2002", body, split)
	transport.interrupt = true
	first := NewProviderArtwork(repository, coverart.NewClient(&http.Client{Transport: transport}), nil)
	if err := first.EnsureGallery(ctx, mbid); err == nil {
		t.Fatal("interrupted gallery returned no error")
	}
	state, err := repository.ReadCoverArtArchiveRelease(ctx, mbid)
	if err != nil || state.GalleryStatus == persistence.CoverArtArchiveGalleryComplete {
		t.Fatalf("gallery after interruption = %#v, %v", state, err)
	}
	if resume, found, err := repository.ReadCoverArtArchiveResume(ctx, mbid, "2002", "image/png"); err != nil || !found || !bytes.Equal(resume.Data, body[:split]) {
		t.Fatalf("gallery resume found=%v, %#v, %v", found, resume, err)
	}

	transport.interrupt = false
	restarted := NewProviderArtwork(repository, coverart.NewClient(&http.Client{Transport: transport}), nil)
	if err := restarted.EnsureGallery(ctx, mbid); err != nil {
		t.Fatalf("resume gallery after service restart: %v", err)
	}
	state, err = repository.ReadCoverArtArchiveRelease(ctx, mbid)
	if err != nil || state.GalleryStatus != persistence.CoverArtArchiveGalleryComplete {
		t.Fatalf("resumed gallery = %#v, %v", state, err)
	}
	image, err := repository.ReadCoverArtArchiveImage(ctx, mbid, "2002")
	if err != nil || !image.Cached || !bytes.Equal(image.Data, body) {
		t.Fatalf("resumed gallery image = %#v, %v", image, err)
	}
	if _, found, err := repository.ReadCoverArtArchiveResume(ctx, mbid, "2002", "image/png"); err != nil || found {
		t.Fatalf("gallery resume after completion found=%v, %v", found, err)
	}
	transport.assertResumedRequest(t, split, `"archive-resume"`)
}

func TestProviderArtworkGalleryResumesInterruptedFrontAndNextFrontReusesIt(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	repository := persistence.NewLibraryRepository(db)
	mbid := uuid.NewString()
	seedProviderArtworkIntegrationRelease(t, ctx, db, mbid)

	body := providerArtworkResumePNG(t)
	split := len(body) / 2
	transport := newProviderArtworkResumeTransport(t, mbid, `{"images":[{"id":1001,"front":true}]}`, "1001", body, split)
	transport.interrupt = true
	provider := NewProviderArtwork(repository, coverart.NewClient(&http.Client{Transport: transport}), nil)
	if err := provider.EnsureFront(ctx, mbid); err == nil {
		t.Fatal("interrupted front returned no error")
	}

	transport.interrupt = false
	if err := provider.EnsureGallery(ctx, mbid); err != nil {
		t.Fatalf("resume front original via gallery: %v", err)
	}
	if err := provider.EnsureFront(ctx, mbid); err != nil {
		t.Fatalf("link front to completed gallery original: %v", err)
	}
	front, err := repository.ReadCoverArtArchiveFront(ctx, mbid)
	if err != nil || !front.Found || !bytes.Equal(front.Data, body) {
		t.Fatalf("front after gallery resumed the original: found=%v, %d bytes, %v", front.Found, len(front.Data), err)
	}
	transport.assertResumedRequest(t, split, `"archive-resume"`)
}

func TestProviderArtworkEditionDeliveryDefersOnlyProvenFrontOriginal(t *testing.T) {
	t.Parallel()
	body := providerArtworkResumePNG(t)
	split := len(body) / 2
	for _, mode := range []string{
		"partial", "complete", "misleading gallery redirect", "lost front proof", "contradicted front MIME", "header timeout",
	} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			db := testpostgres.OpenMigrated(t)
			repository := persistence.NewLibraryRepository(db)
			ctx := t.Context()
			release := uuid.New()
			mbid := release.String()
			seedProviderArtworkIntegrationRelease(t, ctx, db, mbid)

			base := newProviderArtworkResumeTransport(t, mbid, `{"images":[{"id":1001,"front":true},{"id":2002}]}`, "1001", body, split)
			sibling := newProviderArtworkResumeTransport(t, mbid, "", "2002", body, split)
			frontCtx, cancelFront := context.WithCancel(ctx)
			defer cancelFront()
			if mode == "partial" {
				base.onInterrupt = cancelFront
			}
			otherURL := "https://node.archive.org/other.png"
			var frontEndpoint, galleryEndpoint, frontBody, otherBody, siblingBody int
			later := false
			transport := claimedArtworkRoundTripper(func(req *http.Request) (*http.Response, error) {
				switch {
				case req.URL.Path == "/release/"+mbid+"/front":
					frontEndpoint++
				case req.URL.Path == "/release/"+mbid+"/1001":
					galleryEndpoint++
					if mode == "misleading gallery redirect" {
						return providerArtworkIntegrationRedirect(req, otherURL), nil
					}
				case req.URL.Path == "/release/"+mbid+"/2002":
					return providerArtworkIntegrationRedirect(req, sibling.archiveURL()), nil
				case req.URL.String() == sibling.archiveURL():
					siblingBody++
					return providerArtworkIntegrationResponse(req, http.StatusOK, "image/png", body), nil
				case req.URL.String() == base.archiveURL():
					frontBody++
					switch mode {
					case "complete":
						return providerArtworkIntegrationResponse(req, http.StatusOK, "image/png", body), nil
					case "lost front proof":
						if galleryEndpoint == 0 {
							return providerArtworkIntegrationRedirect(req, otherURL), nil
						}
						return providerArtworkIntegrationResponse(req, http.StatusOK, "image/png", body), nil
					case "contradicted front MIME":
						if galleryEndpoint == 0 {
							return providerArtworkIntegrationResponse(req, http.StatusOK, "image/jpeg", body), nil
						}
						return providerArtworkIntegrationResponse(req, http.StatusOK, "image/png", body), nil
					case "header timeout":
						return nil, context.DeadlineExceeded
					}
					base.interrupt = !later
				case req.URL.String() == otherURL:
					otherBody++
					if mode == "lost front proof" {
						response := providerArtworkIntegrationResponse(req, http.StatusOK, "image/png", nil)
						response.ContentLength = int64(len(body))
						response.Body = &providerArtworkInterruptedBody{data: body[:split]}
						return response, nil
					}
					return providerArtworkIntegrationResponse(req, http.StatusOK, "image/png", body), nil
				}
				return base.RoundTrip(req)
			})
			provider := NewProviderArtwork(repository, coverart.NewClient(&http.Client{Transport: transport}), nil)
			attempts, frontErr := provider.EnsureEditionFront(frontCtx, mbid)
			if (frontErr == nil) != (mode == "complete") {
				t.Fatalf("front error = %v", frontErr)
			}
			if mode == "partial" && !errors.Is(frontErr, context.Canceled) {
				t.Fatalf("front phase cancellation was lost: %v", frontErr)
			}
			galleryErr := provider.EnsureEditionGallery(ctx, mbid, attempts)
			state, err := repository.ReadCoverArtArchiveRelease(ctx, mbid)
			if err != nil {
				t.Fatal(err)
			}
			if frontEndpoint != 1 || siblingBody != 1 {
				t.Fatalf("front endpoint requests = %d, sibling bodies = %d", frontEndpoint, siblingBody)
			}
			if mode == "partial" || mode == "header timeout" {
				if !errors.Is(galleryErr, coverart.ErrOriginalDeferred) ||
					state.GalleryStatus == persistence.CoverArtArchiveGalleryComplete || state.GalleryError != nil {
					t.Fatalf("gallery should be pending without an error marker: state=%+v err=%v", state, galleryErr)
				}
				if galleryEndpoint != 1 || frontBody != 1 {
					t.Fatalf("numeric endpoints = %d, original body-capable GETs = %d", galleryEndpoint, frontBody)
				}
				assertArtworkOriginalRequestBudget(t, ctx, db, release, "1001", 1, "pending")
				if mode == "header timeout" {
					return
				}
				later = true
				// A later gallery phase without a front witness may use the saved Range.
				if err := provider.EnsureEditionGallery(ctx, mbid, EditionArtworkFrontAttempts{}); err != nil {
					t.Fatalf("separate delivery failed to resume: %v", err)
				}
				base.assertResumedRequest(t, split, `"archive-resume"`)
				assertArtworkOriginalRequestBudget(t, ctx, db, release, "1001", 2, "succeeded")
				return
			}
			if galleryErr != nil || state.GalleryStatus != persistence.CoverArtArchiveGalleryComplete {
				t.Fatalf("gallery should complete: state=%+v err=%v", state, galleryErr)
			}
			switch mode {
			case "complete":
				if galleryEndpoint != 0 || frontBody != 1 {
					t.Fatalf("completed original revisited: numeric endpoint=%d original=%d", galleryEndpoint, frontBody)
				}
				assertArtworkOriginalRequestBudget(t, ctx, db, release, "1001", 1, "succeeded")
			case "misleading gallery redirect":
				if galleryEndpoint != 1 || otherBody != 1 {
					t.Fatalf("unproven gallery image skipped: numeric endpoint=%d original=%d", galleryEndpoint, otherBody)
				}
			case "lost front proof":
				if galleryEndpoint != 1 || frontBody != 2 || otherBody != 1 {
					t.Fatalf("lost front proof suppressed gallery: numeric endpoint=%d canonical=%d other=%d", galleryEndpoint, frontBody, otherBody)
				}
			case "contradicted front MIME":
				if galleryEndpoint != 1 || frontBody != 2 {
					t.Fatalf("contradicted MIME suppressed gallery: numeric endpoint=%d canonical=%d", galleryEndpoint, frontBody)
				}
			}
		})
	}
}

func providerArtworkResumePNG(t *testing.T) []byte {
	t.Helper()
	source := image.NewRGBA(image.Rect(0, 0, 128, 128))
	var state uint32 = 1
	for y := range 128 {
		for x := range 128 {
			state = state*1664525 + 1013904223
			source.Set(x, y, color.RGBA{R: uint8(state), G: uint8(state >> 8), B: uint8(state >> 16), A: 255})
		}
	}
	var output bytes.Buffer
	if err := png.Encode(&output, source); err != nil {
		t.Fatalf("encode resume PNG: %v", err)
	}
	return output.Bytes()
}

type providerArtworkResumeTransport struct {
	t           *testing.T
	mbid        string
	listing     string
	name        string
	body        []byte
	split       int
	interrupt   bool
	rejectRange bool
	onInterrupt func()

	mu       sync.Mutex
	archive  int
	ranges   []string
	ifRanges []string
	requests []string
}

func newProviderArtworkResumeTransport(t *testing.T, mbid, listing, name string, body []byte, split int) *providerArtworkResumeTransport {
	t.Helper()
	if split <= 512 || split >= len(body) {
		t.Fatalf("invalid resume split %d for %d bytes", split, len(body))
	}
	return &providerArtworkResumeTransport{
		t: t, mbid: mbid, listing: listing, name: name, body: body, split: split,
	}
}

func (transport *providerArtworkResumeTransport) archiveURL() string {
	return "https://archive.org/download/mbid-" + transport.mbid + "/mbid-" + transport.mbid + "-" + transport.name + ".png"
}

func (transport *providerArtworkResumeTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	transport.mu.Lock()
	transport.requests = append(transport.requests, request.URL.String())
	transport.mu.Unlock()
	switch {
	case request.URL.Scheme == "https" && request.URL.Host == "coverartarchive.org" && request.URL.Path == "/release/"+transport.mbid:
		return providerArtworkIntegrationResponse(request, http.StatusOK, "application/json", []byte(transport.listing)), nil
	case request.URL.Scheme == "https" && request.URL.Host == "coverartarchive.org" &&
		(request.URL.Path == "/release/"+transport.mbid+"/front" || request.URL.Path == "/release/"+transport.mbid+"/"+transport.name):
		return providerArtworkIntegrationRedirect(request, transport.archiveURL()), nil
	case request.URL.Scheme == "https" && request.URL.Host == "archive.org" && request.URL.String() == transport.archiveURL():
		return transport.archiveResponse(request)
	}
	transport.t.Errorf("unexpected provider artwork resume request: %s", request.URL)
	return providerArtworkIntegrationResponse(request, http.StatusBadGateway, "text/plain", []byte("unexpected request")), nil
}

func (transport *providerArtworkResumeTransport) archiveResponse(request *http.Request) (*http.Response, error) {
	transport.mu.Lock()
	transport.archive++
	interrupt := transport.interrupt
	transport.ranges = append(transport.ranges, request.Header.Get("Range"))
	transport.ifRanges = append(transport.ifRanges, request.Header.Get("If-Range"))
	transport.mu.Unlock()
	if transport.rejectRange {
		if request.Header.Get("Range") == "" {
			return providerArtworkIntegrationResponse(request, http.StatusOK, "image/png", transport.body), nil
		}
		return providerArtworkIntegrationResponse(request, http.StatusRequestedRangeNotSatisfiable, "text/plain", nil), nil
	}
	if interrupt {
		response := providerArtworkIntegrationResponse(request, http.StatusOK, "image/png", nil)
		response.ContentLength = int64(len(transport.body))
		response.Header.Set("ETag", `"archive-resume"`)
		response.Body = &providerArtworkInterruptedBody{data: transport.body[:transport.split], onInterrupt: transport.onInterrupt}
		return response, nil
	}
	remainder := transport.body[transport.split:]
	response := providerArtworkIntegrationResponse(request, http.StatusPartialContent, "image/png", remainder)
	response.ContentLength = int64(len(remainder))
	response.Header.Set("ETag", `"archive-resume"`)
	response.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", transport.split, len(transport.body)-1, len(transport.body)))
	return response, nil
}

func (transport *providerArtworkResumeTransport) assertResumedRequest(t *testing.T, split int, etag string) {
	t.Helper()
	transport.mu.Lock()
	defer transport.mu.Unlock()
	if transport.archive != 2 || len(transport.ranges) != 2 {
		t.Fatalf("archive requests = %d, ranges = %#v", transport.archive, transport.ranges)
	}
	if transport.ranges[0] != "" || transport.ranges[1] != fmt.Sprintf("bytes=%d-", split) {
		t.Fatalf("archive Range headers = %#v, want resumed bytes=%d-", transport.ranges, split)
	}
	if transport.ifRanges[1] != etag {
		t.Fatalf("archive If-Range = %q, want %q", transport.ifRanges[1], etag)
	}
}

// providerArtworkInterruptedBody returns the verified prefix, then fails as an
// expired HTTP read would, optionally cancelling the job as well.
type providerArtworkInterruptedBody struct {
	data        []byte
	onInterrupt func()
}

func (body *providerArtworkInterruptedBody) Read(destination []byte) (int, error) {
	if len(body.data) > 0 {
		count := copy(destination, body.data)
		body.data = body.data[count:]
		return count, nil
	}
	if body.onInterrupt != nil {
		body.onInterrupt()
	}
	return 0, context.DeadlineExceeded
}

func (body *providerArtworkInterruptedBody) Close() error { return nil }
