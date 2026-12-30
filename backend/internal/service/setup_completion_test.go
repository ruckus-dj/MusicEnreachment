package service_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/api"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

const setupCompletionArtistID = "5b11f4ce-a62d-471e-81fc-a69a8278c7da"

func mockCompletionFixture(t *testing.T, endpoint *httptest.Server) (*service.SetupService, *settings.Registry, *mockSettingsStore) {
	t.Helper()
	ctx := t.Context()
	store := newMockStore()
	registry := settings.New(store, nil)
	platform, err := registry.InitializePlatform(ctx, settings.Platform{GOOS: "linux", GOARCH: "amd64"})
	if err != nil {
		t.Fatal(err)
	}
	toolsDirectory, outputDirectory := t.TempDir(), t.TempDir()
	if err := registry.SetToolsDirectory(ctx, toolsDirectory, ""); err != nil {
		t.Fatal(err)
	}
	if err := registry.SetOutputDirectory(ctx, outputDirectory, toolsDirectory); err != nil {
		t.Fatal(err)
	}
	if err := store.Set(ctx, settings.PublicationFormatKey, "mka"); err != nil {
		t.Fatal(err)
	}
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", endpoint.URL); err != nil {
		t.Fatal(err)
	}
	if err := registry.MarkMusicBrainzVerified(ctx); err != nil {
		t.Fatal(err)
	}
	ffmpegID, fpcalcID := uuid.New(), uuid.New()
	_ = store.Set(ctx, settings.ActiveFFmpegInstallationKey, ffmpegID.String())
	_ = store.Set(ctx, settings.ActiveFPCalcInstallationKey, fpcalcID.String())
	installations := testInstallationLookup{items: map[uuid.UUID]*persistence.ToolInstallation{
		ffmpegID: {ID: ffmpegID, PackageKind: "ffmpeg", PlatformGOOS: "linux", PlatformGOARCH: "amd64", State: "ready", VerifiedAt: new(time.Time), ExecutableVerificationOutput: []byte(`{"ffmpeg":"ffmpeg version 8.0","ffprobe":"ffprobe version 8.0"}`)},
		fpcalcID: {ID: fpcalcID, PackageKind: "fpcalc", PlatformGOOS: "linux", PlatformGOARCH: "amd64", State: "ready", VerifiedAt: new(time.Time), ExecutableVerificationOutput: []byte(`{"fpcalc":"fpcalc version 1.6.1"}`)},
	}}
	return service.NewSetup(store, registry, platform, installations, musicbrainz.NewClientWithHTTPClient(endpoint.Client())), registry, store
}

func TestCompleteHTTPRequiresCurrentMusicBrainzResponse(t *testing.T) {
	for _, response := range []struct {
		name, body string
		wantStatus int
	}{
		{"missing response", "", http.StatusConflict},
		{"missing artist", `{}`, http.StatusConflict},
		{"success", `{"id":"` + setupCompletionArtistID + `"}`, http.StatusNoContent},
	} {
		t.Run(response.name, func(t *testing.T) {
			requests := make(chan string, 1)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests <- r.URL.RequestURI()
				if _, err := w.Write([]byte(response.body)); err != nil {
					t.Error(err)
				}
			}))
			defer upstream.Close()
			setup, registry, store := mockCompletionFixture(t, upstream)
			config, err := registry.GetMusicBrainzConfig(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			handler := api.HandlerWithDependencies(api.Dependencies{Setup: setup})
			recorder := httptest.NewRecorder()
			body := `{"configuration_identity":"` + config.Identity + `"}`
			request := httptest.NewRequest(http.MethodPost, "/setup/complete", strings.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			handler.ServeHTTP(recorder, request)
			if recorder.Code != response.wantStatus {
				t.Fatalf("completion status = %d, want %d: %s", recorder.Code, response.wantStatus, recorder.Body)
			}
			select {
			case route := <-requests:
				if route != "/ws/2/artist/"+setupCompletionArtistID+"?fmt=json" {
					t.Fatalf("unexpected connectivity route: %s", route)
				}
			default:
				t.Fatal("completion did not check the current MusicBrainz endpoint")
			}
			_, completed, err := store.Get(t.Context(), settings.SetupCompletedAtKey)
			if err != nil || completed != (response.wantStatus == http.StatusNoContent) {
				t.Fatalf("completion persisted=%v, err=%v", completed, err)
			}
		})
	}
}

func TestCompletePreservesOriginalTimestamp(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, err := w.Write([]byte(`{"id":"` + setupCompletionArtistID + `"}`)); err != nil {
			t.Error(err)
		}
	}))
	defer upstream.Close()
	setup, registry, store := mockCompletionFixture(t, upstream)
	config, err := registry.GetMusicBrainzConfig(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := setup.Complete(t.Context(), config.Identity); err != nil {
		t.Fatal(err)
	}
	first, exists, err := store.Get(t.Context(), settings.SetupCompletedAtKey)
	if err != nil || !exists {
		t.Fatalf("first completion did not write a timestamp: exists=%v, err=%v", exists, err)
	}
	if timestamp, err := time.Parse(time.RFC3339Nano, first); err != nil || timestamp.IsZero() {
		t.Fatalf("invalid first completion timestamp %q: %v", first, err)
	}
	if err := setup.Complete(t.Context(), config.Identity); err != nil {
		t.Fatal(err)
	}
	value, exists, err := store.Get(t.Context(), settings.SetupCompletedAtKey)
	if err != nil || !exists || value != first {
		t.Fatalf("original timestamp %q replaced: value=%q, exists=%v, err=%v", first, value, exists, err)
	}
}
