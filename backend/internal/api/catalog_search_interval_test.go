package api

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

type catalogSearchIntervalFake struct {
	CatalogSettingsRepository
	writes []persistence.CatalogSearchInterval
}

func (fake *catalogSearchIntervalFake) ReadCatalogSearchIntervals(context.Context) ([]persistence.CatalogSearchInterval, error) {
	return fake.writes, nil
}

func (fake *catalogSearchIntervalFake) SetCatalogSearchInterval(_ context.Context, code string, expectedHours, hours int) error {
	if expectedHours != 720 {
		return persistence.ErrCatalogSearchIntervalConflict
	}
	fake.writes = append(fake.writes, persistence.CatalogSearchInterval{Code: code, SearchIntervalHours: hours})
	return nil
}

func TestCatalogSearchIntervalsHTTP(t *testing.T) {
	store := apiSettingsStore{}
	registry := settings.New(store, nil)
	if err := registry.CompleteSetup(t.Context()); err != nil {
		t.Fatal(err)
	}
	setup := service.NewSetup(&store, registry, settings.PlatformState{Platform: settings.Platform{GOOS: "linux", GOARCH: "amd64"}}, nil, nil)
	fake := &catalogSearchIntervalFake{}
	handler := HandlerWithDependencies(Dependencies{Setup: setup, CatalogSettings: fake})
	const base = "/settings/catalogs/"
	for _, tc := range []struct {
		code, body string
	}{
		{"unknown", `{"expected_search_interval_hours":720,"search_interval_hours":24}`},
		{"local", `{"search_interval_hours":24}`},
		{"local", `{"expected_search_interval_hours":0,"search_interval_hours":24}`},
		{"local", `{"expected_search_interval_hours":2562048,"search_interval_hours":24}`},
		{"local", `{"expected_search_interval_hours":720}`},
		{"local", `{"expected_search_interval_hours":720,"search_interval_hours":0}`},
		{"musicbrainz", `{"expected_search_interval_hours":720,"search_interval_hours":2562048}`},
		{"local", `{"expected_search_interval_hours":720,"search_interval_hours":1.5}`},
	} {
		response := libraryPublicationRequest(t, handler, http.MethodPut, base+tc.code+"/search-interval", tc.body)
		if response.Code != http.StatusUnprocessableEntity || len(fake.writes) != 0 {
			t.Fatalf("PUT %s %s: status=%d writes=%+v", tc.code, tc.body, response.Code, fake.writes)
		}
	}

	stale := libraryPublicationRequest(t, handler, http.MethodPut, base+"local/search-interval",
		`{"expected_search_interval_hours":48,"search_interval_hours":24}`)
	if stale.Code != http.StatusConflict || len(fake.writes) != 0 {
		t.Fatalf("stale PUT: status=%d writes=%+v", stale.Code, fake.writes)
	}

	want := []persistence.CatalogSearchInterval{
		{Code: "local", SearchIntervalHours: 1},
		{Code: "musicbrainz", SearchIntervalHours: 2562047},
	}
	for i, interval := range want {
		path := base + interval.Code + "/search-interval"
		body := `{"expected_search_interval_hours":720,"search_interval_hours":` + strconv.Itoa(interval.SearchIntervalHours) + `}`
		response := libraryPublicationRequest(t, handler, http.MethodPut, path, body)
		if response.Code != http.StatusNoContent || response.Body.Len() != 0 || !slices.Equal(fake.writes, want[:i+1]) {
			t.Fatalf("PUT %s: status=%d body=%s writes=%+v", path, response.Code, response.Body, fake.writes)
		}
	}
	response := libraryPublicationRequest(t, handler, http.MethodGet, base+"search-intervals", "")
	var got []persistence.CatalogSearchInterval
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &got) != nil || !slices.Equal(got, want) {
		t.Fatalf("GET intervals: status=%d body=%s, want %+v", response.Code, response.Body, want)
	}
}
