package api_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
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

// Exercises the real persisted configuration, checker, and runtime provider;
// all network traffic is confined to local TLS fixtures.
func TestSetupMusicBrainzBasicAuthPostgreSQL(t *testing.T) {
	const username, password = "fixture-user-9", "fixture-password-73"
	const artistID = "5b11f4ce-a62d-471e-81fc-a69a8278c7da"
	const genreID = "6a097531-aed4-4c45-8b78-04b4a1f17188"
	var redirects, checks, genres atomic.Int32
	var destinationAuth atomic.Bool
	destination := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirects.Add(1)
		if r.Header.Get("Authorization") != "" {
			destinationAuth.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"genre-count":0,"genre-offset":0,"genres":[]}`))
	}))
	defer destination.Close()
	var redirect, rejectAuth atomic.Bool
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != username || pass != password || rejectAuth.Load() {
			http.Error(w, "fixture refused "+password, http.StatusUnauthorized)
			return
		}
		if redirect.Load() {
			http.Redirect(w, r, destination.URL+"/stolen", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/prefix/ws/2/artist/" + artistID:
			checks.Add(1)
			_, _ = w.Write([]byte(`{"id":"` + artistID + `"}`))
		case "/prefix/ws/2/genre/all":
			genres.Add(1)
			_, _ = w.Write([]byte(`{"genre-count":1,"genre-offset":0,"genres":[{"id":"` + genreID + `","name":"Rock"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	db := testpostgres.OpenMigrated(t)
	store := persistence.NewSettingsRepository(db)
	registry := settings.New(store, nil)
	ctx := context.Background()
	platform, err := registry.InitializePlatform(ctx, settings.Platform{GOOS: "linux", GOARCH: "amd64"})
	if err != nil {
		t.Fatal(err)
	}
	setup := service.NewSetup(store, registry, platform, nil, musicbrainz.NewClientWithHTTPClient(upstream.Client()))
	handler := api.HandlerWithSetup(setup)
	secretValues := []string{username, password, base64.StdEncoding.EncodeToString([]byte(username + ":" + password))}
	request := func(method, path string, value any) (int, map[string]any) {
		t.Helper()
		var body []byte
		if value != nil {
			body, err = json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
		}
		r := httptest.NewRequest(method, path, bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		for _, secret := range secretValues {
			if strings.Contains(w.Body.String(), secret) {
				t.Fatalf("%s %s response exposed credential", method, path)
			}
		}
		var result map[string]any
		if w.Body.Len() > 0 {
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
				t.Fatalf("%s %s: invalid JSON: %v", method, path, err)
			}
		}
		return w.Code, result
	}
	state := func(want bool) string {
		t.Helper()
		status, result := request(http.MethodGet, "/setup", nil)
		if status != http.StatusOK {
			t.Fatalf("GET setup: %d %#v", status, result)
		}
		values, ok := result["settings"].(map[string]any)
		if !ok || values["musicbrainz_basic_auth_configured"] != want {
			t.Fatalf("credential presence: %#v; want %v", values, want)
		}
		if _, ok := values["basic_auth"]; ok {
			t.Fatal("setup returned basic_auth payload")
		}
		identity, _ := result["musicbrainz_configuration_identity"].(string)
		return identity
	}
	identity := state(false)
	status, saved := request(http.MethodPut, "/setup/musicbrainz", map[string]any{
		"mode": "self-hosted", "base_url": upstream.URL + "/prefix",
		"expected_configuration_identity": identity,
		"basic_auth":                      map[string]any{"username": username, "password": password},
	})
	if status != http.StatusOK {
		t.Fatalf("save: %d %#v", status, saved)
	}
	identity, _ = saved["configuration_identity"].(string)
	if identity == "" || state(true) != identity {
		t.Fatal("save identity did not match persisted state")
	}
	status, result := request(http.MethodPost, "/setup/musicbrainz/check", map[string]any{"configuration_identity": identity})
	if status != http.StatusOK || result["success"] != true || checks.Load() != 1 {
		t.Fatalf("authenticated check: %d %#v calls=%d", status, result, checks.Load())
	}
	status, _ = request(http.MethodPost, "/setup/musicbrainz/check", map[string]any{"configuration_identity": "stale-identity"})
	if status != http.StatusConflict || checks.Load() != 1 {
		t.Fatalf("stale identity: status=%d calls=%d", status, checks.Load())
	}
	factory := service.NewProviderFactory(registry, nil, nil, upstream.Client(), nil)
	provider, err := factory.MusicBrainz(ctx)
	if err != nil {
		t.Fatal(err)
	}
	items, err := service.LoadGenreCatalog(ctx, provider)
	if err != nil || len(items) != 1 || items[0].ID != genreID || genres.Load() != 1 {
		t.Fatalf("authorized catalog: %#v, %v, calls=%d", items, err, genres.Load())
	}
	status, result = request(http.MethodPut, "/setup/musicbrainz", map[string]any{
		"mode": "self-hosted", "base_url": upstream.URL + "/prefix",
		"expected_configuration_identity": identity,
		"basic_auth":                      map[string]any{"username": username, "password": ""},
	})
	if status < 400 || state(true) != identity {
		t.Fatalf("invalid update: %d %#v", status, result)
	}
	rejectAuth.Store(true)
	status, result = request(http.MethodPost, "/setup/musicbrainz/check", map[string]any{"configuration_identity": identity})
	if status != http.StatusOK || result["success"] != false || result["error"] != "MusicBrainz authentication failed. Check your credentials." {
		t.Fatalf("authentication rejection wasn't explained safely: %d %#v", status, result)
	}
	rejectAuth.Store(false)
	redirect.Store(true)
	status, result = request(http.MethodPost, "/setup/musicbrainz/check", map[string]any{"configuration_identity": identity})
	if status != http.StatusOK || result["success"] != false || redirects.Load() != 0 {
		t.Fatalf("cross-origin redirect: %d %#v destination calls=%d", status, result, redirects.Load())
	}
	status, result = request(http.MethodPut, "/setup/musicbrainz", map[string]any{
		"mode": "self-hosted", "base_url": destination.URL,
		"expected_configuration_identity": identity,
	})
	if status != http.StatusOK {
		t.Fatalf("change endpoint: %d %#v", status, result)
	}
	state(false)
	newFactory := service.NewProviderFactory(registry, nil, nil, destination.Client(), nil)
	newProvider, err := newFactory.MusicBrainz(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.LoadGenreCatalog(ctx, newProvider); err != nil {
		t.Fatalf("new endpoint catalog: %v", err)
	}
	if redirects.Load() != 1 || destinationAuth.Load() {
		t.Fatal("prior credential was sent to the new endpoint")
	}
}
