package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

const galleryTestMBID = "f484f5e1-4d15-4930-a111-49943b39ce11"

type releaseCoverGalleryRepositoryFixture struct {
	snapshot persistence.ReleaseArtworkGallery
	readErr  error
	retryErr error
	readID   uuid.UUID
	retryID  uuid.UUID
	mbid     string
	targets  []persistence.ReleaseArtworkRetryTarget
}

func (fixture *releaseCoverGalleryRepositoryFixture) ReadReleaseArtworkGallery(_ context.Context, id uuid.UUID) (persistence.ReleaseArtworkGallery, error) {
	fixture.readID = id
	return fixture.snapshot, fixture.readErr
}

func (fixture *releaseCoverGalleryRepositoryFixture) RetryReleaseArtworkGallery(
	_ context.Context, _ persistence.RiverInserter, id uuid.UUID, mbid string, targets []persistence.ReleaseArtworkRetryTarget,
) ([]persistence.ReleaseArtworkRetryTarget, error) {
	fixture.retryID, fixture.mbid, fixture.targets = id, mbid, targets
	accepted := []persistence.ReleaseArtworkRetryTarget{}
	for _, target := range targets {
		if target.ImageID == "1" && target.Epoch == 9007199254740993 {
			accepted = append(accepted, persistence.ReleaseArtworkRetryTarget{ImageID: "1", Epoch: target.Epoch + 1})
		}
	}
	return accepted, fixture.retryErr
}

func TestLibraryReleaseCoverGalleryHTTP(t *testing.T) {
	id := uuid.New()
	path := "/library/releases/" + id.String() + "/cover/gallery"
	for _, tt := range []struct {
		name     string
		preset   persistence.ReleaseArtworkGallery
		err      error
		wantCode int
		wantBody string
	}{
		{
			name: "unbound", preset: persistence.ReleaseArtworkGallery{State: "unlisted"}, wantCode: http.StatusOK,
			wantBody: `{"status":"unlisted","items":[]}`,
		},
		{
			name:   "unlisted is not empty",
			preset: persistence.ReleaseArtworkGallery{ReleaseMBID: galleryTestMBID, State: "unlisted"}, wantCode: http.StatusOK,
			wantBody: `{"status":"unlisted","release_mbid":"` + galleryTestMBID + `","items":[]}`,
		},
		{
			name:   "authoritatively empty",
			preset: persistence.ReleaseArtworkGallery{ReleaseMBID: galleryTestMBID, State: "empty"}, wantCode: http.StatusOK,
			wantBody: `{"status":"empty","release_mbid":"` + galleryTestMBID + `","items":[]}`,
		},
		{
			name: "pending and exhausted bytes",
			preset: persistence.ReleaseArtworkGallery{ReleaseMBID: galleryTestMBID, State: "partial", CanRetry: true, Images: []persistence.ReleaseArtworkGalleryImage{
				{ImageID: "1", State: "exhausted", SavedBytes: 32, TotalBytes: new(int64(100)), Reason: new("request_limit"), ExhaustedEpoch: new(int64(9007199254740993)), RequestCount: 30,
					LastFailure: &persistence.CoverArtOriginalFailure{Reason: "http_deadline", Stage: "processing_response", HTTPStatus: new(206), DurationMS: new(413), DurationBasis: "response_body"}},
				{ImageID: "2", State: "pending", Reason: new("unexpected upstream detail"),
					LastFailure: &persistence.CoverArtOriginalFailure{Reason: "unexpected upstream detail", HTTPStatus: new(307)}},
			}},
			wantCode: http.StatusOK,
			wantBody: `{"status":"partial","release_mbid":"` + galleryTestMBID + `","items":[` +
				`{"image_id":"1","status":"exhausted","saved_bytes":32,"total_bytes":100,"reason":"request_limit","exhausted_epoch":"9007199254740993",` +
				`"request_count":30,"max_requests":30,"last_failure":{"reason":"http_deadline","stage":"processing_response","http_status":206,"duration_ms":413,"duration_basis":"response_body"}},` +
				`{"image_id":"2","status":"pending","saved_bytes":0,"request_count":0,"max_requests":30}]}`,
		},
		{name: "missing", err: persistence.ErrLibraryReleaseNotFound, wantCode: http.StatusNotFound},
		{name: "read failure", err: errors.New("unexpected upstream detail"), wantCode: http.StatusInternalServerError},
	} {
		t.Run(tt.name, func(t *testing.T) {
			repo := &releaseCoverGalleryRepositoryFixture{snapshot: tt.preset, readErr: tt.err}
			handler := HandlerWithDependencies(Dependencies{LibraryReleaseCoverGallery: service.NewReleaseCoverGallery(repo, nil)})
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
			if w.Code != tt.wantCode {
				t.Fatalf("GET = %d, want %d: %s", w.Code, tt.wantCode, w.Body)
			}
			if repo.readID != id || repo.retryID != uuid.Nil {
				t.Fatalf("GET called read for %s and retry for %s", repo.readID, repo.retryID)
			}
			if w.Code == http.StatusOK {
				if got := w.Header().Get("Cache-Control"); got != "no-store" {
					t.Fatalf("GET with Cache-Control %q, want no-store", got)
				}
				assertGalleryJSON(t, w.Body.String(), tt.wantBody)
			}
			if strings.Contains(w.Body.String(), "unexpected upstream detail") {
				t.Fatalf("GET leaked internal reason: %s", w.Body)
			}
		})
	}
}

