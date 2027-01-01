package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/api"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/acoustid"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

type acoustIDVerifierFunc func(context.Context, string, string) error

func (f acoustIDVerifierFunc) VerifyKeys(ctx context.Context, key, user string) error {
	return f(ctx, key, user)
}

func TestAcoustIDApplicationKeyWriteOnlyLifecycle(t *testing.T) {
	store := apiSettingsStore{}
	registry := settings.New(store, nil)
	setup := service.NewSetup(store, registry, settings.PlatformState{Platform: settings.Platform{GOOS: "linux", GOARCH: "amd64"}}, nil, nil).
		WithAcoustIDVerifier(acoustIDVerifierFunc(func(context.Context, string, string) error { return nil }))
	handler := api.HandlerWithSetup(setup)
	secret := " arbitrary:key value "

	request := httptest.NewRequest(http.MethodPut, "/settings/acoustid/keys", strings.NewReader(`{"application_key":" arbitrary:key value ","user_key":"private-user-value"}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusNoContent {
		t.Fatalf("set key status=%d body=%s", response.Code, response.Body.String())
	}
	if store[settings.AcoustIDApplicationKey] != secret || store[settings.AcoustIDUserKey] != "private-user-value" {
		t.Fatalf("stored key=%q, want exact supplied value", store[settings.AcoustIDApplicationKey])
	}
	if err := registry.CompleteSetup(context.Background()); err != nil {
		t.Fatal(err)
	}
	request = httptest.NewRequest(http.MethodPut, "/settings/acoustid/application-key", strings.NewReader(`{"key":" arbitrary:key value "}`))
	request.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusNoContent {
		t.Fatalf("set key after setup status=%d body=%s", response.Code, response.Body.String())
	}

	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/settings", nil))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"has_acoustid_application_key":true`) || strings.Contains(response.Body.String(), secret) {
		t.Fatalf("GET settings status=%d body=%s, want presence only", response.Code, response.Body.String())
	}
	if !strings.Contains(response.Body.String(), `"acoustid_keys_verified":true`) || !strings.Contains(response.Body.String(), `"has_acoustid_user_key":true`) || strings.Contains(response.Body.String(), "private-user-value") || strings.Contains(response.Body.String(), secret) {
		t.Fatalf("GET settings status=%d body=%s, want verified checkmark", response.Code, response.Body.String())
	}
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/setup", nil))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"acoustid_keys_verified":true`) || !strings.Contains(response.Body.String(), `"has_acoustid_user_key":true`) || strings.Contains(response.Body.String(), "private-user-value") || strings.Contains(response.Body.String(), secret) {
		t.Fatalf("GET setup status=%d body=%s, want public verified checkmark", response.Code, response.Body.String())
	}

	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/settings/acoustid/application-key", nil))
	if response.Code != http.StatusNoContent {
		t.Fatalf("delete key status=%d body=%s", response.Code, response.Body.String())
	}
	if _, exists := store[settings.AcoustIDApplicationKey]; exists || store[settings.AcoustIDUserKey] != "private-user-value" || store[settings.AcoustIDKeysVerifiedKey] != "" {
		t.Fatal("expected AcoustID application key setting to be absent after delete")
	}
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/settings", nil))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"has_acoustid_application_key":false`) || strings.Contains(response.Body.String(), secret) {
		t.Fatalf("GET after delete status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestAcoustIDUpgradeAndUserRotation(t *testing.T) {
	store := apiSettingsStore{settings.AcoustIDApplicationKey: "installed-client", "acoustid_application_key_verified": "true"}
	var probes int
	setup := service.NewSetup(store, settings.New(store, nil), settings.PlatformState{Platform: settings.Platform{GOOS: "linux", GOARCH: "amd64"}}, nil, nil).
		WithAcoustIDVerifier(acoustIDVerifierFunc(func(_ context.Context, client, user string) error {
			probes++
			if client != "installed-client" {
				t.Fatal("client changed")
			}
			if user == "first-user" {
				return nil
			}
			return fmt.Errorf("%w: %s", acoustid.ErrUserKeyRequired, user)
		}))
	handler := api.HandlerWithSetup(setup)
	check := func(method, path, body string, status int) {
		t.Helper()
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != status || strings.Contains(response.Body.String(), "installed-client") || strings.Contains(response.Body.String(), "private-candidate") || strings.Contains(response.Body.String(), "first-user") {
			t.Fatalf("unexpected status or secret exposure, status=%d", response.Code)
		}
	}
	const path = "/settings/acoustid/keys"
	check(http.MethodPut, path, `{}`, 422)
	check(http.MethodPut, path, `{"application_key":"private-candidate"}`, 422)
	check(http.MethodPut, path, `{"user_key":["private-candidate"]}`, 422)
	check(http.MethodPut, path, `{"application_key":"other-client","user_key":"private-candidate"}`, 422)
	check(http.MethodPut, path, `{"user_key":"first-user"}`, 204)
	check(http.MethodPut, path, `{"user_key":"private-candidate"}`, 422)
	if probes != 2 || store[settings.AcoustIDUserKey] != "first-user" || store[settings.AcoustIDKeysVerifiedKey] != "true" {
		t.Fatal("failed replacement changed credentials or wrong number of probes")
	}
	check(http.MethodDelete, "/settings/acoustid/user-key", "", 204)
	if store[settings.AcoustIDUserKey] != "" || store[settings.AcoustIDKeysVerifiedKey] != "" || store[settings.AcoustIDApplicationKey] != "installed-client" {
		t.Fatal("incorrect user key deletion")
	}
}

func TestAcoustIDApplicationKeyRejectsEmptyAndDoesNotEcho(t *testing.T) {
	store := apiSettingsStore{}
	registry := settings.New(store, nil)
	if err := registry.CompleteSetup(context.Background()); err != nil {
		t.Fatal(err)
	}
	handler := api.HandlerWithSetup(service.NewSetup(store, registry, settings.PlatformState{Platform: settings.Platform{GOOS: "linux", GOARCH: "amd64"}}, nil, nil))
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPut, "/settings/acoustid/application-key", strings.NewReader(`{"key":""}`))
	request.Header.Set("Content-Type", "application/json")
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusUnprocessableEntity || strings.Contains(response.Body.String(), `"key":""`) {
		t.Fatalf("empty key status=%d body=%s, want safe validation error", response.Code, response.Body.String())
	}
}

