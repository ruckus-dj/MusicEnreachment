//go:build integration

package service

import (
	"fmt"
	"image/color"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/coverart"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestProviderArtworkGalleryPersistsExactHTTPFailure(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	repo := persistence.NewLibraryRepository(db)
	edition := uuid.New()
	mbid := edition.String()
	local := seedProviderArtworkIntegrationRelease(t, ctx, db, mbid)
	const originalID = "100"
	const secret = "gallery-archive-private-token"
	png := providerArtworkPNG(t, color.RGBA{R: 80, A: 255})
	etag := `"` + secret + `"`
	if err := repo.SaveCoverArtArchiveGalleryCandidates(ctx, mbid, []persistence.CoverArtArchiveImage{{ID: originalID}}); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveCoverArtArchiveResume(ctx, mbid, persistence.CoverArtArchiveResume{
		ImageID: originalID, MIME: "image/png", ETag: etag, TotalSizeBytes: int64(len(png)), Data: png[:24],
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO cover_art_original_request_budget(release_mbid, original_id, request_count)
		VALUES (?, ?, 27)`, edition, originalID).Exec(ctx); err != nil {
		t.Fatal(err)
	}

	var exchanges atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/download/") {
			w.Header().Set("X-Private", secret)
			http.Redirect(w, r, "https://archive.org/download/mbid-"+mbid+"/mbid-"+mbid+"-"+originalID+".png", http.StatusTemporaryRedirect)
			return
		}
		switch exchanges.Add(1) {
		case 1:
			http.Error(w, secret, http.StatusServiceUnavailable)
		case 2:
			// Disconnect after dispatch without sending final headers.
			panic(http.ErrAbortHandler)
		case 3:
			if r.Header.Get("Range") != "bytes=24-" || r.Header.Get("If-Range") != etag {
				t.Error("did not receive the exact range witness")
				http.Error(w, secret, http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("ETag", etag)
			w.Header().Set("Content-Length", strconv.Itoa(len(png)-24))
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 24-%d/%d", len(png)-1, len(png)))
			w.WriteHeader(http.StatusPartialContent)
			if _, err := w.Write(png[24:30]); err != nil {
				t.Error(err)
				return
			}
			if err := http.NewResponseController(w).Flush(); err != nil {
				t.Error(err)
				return
			}
			<-r.Context().Done()
		default:
			t.Error("dispatched an exhausted original")
			http.Error(w, secret, http.StatusBadRequest)
		}
	}))
	defer server.Close()
	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	socket := &http.Transport{DisableKeepAlives: true}
	defer socket.CloseIdleConnections()
	transport := claimedArtworkRoundTripper(func(req *http.Request) (*http.Response, error) {
		request := req.Clone(req.Context())
		request.URL.Scheme, request.URL.Host = target.Scheme, target.Host
		return socket.RoundTrip(request)
	})
	artwork := NewProviderArtwork(repo, coverart.NewClient(&http.Client{Transport: transport, Timeout: 2 * time.Second}), nil)
	gallery := NewReleaseCoverGallery(repo, nil)
	policy := galleryTurnDownloadPolicy{options: artwork.artworkOptions(mbid)}
	run := func() ReleaseCoverGalleryItem {
		t.Helper()
		forceArtworkGalleryRetryDue(t, ctx, db, edition, originalID)
		if err := artwork.downloadGalleryTurnOriginal(ctx, mbid, originalID, policy); err != nil {
			t.Fatalf("download gallery turn: %v", err)
		}
		snapshot, err := gallery.Read(ctx, local)
		if err != nil || len(snapshot.Items) != 1 {
			t.Fatalf("gallery = %+v, %v", snapshot, err)
		}
		return snapshot.Items[0]
	}
	for _, want := range []struct {
		reason, stage, basis string
		status, count, saved int
	}{
		{"http_status", "http_request", "http_exchange", 503, 28, 24},
		{"network_error", "http_request", "http_exchange", 0, 29, 24},
		{"http_deadline", "processing_response", "response_body", 206, 30, 30},
	} {
		got := run()
		failure := got.LastFailure
		if got.RequestCount != want.count || got.MaxRequests != 30 || got.SavedBytes != int64(want.saved) ||
			failure == nil || failure.Reason != want.reason || failure.Stage != want.stage ||
			failure.DurationMS == nil || failure.DurationBasis != want.basis ||
			(want.status == 0 && failure.HTTPStatus != nil) ||
			(want.status != 0 && (failure.HTTPStatus == nil || *failure.HTTPStatus != want.status)) {
			t.Fatalf("gallery item = %+v failure=%+v, want %+v", got, failure, want)
		}
	}
	stopped := run()
	if stopped.Status != "exhausted" || stopped.Reason != "request_limit" || stopped.ExhaustedEpoch != "1" || exchanges.Load() != 3 {
		t.Fatalf("stopped item = %+v after %d wire requests", stopped, exchanges.Load())
	}
	var stored string
	if err := db.NewRaw(`SELECT concat_ws(' ', last_failure_reason, last_failure_stage, last_failure_http_status,
		last_failure_duration_ms, last_failure_duration_basis) FROM cover_art_original_request_budget WHERE release_mbid=?`, edition).
		Scan(ctx, &stored); err != nil || strings.Contains(stored, secret) {
		t.Fatalf("unsafe persisted observation %q: %v", stored, err)
	}
}
