package api

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestLibraryMusicBrainzRematchOpenAPIScopesTheSelection(t *testing.T) {
	t.Parallel()

	router := chi.NewRouter()
	api := New(router)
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
			if kind.In != "path" || !kind.Required || !slices.Equal(kind.Schema.Enum, []string{"artist"}) {
				t.Errorf("kind path parameter must require artist: %+v", kind)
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

	const identity = "/library/releases/{release_id}/recording-identity"
	for _, spec := range []struct{ path, method, status, response string }{
		{"/lookup", "post", "202", "RecordingIdentityLookupResponse"},
		{"/preview", "post", "200", "RecordingIdentityPreviewResponse"},
		{"/confirm", "post", "200", "RecordingIdentityReceipt"},
		{"/receipts/{request_id}", "get", "200", "RecordingIdentityReceipt"},
	} {
		op := document.Paths[identity+spec.path][spec.method]
		var response libraryMetadataSpecResponse
		if err := json.Unmarshal(op.Responses[spec.status], &response); err != nil ||
			response.Content["application/json"].Schema.Ref != "#/components/schemas/"+spec.response {
			t.Fatalf("%s response: %s (%v)", spec.path, op.Responses[spec.status], err)
		}
		names := []string{"release_id"}
		if spec.method == "get" {
			names = append(names, "request_id")
			if op.Responses["404"] == nil {
				t.Fatal("receipt must distinguish unknown outcome")
			}
		}
		for _, item := range op.Parameters {
			if item.In == "path" && item.Required && item.Schema.Format == "uuid" {
				names = slices.DeleteFunc(names, func(name string) bool { return name == item.Name })
			}
		}
		if len(names) != 0 {
			t.Errorf("%s missing path UUIDs %v", spec.path, names)
		}
	}
	schema := func(name string) *huma.Schema {
		t.Helper()
		s := api.OpenAPI().Components.Schemas.SchemaFromRef("#/components/schemas/RecordingIdentity" + name)
		if s == nil {
			t.Fatalf("missing recording identity schema %s", name)
		}
		return s
	}
	const draft = "recording_id provider current_id target_id"
	const result = draft + " release_id affected_positions affected_releases"
	for name, fields := range map[string]string{
		"Draft":           draft,
		"Lookup":          draft,
		"Confirm":         draft + " token request_id accept_manual",
		"Receipt":         result + " request_id",
		"PreviewResponse": result + " current target method_before needs_approval complete positions blockers",
		"Position": "release_id position_id medium position track_id recording_id live album pin effective current published " +
			"origin_unknown pending pending_source pending_proven provider_recording recording_bound_before recording_bound_after effects",
		"Recording":  "namespace id label",
		"Key":        "provider edition_id provider_track_id",
		"Current":    "output_epoch generation relative_path source tags",
		"Effects":    "complete file before after",
		"Projection": "tags relative_path",
		"Blocker":    "code release_id position_id",
	} {
		s := schema(name)
		want := strings.Fields(fields)
		count := len(want)
		if name == "PreviewResponse" {
			count++
			if s.Properties["token"] == nil || s.Properties["token"].Pattern != "^[0-9a-f]{64}$" {
				t.Fatal("missing optional preview token")
			}
		}
		if s.Properties["$schema"] != nil {
			count++
		}
		if len(s.Properties) != count || len(s.Required) != len(want) {
			t.Errorf("%s properties %v required %v", name, s.Properties, s.Required)
		}
		for _, field := range want {
			if !slices.Contains(s.Required, field) || s.Properties[field] == nil {
				t.Errorf("%s must require %s", name, field)
			}
		}
	}
	for name, fields := range map[string]string{
		"Position": "live album pin effective current pending_source provider_recording",
		"Current":  "source",
		"Effects":  "before after",
	} {
		for _, field := range strings.Fields(fields) {
			options := schema(name).Properties[field].AnyOf
			if len(options) != 2 || options[0].Ref == "" || options[1].Type != "null" {
				t.Errorf("%s.%s must accept a reference or null", name, field)
			}
		}
	}
	for _, field := range []string{"positions", "blockers"} {
		if s := schema("PreviewResponse").Properties[field]; s.Nullable || s.Type != "array" {
			t.Errorf("%s must be a non-null array", field)
		}
	}
	for _, name := range []string{"Current", "Projection"} {
		tags := schema(name).Properties["tags"]
		values, ok := tags.AdditionalProperties.(*huma.Schema)
		if tags.Nullable || !ok || values.Nullable || values.Type != "array" || values.Items.Type != "string" {
			t.Errorf("%s requires tag arrays, including explicit clears", name)
		}
	}
	if !slices.Equal(schema("Lookup").Properties["provider"].Enum, []any{"musicbrainz"}) ||
		!slices.Equal(schema("Draft").Properties["provider"].Enum, []any{"local", "musicbrainz"}) ||
		!schema("Projection").Properties["relative_path"].Nullable ||
		!slices.Equal(schema("Effects").Properties["file"].Enum, []any{"unchanged", "unpublished", "blocked"}) ||
		!slices.Equal(schema("Blocker").Properties["code"].Enum, []any{
			"source_unavailable", "target_unverified", "binding_changed", "target_owned", "foreign_position", "manual_conflict",
			"missing_snapshot", "active_publication", "pending_unverified", "projection_unverified", "path_conflict", "review_pending",
		}) {
		t.Fatal("unexpected projection or blocker contract")
	}

	preview := RecordingIdentityPreviewResponse{
		Positions: []persistence.RecordingIdentityPosition{},
		Blockers:  []persistence.RecordingIdentityBlocker{{Code: "source_unavailable"}},
	}
	blocked, err := json.Marshal(preview)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(blocked, &fields); err != nil || fields["token"] != nil ||
		string(fields["complete"]) != "false" || string(fields["positions"]) != "[]" {
		t.Fatalf("blocked preview: %s (%v)", blocked, err)
	}
	var reasons []map[string]string
	if err := json.Unmarshal(fields["blockers"], &reasons); err != nil || len(reasons) != 1 ||
		reasons[0]["code"] != "source_unavailable" || reasons[0]["release_id"] != uuid.Nil.String() ||
		reasons[0]["position_id"] != uuid.Nil.String() {
		t.Fatalf("general blocker: %s (%v)", blocked, err)
	}

	id := uuid.NewString()
	base := "/library/releases/" + id + "/recording-identity/"
	body := `{"recording_id":"` + uuid.NewString() + `","provider":"local","current_id":"` + uuid.NewString() + `","target_id":"` + uuid.NewString() + `"`
	confirm := body + `,"request_id":"` + uuid.NewString() + `","token":"` + strings.Repeat("a", 64) + `"`
	for _, tc := range []struct {
		path, input string
		status      int
	}{
		{base + "lookup", body + "}", 422},
		{base + "lookup", strings.Replace(body, "local", "musicbrainz", 1) + "}", 503},
		{base + "preview", body + "}", 503},
		{base + "preview", body + `,"pairs":[]}`, 422},
		{base + "confirm", confirm + "}", 422},
		{base + "confirm", confirm + `,"accept_manual":false}`, 503},
		{base + "confirm", confirm + `,"accept_manual":true,"source":null}`, 422},
		{base + "confirm", confirm + `,"accept_manual":true,"replace_audio":true}`, 422},
		{"/library/musicbrainz/rematch/recording/" + id + "/confirm", `{"old_mbid":"` + id + `","target_mbid":"` + uuid.NewString() + `","preview_digest":"` + strings.Repeat("a", 64) + `"}`, 422},
	} {
		rec := incomingGroupsRequest(t, router, http.MethodPost, tc.path, tc.input)
		if rec.Code != tc.status {
			t.Errorf("%s got %d %s, want %d", tc.path, rec.Code, rec.Body, tc.status)
		}
	}
	rec := incomingGroupsRequest(t, router, http.MethodGet, base+"receipts/"+uuid.NewString(), "")
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("receipt recovery: %d %s", rec.Code, rec.Body)
	}
	if busy, ok := recordingIdentityConfirmError(persistence.ErrCatalogPriorityBusy).(*huma.ErrorModel); !ok ||
		busy.Status != http.StatusServiceUnavailable || busy.Detail != "recording_identity_confirm_busy" {
		t.Fatalf("confirm contention: %+v", busy)
	}
	if unavailable, ok := recordingIdentityError(persistence.ErrCatalogPriorityBusy).(*huma.ErrorModel); !ok ||
		unavailable.Status != http.StatusServiceUnavailable || unavailable.Detail != "recording_identity_unavailable" {
		t.Fatalf("non-confirm availability: %+v", unavailable)
	}
	for cause, status := range map[error]int{
		sql.ErrNoRows: 404, persistence.ErrRecordingIdentityInvalid: 400, persistence.ErrRecordingIdentityRequest: 409,
		persistence.ErrRecordingIdentityStale: 409, persistence.ErrRecordingIdentityApproval: 409,
		persistence.ErrRecordingIdentityBlocked: 409, persistence.ErrCatalogPriorityBusy: 503,
	} {
		if got, ok := recordingIdentityError(cause).(huma.StatusError); !ok || got.GetStatus() != status {
			t.Errorf("%v mapped to %v, want status %d", cause, got, status)
		}
	}
}