func TestAcoustIDApplicationKeyValidationNeverEchoesRequestValues(t *testing.T) {
	store := apiSettingsStore{}
	registry := settings.New(store, nil)
	if err := registry.CompleteSetup(context.Background()); err != nil {
		t.Fatal(err)
	}
	handler := api.HandlerWithSetup(service.NewSetup(store, registry, settings.PlatformState{Platform: settings.Platform{GOOS: "linux", GOARCH: "amd64"}}, nil, nil))

	secret := "recognizable-acoustid-secret"
	longKey := strings.Repeat(secret, 4096/len(secret)+1)
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "oversized key", body: `{"key":"` + longKey + `"}`},
		{name: "array key", body: `{"key":["` + secret + `"]}`},
		{name: "object key", body: `{"key":{"secret":"` + secret + `"}}`},
		{name: "unknown field", body: `{"key":"valid","unexpected":"` + secret + `"}`},
		{name: "missing key", body: `{"unexpected":"` + secret + `"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPut, "/settings/acoustid/application-key", strings.NewReader(tc.body))
			request.Header.Set("Content-Type", "application/json")
			handler.ServeHTTP(response, request)
			if response.Code < http.StatusBadRequest || response.Code >= http.StatusInternalServerError {
				t.Fatalf("status=%d body=%s, want a client error", response.Code, response.Body.String())
			}
			if strings.Contains(response.Body.String(), secret) || strings.Contains(response.Body.String(), longKey) {
				t.Fatalf("response leaked request value: %s", response.Body.String())
			}
		})
	}
}

func TestAcoustIDApplicationKeyRejectedDoesNotReplaceSavedKey(t *testing.T) {
	store := apiSettingsStore{}
	registry := settings.New(store, nil)
	legacy := "legacy-application-key"
	store[settings.AcoustIDApplicationKey] = legacy
	store[settings.AcoustIDUserKey] = "saved-user"
	const (
		candidate    = "recognizable-candidate-key"
		upstreamText = "recognizable-upstream-diagnostic"
	)
	setup := service.NewSetup(store, registry, settings.PlatformState{Platform: settings.Platform{GOOS: "linux", GOARCH: "amd64"}}, nil, nil).
		WithAcoustIDVerifier(acoustIDVerifierFunc(func(context.Context, string, string) error {
			return fmt.Errorf("%w: %s", acoustid.ErrApplicationKeyRejected, upstreamText)
		}))
	handler := api.HandlerWithSetup(setup)
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPut, "/settings/acoustid/application-key", strings.NewReader(`{"key":"`+candidate+`"}`))
	request.Header.Set("Content-Type", "application/json")
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("rejected key status=%d body=%s, want %d", response.Code, response.Body.String(), http.StatusUnprocessableEntity)
	}
	if strings.Contains(response.Body.String(), candidate) || strings.Contains(response.Body.String(), upstreamText) {
		t.Fatalf("rejection response leaked credential or upstream text: %s", response.Body.String())
	}
	if store[settings.AcoustIDApplicationKey] != legacy {
		t.Fatalf("saved key=%q, want preserved legacy key", store[settings.AcoustIDApplicationKey])
	}
	if _, exists := store[settings.AcoustIDKeysVerifiedKey]; exists {
		t.Fatal("rejected key acquired a verification checkmark")
	}

	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/settings", nil))
	if response.Code != http.StatusOK ||
		!strings.Contains(response.Body.String(), `"has_acoustid_application_key":true`) ||
		strings.Contains(response.Body.String(), `"acoustid_keys_verified"`) {
		t.Fatalf("legacy key settings status=%d body=%s, want presence without checkmark", response.Code, response.Body.String())
	}
}

func TestAcoustIDApplicationKeyUpstreamFailureDoesNotReplaceSavedKey(t *testing.T) {
	store := apiSettingsStore{}
	registry := settings.New(store, nil)
	legacy := "legacy-application-key"
	store[settings.AcoustIDApplicationKey] = legacy
	store[settings.AcoustIDUserKey] = "saved-user"
	const upstreamText = "recognizable-upstream-diagnostic"
	setup := service.NewSetup(store, registry, settings.PlatformState{Platform: settings.Platform{GOOS: "linux", GOARCH: "amd64"}}, nil, nil).
		WithAcoustIDVerifier(acoustIDVerifierFunc(func(context.Context, string, string) error {
			return fmt.Errorf("%w: %s", acoustid.ErrResponse, upstreamText)
		}))
	handler := api.HandlerWithSetup(setup)
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPut, "/settings/acoustid/application-key", strings.NewReader(`{"key":"candidate-application-key"}`))
	request.Header.Set("Content-Type", "application/json")
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusBadGateway {
		t.Fatalf("upstream failure status=%d body=%s, want %d", response.Code, response.Body.String(), http.StatusBadGateway)
	}
	if strings.Contains(response.Body.String(), upstreamText) {
		t.Fatalf("upstream failure response leaked upstream text: %s", response.Body.String())
	}
	if store[settings.AcoustIDApplicationKey] != legacy {
		t.Fatalf("saved key=%q, want preserved legacy key", store[settings.AcoustIDApplicationKey])
	}
}

func TestAcoustIDApplicationKeyWhitespaceOnlyIsRejectedBeforeVerification(t *testing.T) {
	store := apiSettingsStore{}
	registry := settings.New(store, nil)
	var verifierCalls int
	setup := service.NewSetup(store, registry, settings.PlatformState{Platform: settings.Platform{GOOS: "linux", GOARCH: "amd64"}}, nil, nil).
		WithAcoustIDVerifier(acoustIDVerifierFunc(func(context.Context, string, string) error {
			verifierCalls++
			return nil
		}))
	handler := api.HandlerWithSetup(setup)
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPut, "/settings/acoustid/application-key", strings.NewReader(`{"key":"   "}`))
	request.Header.Set("Content-Type", "application/json")
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusUnprocessableEntity || verifierCalls != 0 {
		t.Fatalf("whitespace-only key status=%d verifier calls=%d, want 422 and no verification", response.Code, verifierCalls)
	}
	if _, exists := store[settings.AcoustIDApplicationKey]; exists {
		t.Fatal("whitespace-only key was saved")
	}
}

func TestSettingsIgnoreStoredSHAFlag(t *testing.T) {
	store := apiSettingsStore{"sha256_enabled": "false"}
	registry := settings.New(store, nil)
	if err := registry.CompleteSetup(t.Context()); err != nil {
		t.Fatal(err)
	}
	handler := api.HandlerWithSetup(service.NewSetup(store, registry, settings.PlatformState{Platform: settings.Platform{GOOS: "linux", GOARCH: "amd64"}}, nil, nil))
	for _, path := range []string{"/setup", "/settings"} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusOK || strings.Contains(response.Body.String(), "sha256_enabled") {
			t.Errorf("GET %s status=%d, expected settings without SHA flag", path, response.Code)
		}
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPut, "/settings/sha256", strings.NewReader(`{"enabled":true}`)))
	if response.Code != http.StatusNotFound || store["sha256_enabled"] != "false" {
		t.Errorf("removed setting write status=%d, want 404 and unchanged store", response.Code)
	}
}

func TestMediaPolicyHTTP(t *testing.T) {
	store := apiSettingsStore{}
	registry := settings.New(store, nil)
	if err := registry.CompleteSetup(t.Context()); err != nil {
		t.Fatal(err)
	}
	handler := api.HandlerWithSetup(service.NewSetup(store, registry, settings.PlatformState{Platform: settings.Platform{GOOS: "linux", GOARCH: "amd64"}}, nil, nil))
	request := func(method, path, body string, want int) string {
		t.Helper()
		req := httptest.NewRequest(method, "/settings"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		if response.Code != want {
			t.Fatalf("%s %s: %d %s", method, path, response.Code, response.Body.String())
		}
		return response.Body.String()
	}
	const route = "/media-providers"
	readPolicy := func() domain.MediaPolicy {
		t.Helper()
		var policy domain.MediaPolicy
		if err := json.Unmarshal([]byte(request(http.MethodGet, route, "", http.StatusOK)), &policy); err != nil {
			t.Fatal(err)
		}
		return policy
	}
	if mode := readPolicy().LyricsMode; mode != "any" {
		t.Fatalf("lyrics mode after setup = %q, want any", mode)
	}
	request(http.MethodPut, route, `{"lyrics":[],"covers":["caa"],"artist_images":["wikimedia"],"lyrics_mode":"plain","refresh_hours":{"lrclib":48,"apple_music":24,"caa":72,"wikimedia":48}}`, http.StatusNoContent)
	if !strings.Contains(request(http.MethodGet, "", "", http.StatusOK), `"lrclib_enabled":false`) {
		t.Fatal("existing settings do not reflect LRCLIB disable")
	}
	request(http.MethodPut, "/lrclib", `{"enabled":true}`, http.StatusNoContent)
	policy := readPolicy()
	if len(policy.Lyrics) != 1 || policy.Lyrics[0] != "lrclib" || policy.LyricsMode != "plain" || len(policy.Covers) != 1 || policy.Covers[0] != "caa" || policy.RefreshHours["caa"] != 72 || len(policy.ArtistImages) != 1 || policy.ArtistImages[0] != "wikimedia" {
		t.Fatalf("existing PUT changed media policy: %+v", policy)
	}
	for _, mode := range []string{"synced", "any"} {
		policy.LyricsMode = mode
		body, err := json.Marshal(policy)
		if err != nil {
			t.Fatal(err)
		}
		request(http.MethodPut, route, string(body), http.StatusNoContent)
		if got := readPolicy(); !reflect.DeepEqual(got, policy) {
			t.Fatalf("PUT %s: got %+v, want %+v", mode, got, policy)
		}
	}
}
