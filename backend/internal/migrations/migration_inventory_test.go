package migrations

import (
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"strings"
	"testing"
)

var migrationFilename = regexp.MustCompile(`^(\d+)_([a-z0-9_]+)\.tx\.(up|down)\.sql$`)

// Bun identifies migrations by the numeric prefix, not by the descriptive
// suffix. Keep the embedded inventory to one logical migration per prefix so
// Discovery cannot silently overwrite a migration.
func TestEmbeddedMigrationInventoryHasUniquePrefixesAndUpDownPairs(t *testing.T) {
	type pair struct {
		stem       string
		directions map[string]string
	}
	pairs := make(map[string]*pair)
	err := fs.WalkDir(files, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || !strings.HasSuffix(name, ".sql") {
			return nil
		}
		base := path.Base(name)
		matches := migrationFilename.FindStringSubmatch(base)
		if matches == nil {
			return fmt.Errorf("unexpected embedded migration filename %q", base)
		}
		prefix, stem, direction := matches[1], matches[2], matches[3]
		migration, ok := pairs[prefix]
		if !ok {
			migration = &pair{stem: stem, directions: make(map[string]string)}
			pairs[prefix] = migration
		} else if migration.stem != stem {
			return fmt.Errorf("migration prefix %s is shared by %q and %q", prefix, migration.stem, stem)
		}
		if previous, exists := migration.directions[direction]; exists {
			return fmt.Errorf("duplicate %s migration for prefix %s: %q and %q", direction, prefix, previous, base)
		}
		migration.directions[direction] = base
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	expected := map[string]string{
		"20261212000100": "baseline",
		"20261212000200": "automatic_album_position",
		"20261212000300": "first_lyrics_position_result",
		"20261212000400": "automatic_album_coordination",
		"20261212000500": "prepared_publication_install",
		"20261212000600": "ordinary_publication_install",
		"20261212000700": "genre_catalog_refresh_lifecycle",
		"20261213000100": "operation_delivery_diagnostic",
		"20261213000200": "source_analysis_artifact_version",
		"20261213000300": "publication_workspace",
		"20261213000400": "publication_workspace_bootstrap",
		"20261213000500": "publication_workspace_cleanup",
		"20261213000600": "source_cleanup_retry_no_mutation",
		"20261213000700": "publication_install_endpoints",
		"20261213000800": "publication_native_recovery_rearm",
		"20261213000900": "mandatory_artist_search_budget",
		"20261213001000": "mandatory_artist_search_receipt",
		"20261213001100": "cover_art_original_request_budget",
		"20261213001200": "cover_art_original_request_progress",
		"20261213001300": "cover_art_archive_resume_generation",
		"20261213001400": "release_artwork_continuation",
		"20261213001500": "cover_art_original_last_failure",
		"20261213001600": "publication_result_receipt",
		"20261214000100": "publication_reconciliation_requires_current",
		"20261214000200": "musicbrainz_binding_eligibility",
		"20261214000300": "track_edition_revision",
		"20261214000400": "catalog_edge_revision",
		"20261214000500": "provider_layout_revision",
		"20261214000600": "musicbrainz_graph_revision",
		"20261214000700": "musicbrainz_evidence_revision",
		"20261214000800": "lookup_outcome",
		"20261214000900": "provider_delivery_result",
		"20261214001000": "operation_diagnostic_revision",
		"20261214001100": "matching_wake_generation",
		"20261214001200": "matching_delivery_claim",
		"20261214001300": "discography_receipt_count",
	}
	if len(pairs) != len(expected) {
		t.Fatalf("found %d embedded migrations; want %d", len(pairs), len(expected))
	}
	for prefix, stem := range expected {
		if pairs[prefix] == nil || pairs[prefix].stem != stem {
			t.Errorf("missing embedded migration %s_%s", prefix, stem)
		}
	}
	for prefix, migration := range pairs {
		if len(migration.directions) != 2 || migration.directions["up"] == "" || migration.directions["down"] == "" {
			t.Errorf("migration prefix %s (%s) must have exactly one up and one down file; got %#v", prefix, migration.stem, migration.directions)
		}
	}
}
