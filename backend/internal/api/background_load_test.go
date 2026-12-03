package api_test

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/api"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

func TestBackgroundLoadSettings(t *testing.T) {
	t.Parallel()

	store := apiSettingsStore{}
	registry := settings.New(store, nil)
	platform := settings.PlatformState{Platform: settings.Platform{GOOS: "linux", GOARCH: "amd64"}}
	setup := service.NewSetup(store, registry, platform, nil, nil)
	handler := api.HandlerWithDependencies(api.Dependencies{Setup: setup, BackgroundLoad: registry})
	send := func(t *testing.T, method string, payload any) *httptest.ResponseRecorder {
		t.Helper()
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(method, "/settings/background-load", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	expectStatus := func(t *testing.T, response *httptest.ResponseRecorder, status int) {
		t.Helper()
		if response.Code != status {
			t.Fatalf("status = %d, want %d: %s", response.Code, status, response.Body)
		}
	}
	expectLimits := func(t *testing.T, response *httptest.ResponseRecorder, want settings.BackgroundLoadSettings) {
		t.Helper()
		expectStatus(t, response, http.StatusOK)
		var got settings.BackgroundLoadSettings
		if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if !maps.Equal(got.QueueWorkers, want.QueueWorkers) || got.SubprocessLimit != want.SubprocessLimit ||
			got.MusicBrainzSelfHostedConcurrency != want.MusicBrainzSelfHostedConcurrency {
			t.Fatalf("limit snapshot = %+v, want %+v", got, want)
		}
	}

	defaults := settings.DefaultBackgroundLoadSettings()
	expectLimits(t, send(t, http.MethodGet, nil), defaults)
	values := settings.DefaultBackgroundLoadSettings()
	values.QueueWorkers["source-scan"] = 2
	values.SubprocessLimit = 3
	values.MusicBrainzSelfHostedConcurrency = 5
	update := api.BackgroundLoadSettingsUpdate{Values: values, Expected: defaults}
	expectStatus(t, send(t, http.MethodPut, update), http.StatusConflict)
	if err := registry.CompleteSetup(t.Context()); err != nil {
		t.Fatal(err)
	}

	for _, invalid := range []struct {
		name   string
		change func(*settings.BackgroundLoadSettings)
		status int
	}{
		{
			name: "fixed queue is not configurable",
			change: func(values *settings.BackgroundLoadSettings) {
				delete(values.QueueWorkers, "source-scan")
				values.QueueWorkers["pipeline-dispatch"] = 2
			},
			status: http.StatusBadRequest,
		},
		{
			name: "preparation queue is required",
			change: func(values *settings.BackgroundLoadSettings) {
				delete(values.QueueWorkers, "publication-preparation")
			},
			status: http.StatusBadRequest,
		},
		{
			name:   "worker ceiling",
			change: func(values *settings.BackgroundLoadSettings) { values.QueueWorkers["source-scan"] = 33 },
			status: http.StatusBadRequest,
		},
		{
			name:   "no zero subprocess limit",
			change: func(values *settings.BackgroundLoadSettings) { values.SubprocessLimit = 0 },
			status: http.StatusUnprocessableEntity,
		},
	} {
		t.Run(invalid.name, func(t *testing.T) {
			rejected := update
			rejected.Values.QueueWorkers = maps.Clone(values.QueueWorkers)
			invalid.change(&rejected.Values)
			expectStatus(t, send(t, http.MethodPut, rejected), invalid.status)
			expectLimits(t, send(t, http.MethodGet, nil), defaults)
		})
	}

	expectLimits(t, send(t, http.MethodPut, update), values)
	expectStatus(t, send(t, http.MethodPut, update), http.StatusConflict)
	expectLimits(t, send(t, http.MethodGet, nil), values)
}
