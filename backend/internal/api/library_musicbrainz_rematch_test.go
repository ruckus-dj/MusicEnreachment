package api

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/go-chi/chi/v5"
)

func TestLibraryMusicBrainzRematchOpenAPIScopesTheSelection(t *testing.T) {
	t.Parallel()

	api := New(chi.NewRouter())
	RegisterAll(api, Dependencies{})
	raw, err := json.Marshal(api.OpenAPI())
	if err != nil {
		t.Fatal(err)
	}

	type parameter struct {
		Name     string `json:"name"`
		In       string `json:"in"`
		Required bool   `json:"required"`
		Schema   struct {
			Enum   []string `json:"enum"`
			Format string   `json:"format"`
		} `json:"schema"`
	}
	type operation struct {
		ID         string                     `json:"operationId"`
		Parameters []parameter                `json:"parameters"`
		Responses  map[string]json.RawMessage `json:"responses"`
	}
	var document struct {
		Paths map[string]map[string]operation `json:"paths"`
	}
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}

	const root = "/library/musicbrainz/rematch/{kind}/{local_id}"
	for _, spec := range []struct {
		suffix  string
		method  string
		id      string
		success string
	}{
		{"/lookup", "post", "start-library-music-brainz-rematch-lookup", "202"},
		{"/candidate", "get", "get-library-music-brainz-rematch-candidate", "200"},
		{"/confirm", "post", "confirm-library-music-brainz-rematch", "204"},
	} {
		t.Run(spec.suffix[1:], func(t *testing.T) {
			route := document.Paths[root+spec.suffix][spec.method]
			if route.ID != spec.id {
				t.Fatalf("operationId = %q, want %q", route.ID, spec.id)
			}
			if _, ok := route.Responses[spec.success]; !ok {
				t.Errorf("missing success response %s", spec.success)
			}
			params := make(map[string]parameter, len(route.Parameters))
			for _, item := range route.Parameters {
				params[item.Name] = item
			}
			kind := params["kind"]
			slices.Sort(kind.Schema.Enum)
			if kind.In != "path" || !kind.Required || !slices.Equal(kind.Schema.Enum, []string{"artist", "recording"}) {
				t.Errorf("kind path parameter must require artist or recording: %+v", kind)
			}
			if localID := params["local_id"]; localID.In != "path" || !localID.Required || localID.Schema.Format != "uuid" {
				t.Errorf("local_id path parameter must require a local UUID: %+v", localID)
			}
			if spec.method == "get" {
				for _, name := range []string{"old_mbid", "target_mbid"} {
					if mbid := params[name]; mbid.In != "query" || !mbid.Required || mbid.Schema.Format != "uuid" {
						t.Errorf("%s query parameter must require a MusicBrainz UUID: %+v", name, mbid)
					}
				}
			}
		})
	}
}
