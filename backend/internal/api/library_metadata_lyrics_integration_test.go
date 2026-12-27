//go:build integration

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestLibraryMetadataLyricsHTTPPostgreSQL(t *testing.T) {
	db := testpostgres.OpenMigratedWithRiver(t)
	releaseID := uuid.New()
	trackID, positionID, artistID := uuid.New(), uuid.New(), uuid.New()
	if err := db.RunInTx(t.Context(), nil, func(ctx context.Context, tx bun.Tx) error {
		statements := []struct {
			query string
			args  []any
		}{
			{`INSERT INTO local_release(id,title,metadata) VALUES(?,?,'{"other":{"keep":true}}')`, []any{releaseID, "Album"}},
			{`INSERT INTO local_track(id,title) VALUES (?,'Track')`, []any{trackID}},
			{`INSERT INTO local_artist(id,name) VALUES (?,'Artist')`, []any{artistID}},
			{`WITH fixture_position AS (
				INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,0) RETURNING release_id, medium
			), fixture_medium AS (
				INSERT INTO release_medium(release_id,medium)
				SELECT DISTINCT release_id, medium FROM fixture_position
				ON CONFLICT (release_id,medium) DO NOTHING
			) SELECT 1 FROM fixture_position`, []any{positionID, releaseID, trackID}},
			{`INSERT INTO release_artist(release_id,artist_id,position,name,name_join_phrase) VALUES (?,?,0,'Artist','')`, []any{releaseID, artistID}},
		}
		for _, statement := range statements {
			if _, err := tx.ExecContext(ctx, statement.query, statement.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	path := "/library/releases/" + releaseID.String() + "/positions/" + positionID.String() + "/metadata"
	handler := HandlerWithDependencies(Dependencies{LibraryMetadata: service.NewLibraryMetadataService(persistence.NewLibraryRepository(db))})
	request := func(method, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if method == http.MethodPatch || method == http.MethodPut {
			req.Header.Set("Content-Type", "application/json")
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		return response
	}
	type result struct {
		Envelope librarymetadata.Envelope `json:"envelope"`
		Revision int64                    `json:"revision"`
	}
	read := func() result {
		t.Helper()
		response := request(http.MethodGet, "")
		if response.Code != http.StatusOK {
			t.Fatalf("GET status %d: %s", response.Code, response.Body)
		}
		var got result
		if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	baseline := read()
	if baseline.Revision != 1 || len(baseline.Envelope.Desired) != 0 {
		t.Fatalf("baseline = %+v", baseline)
	}
	lyrics := "[00:01.00] Привет\r\n[00:02.00] World"
	body, err := json.Marshal(map[string]any{"expected_revision": 1, "changes": map[string]any{"synced_lyrics": map[string]any{"state": "value", "value": lyrics}}})
	if err != nil {
		t.Fatal(err)
	}
	response := request(http.MethodPatch, string(body))
	if response.Code != http.StatusOK {
		t.Fatalf("PATCH status %d: %s", response.Code, response.Body)
	}
	after := read()
	field := after.Envelope.Desired["synced_lyrics"]
	if after.Revision != 2 || field.State != librarymetadata.StateValue || field.Value != lyrics || field.Authority != librarymetadata.AuthorityManual || field.Provenance.Kind != librarymetadata.ProvenanceManual {
		t.Fatalf("persisted lyrics/revision = %+v, revision %d", field, after.Revision)
	}

	for _, test := range []struct {
		name, body string
		status     int
	}{
		{"legacy key", `{"expected_revision":2,"changes":{"lyrics":{"state":"value","value":"x"}}}`, http.StatusBadRequest},
		{"forged authority", `{"expected_revision":2,"changes":{"synced_lyrics":{"state":"value","value":"[00:03.00] x","authority":"automatic"}}}`, http.StatusBadRequest},
		{"forged provenance", `{"expected_revision":2,"changes":{"synced_lyrics":{"state":"value","value":"[00:03.00] x","provenance":{"kind":"manual"}}}}`, http.StatusBadRequest},
		{"invalid timestamps", `{"expected_revision":2,"changes":{"synced_lyrics":{"state":"value","value":"not timestamped"}}}`, http.StatusBadRequest},
		{"stale revision", `{"expected_revision":1,"changes":{"synced_lyrics":{"state":"value","value":"[00:03.00] x"}}}`, http.StatusConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			before := read()
			response := request(http.MethodPatch, test.body)
			if response.Code != test.status {
				t.Fatalf("PATCH status %d want %d: %s", response.Code, test.status, response.Body)
			}
			unchanged := read()
			if unchanged.Revision != before.Revision || unchanged.Envelope.Desired["synced_lyrics"] != before.Envelope.Desired["synced_lyrics"] {
				t.Fatalf("rejected PATCH mutated metadata: before=%+v after=%+v", before, unchanged)
			}
		})
	}
	response = request(http.MethodPatch, `{"expected_revision":2,"changes":{"synced_lyrics":{"state":"explicit_empty"}}}`)
	if response.Code != http.StatusOK {
		t.Fatalf("explicit-empty PATCH status %d: %s", response.Code, response.Body)
	}
	var emptied result
	if err := json.Unmarshal(response.Body.Bytes(), &emptied); err != nil {
		t.Fatal(err)
	}
	for _, observed := range []result{emptied, read()} {
		field := observed.Envelope.Desired["synced_lyrics"]
		if observed.Revision != 3 || field.State != librarymetadata.StateExplicitEmpty || field.Value != nil || field.Authority != librarymetadata.AuthorityManual || field.Provenance.Kind != librarymetadata.ProvenanceManual {
			t.Fatalf("explicit-empty round trip=%+v", observed)
		}
	}

	// Changing the metadata edition must preserve the manual clear on this position.
	editionID := uuid.New()
	if _, err := db.ExecContext(t.Context(), `INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES(?,?,?,'Local edition')`, editionID, catalogdb.LocalProviderID, editionID.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), testpostgres.ManualBindingSQL("release", 1), catalogdb.LocalProviderID, editionID, releaseID); err != nil {
		t.Fatal(err)
	}
	store := persistence.NewSettingsRepository(db)
	registry := settings.New(store, nil)
	platform, err := registry.InitializePlatform(t.Context(), settings.Platform{GOOS: "linux", GOARCH: "amd64"})
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.CompleteSetup(t.Context()); err != nil {
		t.Fatal(err)
	}
	handler = HandlerWithDependencies(Dependencies{
		Setup: service.NewSetup(store, registry, platform, nil, nil), CatalogSettings: persistence.NewSetupManagerRepository(db),
		LibraryMetadata: service.NewLibraryMetadataService(persistence.NewLibraryRepository(db)),
	})
	metadataPath := path
	album := "/library/releases/" + releaseID.String() + "/metadata-edition"
	source := "/library/releases/" + releaseID.String() + "/metadata-source"
	position := album + "?position_id=" + positionID.String()
	pin := `{"provider_release_id":"` + editionID.String() + `"}`
	for _, step := range []struct {
		method, path, body string
		status             int
		contains           string
	}{
		{"PUT", "/settings/catalogs/local", `{"priority":1,"enabled":false}`, 204, ""},
		{"GET", "/settings/catalogs", "", 200, `"enabled":false`},
		{"GET", album, "", 200, `"disabled":true`},
		{"GET", "/library/releases/" + uuid.NewString() + "/metadata-source", "", 404, ""},
		{"PUT", album, pin, 204, ""},
		{"GET", source, "", 200, `"pinned":"` + editionID.String() + `"`},
		// The media settings transaction must leave both catalog_policy and
		// the album pin in metadata_edition intact.
		{"PUT", "/settings/media-providers", `{"lyrics":["lrclib"],"lyrics_mode":"synced","covers":["caa","apple_music"],"artist_images":["apple_music","wikimedia"],"refresh_hours":{"lrclib":168,"apple_music":168,"caa":168,"wikimedia":168}}`, 204, ""},
		{"GET", "/settings/catalogs", "", 200, `"enabled":false`},
		{"GET", position, "", 200, `"album_pin":"` + editionID.String() + `"`},
		{"PUT", position, pin, 409, ""},
		{"DELETE", album, "", 204, ""},
		{"GET", position, "", 200, `"disabled":true`},
	} {
		path = step.path
		response = request(step.method, step.body)
		if response.Code != step.status || !strings.Contains(response.Body.String(), step.contains) {
			t.Fatalf("%s %s: %d %s", step.method, path, response.Code, response.Body)
		}
	}
	path = metadataPath
	if got := read(); got.Revision != 3 || got.Envelope.Desired["synced_lyrics"].State != librarymetadata.StateExplicitEmpty {
		t.Fatalf("edition changed manual lyrics: %+v", got)
	}
}
