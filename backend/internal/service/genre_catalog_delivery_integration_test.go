//go:build integration

package service

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestGenreCatalogStopsObsoleteTraversalBeforeNextHTTP(t *testing.T) {
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) != 1 {
			t.Error("genre traversal made another request after configuration changed")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if err := registry.SetMusicBrainzConfig(r.Context(), "self-hosted", "https://new.example.test"); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		genres := make([]map[string]string, genreCatalogPageSize)
		for i := range genres {
			genres[i] = map[string]string{"id": uuid.NewString(), "name": "Genre"}
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{"genre-count": len(genres) + 1, "genre-offset": 0, "genres": genres}); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE genre_catalog SET items='["accepted"]'::jsonb WHERE singleton=true`); err != nil {
		t.Fatal(err)
	}
	operations := persistence.NewSetupManagerRepository(db)
	repository := persistence.NewGenreCatalogRepository(db, operations)
	client, err := river.NewClient(riverdatabasesql.New(db.DB), &river.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.EnqueueRefresh(ctx, client); err != nil {
		t.Fatal(err)
	}
	state, err := repository.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	catalog := NewGenreCatalogService(repository, registry, NewProviderFactory(registry, nil, nil, server.Client(), nil))
	request := state.RefreshRequest
	if err := catalog.RefreshDelivery(ctx, request.OperationID, request.JobID); err == nil || !strings.Contains(err.Error(), "configuration changed") {
		t.Fatalf("obsolete traversal error = %v", err)
	}
	state, err = repository.State(ctx)
	if err != nil || string(state.Items) != `["accepted"]` || requests.Load() != 1 {
		t.Fatalf("cached catalog=%s requests=%d error=%v", state.Items, requests.Load(), err)
	}
}
