package api

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

func TestLibraryReleaseRematchOpenAPIRequiresExactSelection(t *testing.T) {
	humaAPI := New(chi.NewRouter())
	RegisterAll(humaAPI, Dependencies{})
	raw, err := json.Marshal(humaAPI.OpenAPI())
	if err != nil {
		t.Fatal(err)
	}
	var document libraryMetadataSpecDocument
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}
	for _, spec := range []struct {
		name   string
		fields []string
	}{
		{"LibraryReleaseRematchCandidate", []string{"suggested_assignments"}},
		{"LibraryReleaseRematchStartOutputBody", []string{"id", "state", "target_mbid"}},
		{"LibraryReleaseRematchSelection", []string{"old_mbid", "target_mbid"}},
		{"LibraryReleaseRematchChange", []string{"old_mbid", "target_mbid", "assignments"}},
		{"LibraryReleaseRematchConfirmInputBody", []string{"old_mbid", "target_mbid", "assignments", "request_id", "preview_digest"}},
		{"LibraryReleaseRematchAssignment", []string{"position_id", "target_track_id"}},
	} {
		t.Run(spec.name, func(t *testing.T) {
			schema := document.component(t, spec.name)
			for _, name := range spec.fields {
				if _, ok := schema.Properties[name]; !ok || !slices.Contains(schema.Required, name) {
					t.Errorf("%s must be available and required", name)
				}
			}
		})
	}
}

func TestLibraryReleaseRematchLookupInputs(t *testing.T) {
	router := chi.NewRouter()
	registerLibraryReleaseRematch(New(router), nil, nil)
	const path = "/library/releases/cccccccc-cccc-4ccc-8ccc-cccccccccccc/musicbrainz-rematch/lookup"
	const old = `"old_mbid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"`
	const target = `"target_mbid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"`
	const selected = `"selected_release":"https://musicbrainz.org/release/bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"`
	// Only a valid selection reaches the unavailable service.
	for fields, status := range map[string]int{
		old + "," + target:                  http.StatusServiceUnavailable,
		old + "," + selected:                http.StatusServiceUnavailable,
		old:                                 http.StatusUnprocessableEntity,
		old + "," + selected + "," + target: http.StatusUnprocessableEntity,
	} {
		rec := incomingGroupsRequest(t, router, http.MethodPost, path, "{"+fields+"}")
		if rec.Code != status || strings.Contains(rec.Body.String(), "musicbrainz.org/release/") {
			t.Fatalf("lookup got %d %s, want %d without submitted URL", rec.Code, rec.Body, status)
		}
	}
}
