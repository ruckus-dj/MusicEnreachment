package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/api"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestRuntimeMusicBrainzSaveIdentityAndStaleCheck(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, password, _ := r.BasicAuth()
		if password == "reject" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"5b11f4ce-a62d-471e-81fc-a69a8278c7da"}`))
	}))
	defer upstream.Close()
	ctx := context.Background()
	store := persistence.NewSettingsRepository(testpostgres.OpenMigrated(t))
	registry := settings.New(store, nil)
	platform, err := registry.InitializePlatform(ctx, settings.Platform{GOOS: "linux", GOARCH: "amd64"})
	if err != nil {
		t.Fatal(err)
	}
	empty := ""
	first, err := registry.SetSetupMusicBrainzConfig(ctx, "self-hosted", upstream.URL, settings.SetupMusicBrainzAuthUpdate{
		ExpectedConfigurationIdentity: &empty, BasicAuth: &settings.MusicBrainzBasicAuthEdit{Username: "user", Password: "old"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Set(ctx, settings.SetupCompletedAtKey, "complete"); err != nil {
		t.Fatal(err)
	}
	handler := api.HandlerWithSetup(service.NewSetup(store, registry, platform, nil, musicbrainz.NewClientWithHTTPClient(upstream.Client())))
	put := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPut, "/settings/musicbrainz", strings.NewReader(`{"basic_auth":{"username":"user","password":"new"},"expected":{"configuration_identity":"`+first+`"}}`))
	request.Header.Set("Content-Type", "application/json")
	handler.ServeHTTP(put, request)
	if put.Code != http.StatusNoContent {
		t.Fatalf("save status %d: %s", put.Code, put.Body.String())
	}
	committed := put.Header().Get("X-MusicBrainz-Configuration-Identity")
	current, err := registry.GetMusicBrainzConfig(ctx)
	if err != nil || committed == "" || committed == first || committed != current.Identity {
		t.Fatalf("invalid committed identity: %q, config=%+v, err=%v", committed, current, err)
	}
	stale := httptest.NewRecorder()
	handler.ServeHTTP(stale, httptest.NewRequest(http.MethodPost, "/settings/musicbrainz/check?configuration_identity="+first, nil))
	if stale.Code != http.StatusConflict || calls.Load() != 0 {
		t.Fatalf("stale check status=%d calls=%d", stale.Code, calls.Load())
	}
	good := httptest.NewRecorder()
	handler.ServeHTTP(good, httptest.NewRequest(http.MethodPost, "/settings/musicbrainz/check?configuration_identity="+committed, nil))
	if good.Code != http.StatusOK || calls.Load() != 1 || !strings.Contains(good.Body.String(), `"success":true`) {
		t.Fatalf("current check status=%d calls=%d body=%s", good.Code, calls.Load(), good.Body.String())
	}
	rejectedSave := httptest.NewRecorder()
	request = httptest.NewRequest(http.MethodPut, "/settings/musicbrainz", strings.NewReader(`{"basic_auth":{"username":"user","password":"reject"},"expected":{"configuration_identity":"`+committed+`"}}`))
	request.Header.Set("Content-Type", "application/json")
	handler.ServeHTTP(rejectedSave, request)
	rejectedID := rejectedSave.Header().Get("X-MusicBrainz-Configuration-Identity")
	if rejectedSave.Code != http.StatusNoContent || rejectedID == "" || rejectedID == committed {
		t.Fatalf("second save status=%d identity=%q", rejectedSave.Code, rejectedID)
	}
	staleAgain := httptest.NewRecorder()
	handler.ServeHTTP(staleAgain, httptest.NewRequest(http.MethodPost, "/settings/musicbrainz/check?configuration_identity="+committed, nil))
	if staleAgain.Code != http.StatusConflict || calls.Load() != 1 {
		t.Fatalf("previous committed revision status=%d calls=%d", staleAgain.Code, calls.Load())
	}
	emptyIdentity := httptest.NewRecorder()
	handler.ServeHTTP(emptyIdentity, httptest.NewRequest(http.MethodPost, "/settings/musicbrainz/check?configuration_identity=", nil))
	if emptyIdentity.Code != http.StatusConflict || calls.Load() != 1 {
		t.Fatalf("empty revision status=%d calls=%d", emptyIdentity.Code, calls.Load())
	}
	rejected := httptest.NewRecorder()
	handler.ServeHTTP(rejected, httptest.NewRequest(http.MethodPost, "/settings/musicbrainz/check?configuration_identity="+rejectedID, nil))
	if rejected.Code != http.StatusOK || !strings.Contains(rejected.Body.String(), "MusicBrainz authentication failed") || strings.Contains(rejected.Body.String(), "reject\"") {
		t.Fatalf("rejected check status=%d body=%s", rejected.Code, rejected.Body.String())
	}
}
