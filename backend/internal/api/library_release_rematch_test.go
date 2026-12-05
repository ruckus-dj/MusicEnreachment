package api

import (
	"encoding/json"
	"slices"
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
