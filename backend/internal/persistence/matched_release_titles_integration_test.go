//go:build integration

package persistence

import (
	"encoding/json"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

func TestRestoreMatchedReleaseTitlesPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture := prepareBoundPublicationProvider(t, preparePublicationResultFixture(t))
	db := fixture.f.db
	if _, err := db.ExecContext(ctx, `UPDATE provider_source_entity
		SET fields=fields || '{"disambiguation":" baby punk version "}',
			field_evidence=field_evidence || '{"disambiguation":{"authority":3,"fetch_order":1}}'
		WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, fixture.source.ID, fixture.releaseKey); err != nil {
		t.Fatal(err)
	}
	// The join must distinguish a local name from a matched copy even when
	// both are identical to the accepted title.
	if _, err := db.ExecContext(ctx, `UPDATE local_release SET title='Release',metadata='{}' WHERE id=?`, fixture.release); err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		if err := RestoreMatchedReleaseTitles(ctx, db); err != nil {
			t.Fatal(err)
		}
		var title string
		if err := db.NewRaw("SELECT title FROM local_release WHERE id=?", fixture.release).Scan(ctx, &title); err != nil || title != want {
			t.Fatalf("restored title %q, want %q, error %v", title, want, err)
		}
	}
	check("Release")
	if _, err := db.ExecContext(ctx, `UPDATE local_release SET metadata=jsonb_build_object('automatic_matching',
		jsonb_build_object('source_id',?::uuid,'source_entity_id',?::text)) WHERE id=?`, fixture.source.ID, fixture.releaseKey, fixture.release); err != nil {
		t.Fatal(err)
	}
	check("Release (baby punk version)")
	page, err := NewLibraryRepository(db).ReadLibraryReleases(ctx, LibraryCatalogRequest{Query: "baby punk", Limit: 10, Publication: "all", Availability: "all"})
	if err != nil || len(page.Items) != 1 || page.Items[0].LibraryRelease == nil || page.Items[0].LibraryRelease.Title != "Release (baby punk version)" {
		t.Fatalf("search result %+v, %v", page.Items, err)
	}
	refresh := boundPublicationProviderRefresh(t, ctx, fixture, "Release")
	entity := &refresh.Graph.Entities[0]
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(entity.Fields, &fields); err != nil {
		t.Fatal(err)
	}
	fields["disambiguation"] = json.RawMessage(`"Remaster"`)
	entity.FieldEvidence["disambiguation"] = catalogdb.FieldEvidence{Authority: 3}
	entity.Fields, err = json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.cache.ApplySuccessfulResponse(ctx, refresh); err != nil {
		t.Fatal(err)
	}
	refreshBoundPublicationProvider(t, ctx, fixture, "Corrected")
	var title string
	if err := db.NewRaw("SELECT title FROM local_release WHERE id=?", fixture.release).Scan(ctx, &title); err != nil || title != "Corrected (Remaster)" {
		t.Fatalf("refreshed title %q, error %v", title, err)
	}
}
