package api

import (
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
	const root = "/library/releases/{release_id}/catalog-match"
	for _, action := range []string{"search", "lookup", "candidate", "preview", "confirm", "refresh"} {
		path := humaAPI.OpenAPI().Paths[root+"/"+action]
		if path == nil || path.Post == nil || path.Post.RequestBody == nil || !path.Post.RequestBody.Required {
			t.Fatalf("missing required POST body for %s", action)
		}
		op := path.Post
		if len(op.Parameters) != 1 || op.Parameters[0].Name != "release_id" || op.Parameters[0].In != "path" || !op.Parameters[0].Required {
			t.Fatalf("%s parameters: %+v", action, op.Parameters)
		}
		if (op.Responses["200"] != nil) != (action != "refresh") ||
			(op.Responses["202"] != nil) != (action == "search" || action == "lookup" || action == "refresh") {
			t.Fatalf("%s responses: %v", action, op.Responses)
		}
	}
	for _, path := range []string{"/search/{operation_id}", "/lookup/{operation_id}", "/receipts/{request_id}",
		"/lookup/{operation_id}/refresh", "/refresh/{request_id}"} {
		if document.Paths[root+path].Get == nil {
			t.Fatalf("missing GET %s", path)
		}
	}
	const preview = "release_id provider edition_id before_edition album_pinned needs_approval threshold targets positions blockers"
	for name, fields := range map[string]string{
		"CatalogMatchDraft":            "provider edition_id pairs",
		"CatalogMatchConfirmInputBody": "provider edition_id pairs token request_id accept_manual",
		"CatalogMatchPair":             "position_id provider_track_id explicit",
		"CatalogMatchCandidate":        preview,
		"CatalogMatchPreviewResponse":  preview + " token",
		"CatalogMatchPosition": "position_id recording_id medium position title before after assignment_before assignment_after album pin current relative_path pending_source pending_proven " +
			"published origin_unknown pending explicit weak score recording_bound current_recording proposed_recording comparison needs_approval effects",
		"CatalogMatchTarget":         "provider_track_id medium position displayed_number title recording",
		"CatalogMatchRecording":      "namespace id",
		"CatalogMatchEffects":        "tags path file",
		"CatalogMatchBlocker":        "position_id code",
		"CatalogMatchReceipt":        "request_id release_id token changed new_manual",
		"CatalogMatchSearch":         "provider query offset limit",
		"CatalogMatchLookup":         "provider selected",
		"CatalogMatchResults":        "provider offset limit total items",
		"CatalogMatchEdition":        "provider id edition_id",
		"CatalogMatchRefreshRequest": "request_id lookup_operation_id refresh_token",
		"CatalogMatchRefreshAction":  "action reason edition_id mbid",
		"CatalogMatchRefreshStatus":  "operation_id request_id lookup_operation_id edition_id mbid state stage response_saved result",
	} {
		schema := document.component(t, name)
		want := strings.Fields(fields)
		if len(schema.Required) != len(want) {
			t.Errorf("%s required: %v, want %v", name, schema.Required, want)
		}
		for _, field := range want {
			schema.property(t, field)
			if !schema.requires(field) {
				t.Errorf("%s.%s must be required", name, field)
			}
		}
	}
	if _, ok := document.component(t, "CatalogMatchCandidate").Properties["token"]; ok {
		t.Fatal("candidate exposes confirmation token")
	}
	document.component(t, "CatalogMatchRecording").property(t, "label")
	document.component(t, "CatalogMatchLookup").property(t, "search_operation_id")
	for _, field := range []string{"warning", "refresh_token"} {
		document.component(t, "CatalogMatchRefreshAction").property(t, field)
	}
	for name, contract := range map[string]struct {
		field string
		enum  []any
	}{
		"CatalogMatchRefreshAction": {"action", []any{"standard", "accepted", "unavailable"}},
		"CatalogMatchRefreshStatus": {"result", []any{"pending", "failed", "stale", "incomplete", "preview_required"}},
	} {
		schema := humaAPI.OpenAPI().Components.Schemas.SchemaFromRef("#/components/schemas/" + name)
		if got := schema.Properties[contract.field].Enum; !slices.Equal(got, contract.enum) {
			t.Errorf("%s.%s enum = %v", name, contract.field, got)
		}
	}
	position := humaAPI.OpenAPI().Components.Schemas.SchemaFromRef("#/components/schemas/CatalogMatchPosition")
	for _, field := range []string{"assignment_before", "assignment_after"} {
		types := document.component(t, "CatalogMatchPosition").property(t, field).typeNames(t)
		values := position.Properties[field].Enum
		if !types["string"] || !types["null"] || !slices.Equal(values, []any{"automatic", "manual", nil}) {
			t.Errorf("%s must allow automatic, manual and null: %v %v", field, types, values)
		}
	}
	for _, field := range []string{"positions", "targets", "blockers"} {
		types := document.component(t, "CatalogMatchPreviewResponse").property(t, field).typeNames(t)
		if !types["array"] || types["null"] {
			t.Errorf("%s must be a non-null array", field)
		}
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
	api := New(router)
	registerLibraryReleaseRematch(api, nil, nil)
	registerCatalogMatch(api, nil)
	const path = "/library/releases/cccccccc-cccc-4ccc-8ccc-cccccccccccc/musicbrainz-rematch/lookup"
	const old = `"old_mbid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"`
	const target = `"target_mbid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"`
	const selected = `"selected_release":"https://musicbrainz.org/release/bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"`
	const root = "/library/releases/cccccccc-cccc-4ccc-8ccc-cccccccccccc/catalog-match/"
	const id = `"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"`
	const draft = `{"provider":"local","edition_id":` + id + `,"pairs":[{"position_id":` + id + `,"provider_track_id":` + id + `,"explicit":false}]`
	token := strings.Repeat("a", 64)
	confirm := draft + `,"token":"` + token + `","request_id":` + id + `,"accept_manual":false}`
	refresh := `{"request_id":` + id + `,"lookup_operation_id":` + id + `,"refresh_token":"` + token + `"}`
	if busy, ok := catalogMatchConfirmError(persistence.ErrCatalogPriorityBusy).(*huma.ErrorModel); !ok ||
		busy.Status != http.StatusServiceUnavailable || busy.Detail != "catalog_match_confirm_busy" {
		t.Fatalf("confirm contention: %+v", busy)
	}
	if unavailable, ok := catalogMatchError(persistence.ErrCatalogPriorityBusy).(*huma.ErrorModel); !ok ||
		unavailable.Status != http.StatusServiceUnavailable || unavailable.Detail != "catalog_match_unavailable" {
		t.Fatalf("non-confirm availability: %+v", unavailable)
	}
	if busy, ok := catalogMatchError(persistence.ErrCatalogMatchBusy).(*huma.ErrorModel); !ok ||
		busy.Status != http.StatusConflict || busy.Detail != "catalog_match_busy" {
		t.Fatalf("refresh contention: %+v", busy)
	}
	for _, route := range []string{"lookup/" + strings.Trim(id, `"`) + "/refresh", "refresh/" + strings.Trim(id, `"`)} {
		rec := incomingGroupsRequest(t, router, http.MethodGet, root+route, "")
		if rec.Code != 503 || rec.Header().Get("Cache-Control") != "no-store" || !strings.Contains(rec.Body.String(), "catalog_match_unavailable") {
			t.Fatalf("%s: %d %s", route, rec.Code, rec.Body)
		}
	}
	for action, body := range map[string]string{
		"refresh":   refresh,
		"candidate": `{"provider":"local","edition_id":` + id + `,"pairs":[]}`,
		"preview":   draft + "}",
		"confirm":   confirm,
		"lookup":    `{"provider":"musicbrainz","selected":` + id + `,"search_operation_id":` + id + `}`,
		"search":    `{"provider":"local","query":"Album","offset":0,"limit":1}`,
	} {
		rec := incomingGroupsRequest(t, router, http.MethodPost, root+action, body)
		if rec.Code != 503 || rec.Header().Get("Cache-Control") != "no-store" || !strings.Contains(rec.Body.String(), "catalog_match_unavailable") {
			t.Fatalf("%s: %d %s", action, rec.Code, rec.Body)
		}
	}
	for action, bodies := range map[string][]string{
		"refresh": {
			strings.Replace(refresh, token, "bad", 1),
			strings.Replace(refresh, "lookup_operation_id", "operation_id", 1),
			strings.Replace(refresh, `"request_id":`+id+`,`, "", 1),
			strings.TrimSuffix(refresh, "}") + `,"mbid":` + id + "}",
			strings.TrimSuffix(refresh, "}") + `,"authority":"standard"}`,
		},
		"candidate": {draft + `,"token":"` + token + `"}`, `{"provider":"local","edition_id":` + id + `,"pairs":null}`},
		"preview": {
			strings.Replace(draft, `,"explicit":false`, "", 1) + "}",
			draft + `,"release_id":` + id + "}", draft + "," + target + "}", confirm,
		},
		"confirm": {
			strings.Replace(confirm, `,"accept_manual":false`, "", 1),
			strings.Replace(confirm, `,"request_id":`+id, "", 1),
			strings.Replace(confirm, token, "bad", 1),
			strings.Replace(confirm, "token", "preview_digest", 1),
			strings.Replace(confirm, "provider_track_id", "target_track_id", 1),
		},
	} {
		for _, body := range bodies {
			rec := incomingGroupsRequest(t, router, http.MethodPost, root+action, body)
			if rec.Code != 422 {
				t.Fatalf("%s accepted invalid %s: %d %s", action, body, rec.Code, rec.Body)
			}
		}
	}
	position := uuid.New()
	value := persistence.CatalogMatchPreview{
		Token: token, Provider: "local", Targets: []persistence.CatalogMatchTarget{},
		Positions: []persistence.CatalogMatchPosition{{
			PositionID: position, Published: true, OriginUnknown: true, Comparison: "unknown",
			Effects: persistence.CatalogMatchEffects{Tags: "blocked", Path: "blocked", File: "blocked"},
		}},
		Blockers: []persistence.CatalogMatchBlocker{{PositionID: position, Code: "missing_proof"}},
	}
	for _, response := range []any{CatalogMatchCandidate{CatalogMatchPreview: value}, CatalogMatchPreviewResponse(value)} {
		raw, err := json.Marshal(response)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		_, candidate := response.(CatalogMatchCandidate)
		_, present := fields["token"]
		if present == candidate || !candidate && string(fields["token"]) != `"`+token+`"` {
			t.Fatalf("unexpected token in %s", raw)
		}
		delete(fields, "token")
		var decoded persistence.CatalogMatchPreview
		if err := json.Unmarshal(raw, &decoded); err != nil || len(fields) != 10 || string(fields["targets"]) != "[]" ||
			!slices.Equal(decoded.Positions, value.Positions) || !slices.Equal(decoded.Blockers, value.Blockers) {
			t.Fatalf("preview JSON: %s (%v)", raw, err)
		}
	}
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