func TestLibraryReleaseCoverGalleryRetryHTTP(t *testing.T) {
	id := uuid.New()
	path := "/library/releases/" + id.String() + "/cover/gallery/retry"
	const current = `{"image_id":"1","exhausted_epoch":"9007199254740993"}`
	const stale = `{"image_id":"1","exhausted_epoch":"9007199254740992"}`
	const foreign = `{"image_id":"18446744073709551615","exhausted_epoch":"9007199254740993"}`
	for _, tt := range []struct {
		name        string
		targets     string
		err         error
		wantCode    int
		wantTargets []persistence.ReleaseArtworkRetryTarget
	}{
		{
			name: "deduplicated mixed admission", targets: stale + "," + current + "," + current + "," + foreign,
			wantCode: http.StatusAccepted, wantTargets: []persistence.ReleaseArtworkRetryTarget{
				{ImageID: "1", Epoch: 9007199254740992}, {ImageID: "1", Epoch: 9007199254740993},
				{ImageID: "18446744073709551615", Epoch: 9007199254740993},
			},
		},
		{
			name: "foreign is ignored", targets: foreign, wantCode: http.StatusNoContent,
			wantTargets: []persistence.ReleaseArtworkRetryTarget{{ImageID: "18446744073709551615", Epoch: 9007199254740993}},
		},
		{
			name: "maximum batch", targets: strings.Repeat(foreign+",", 499) + foreign, wantCode: http.StatusNoContent,
			wantTargets: []persistence.ReleaseArtworkRetryTarget{{ImageID: "18446744073709551615", Epoch: 9007199254740993}},
		},
		{
			name: "stale is ignored", targets: stale, wantCode: http.StatusNoContent,
			wantTargets: []persistence.ReleaseArtworkRetryTarget{{ImageID: "1", Epoch: 9007199254740992}},
		},
		{
			name: "missing release", targets: current, err: persistence.ErrLibraryReleaseNotFound, wantCode: http.StatusNotFound,
			wantTargets: []persistence.ReleaseArtworkRetryTarget{{ImageID: "1", Epoch: 9007199254740993}},
		},
		{
			name: "changed binding", targets: current, err: persistence.ErrReleaseArtworkGalleryConflict, wantCode: http.StatusConflict,
			wantTargets: []persistence.ReleaseArtworkRetryTarget{{ImageID: "1", Epoch: 9007199254740993}},
		},
		{name: "no targets", wantCode: http.StatusUnprocessableEntity},
		{name: "oversized batch", targets: strings.Repeat(current+",", 500) + current, wantCode: http.StatusUnprocessableEntity},
		{name: "invalid image id", targets: `{"image_id":"012","exhausted_epoch":"1"}`, wantCode: http.StatusUnprocessableEntity},
		{name: "overflow image id", targets: `{"image_id":"18446744073709551616","exhausted_epoch":"1"}`, wantCode: http.StatusBadRequest},
		{name: "overflow epoch", targets: `{"image_id":"1","exhausted_epoch":"9223372036854775808"}`, wantCode: http.StatusBadRequest},
		{name: "numeric epoch", targets: `{"image_id":"1","exhausted_epoch":9007199254740993}`, wantCode: http.StatusUnprocessableEntity},
	} {
		t.Run(tt.name, func(t *testing.T) {
			repo := &releaseCoverGalleryRepositoryFixture{retryErr: tt.err}
			handler := HandlerWithDependencies(Dependencies{LibraryReleaseCoverGallery: service.NewReleaseCoverGallery(repo, nil)})
			payload := `{"expected_release_mbid":` + strconv.Quote(galleryTestMBID) + `,"targets":[` + tt.targets + `]}`
			request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(payload))
			request.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, request)
			if w.Code != tt.wantCode {
				t.Fatalf("POST = %d, want %d: %s", w.Code, tt.wantCode, w.Body)
			}
			if !slices.Equal(repo.targets, tt.wantTargets) {
				t.Fatalf("retry targets = %+v, want %+v", repo.targets, tt.wantTargets)
			}
			if repo.readID != uuid.Nil || (tt.wantTargets != nil && (repo.mbid != galleryTestMBID || repo.retryID != id)) {
				t.Fatalf("POST read %s and retried %s with release MBID %s", repo.readID, repo.retryID, repo.mbid)
			}
			switch w.Code {
			case http.StatusNoContent:
				if w.Body.Len() != 0 {
					t.Fatalf("no-content retry includes response body: %s", w.Body)
				}
			case http.StatusAccepted:
				assertGalleryJSON(t, w.Body.String(), `{"accepted_count":1}`)
			}
		})
	}
}

func assertGalleryJSON(t *testing.T, body, expected string) {
	t.Helper()
	var got, want map[string]any
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(expected), &want); err != nil {
		t.Fatal(err)
	}
	delete(got, "$schema")
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("gallery response = %s, want %s", body, expected)
	}
}
