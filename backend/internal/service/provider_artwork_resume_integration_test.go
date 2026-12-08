//go:build integration

package service

import (
	"bytes"
	"context"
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

// TestProviderArtworkResumesInterruptedFrontWithPostgreSQL expires only the
// HTTP client budget, not the job context. The service must still store the
// verified prefix, and a restarted service must continue the exact original.
func TestProviderArtworkResumesInterruptedFrontWithPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	db := testpostgres.OpenMigrated(t)
	repository := persistence.NewLibraryRepository(db)
	mbid := uuid.NewString()
	seedProviderArtworkIntegrationRelease(t, ctx, db, mbid)

	body := providerArtworkResumePNG(t)
	split := len(body) / 2
	if split <= 512 {
		t.Fatalf("resume fixture is too small: %d bytes", len(body))
	}
	transport := newProviderArtworkResumeTransport(t, mbid, `{"images":[{"id":1001,"front":true}]}`, "1001", body, split)
	transport.interrupt = true
	first := NewProviderArtwork(repository, coverart.NewClient(&http.Client{Transport: transport}), nil)
	if err := first.EnsureFront(ctx, mbid); err == nil {
		t.Fatal("interrupted front returned no error")
	}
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
}

func TestProviderArtworkResumesInterruptedGalleryWithPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	db := testpostgres.OpenMigrated(t)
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
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	db := testpostgres.OpenMigrated(t)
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
	t         *testing.T
	mbid      string
	listing   string
	name      string
	body      []byte
	split     int
	interrupt bool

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
	if interrupt {
		response := providerArtworkIntegrationResponse(request, http.StatusOK, "image/png", nil)
		response.ContentLength = int64(len(transport.body))
		response.Header.Set("ETag", `"archive-resume"`)
		response.Body = &providerArtworkInterruptedBody{data: transport.body[:transport.split]}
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
// expired HTTP read would. The service's parent context stays alive, so the
// prefix must be stored instead of discarded with the failed transfer.
type providerArtworkInterruptedBody struct {
	data []byte
}

func (body *providerArtworkInterruptedBody) Read(destination []byte) (int, error) {
	if len(body.data) > 0 {
		count := copy(destination, body.data)
		body.data = body.data[count:]
		return count, nil
	}
	return 0, context.DeadlineExceeded
}

func (body *providerArtworkInterruptedBody) Close() error { return nil }
