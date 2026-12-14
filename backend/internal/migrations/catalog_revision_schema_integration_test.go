//go:build integration

package migrations_test

import (
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestCatalogRevisionWritersAreNotInSchema(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	var count int
	err := db.NewRaw(`SELECT count(*) FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace
		WHERE n.nspname='public' AND p.proname IN (
			'advance_catalog_edge_revision','advance_catalog_edge_revisions','maintain_catalog_edge_revision_owner',
			'advance_provider_layout_revisions','advance_release_track_edition_revisions',
			'advance_track_edition_revision','provision_track_edition_revision'
		)`).Scan(t.Context(), &count)
	if err != nil || count != 0 {
		t.Fatalf("found %d obsolete catalog revision routines: %v", count, err)
	}
}
