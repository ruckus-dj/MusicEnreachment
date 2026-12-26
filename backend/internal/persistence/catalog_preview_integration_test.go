//go:build integration

package persistence

import (
	"testing"

	"github.com/google/uuid"
)

// Exercise the SQL join from CURRENT to the configured source's accepted
// release tracks while the saved album edition belongs to another catalog.
func TestPreviewCatalogPrioritiesPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	base := preparePublicationResultFixture(t)
	repo := NewSetupManagerRepository(base.db)
	if committed, err := repo.CommitPublicationResult(ctx, base.guard, publicationResultForFixture(base)); err != nil || !committed {
		t.Fatalf("establish CURRENT publication = %v, %v", committed, err)
	}
	f := prepareBoundPublicationProvider(t, base)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := base.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO app_setting(setting_name,setting_value)
		VALUES ('musicbrainz_mode','self-hosted'),('musicbrainz_base_url',?)
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`, pendingGraphMusicBrainzWebsite)
	local := bindAlbumReviewLocalEdition(t, f)
	exec(`INSERT INTO metadata_edition(release_id,provider_id,provider_release_id,pinned,admitted)
		VALUES (?,?,?,false,true)`, f.release, localProviderID, local)
	var mb uuid.UUID
	if err := base.db.NewRaw(`SELECT provider_release_id FROM provider_local_release
		WHERE local_release_id=? AND provider_id=?`, f.release, f.source.ProviderID).Scan(ctx, &mb); err != nil {
		t.Fatal(err)
	}

	state := func() string {
		t.Helper()
		var snapshot string
		if err := base.db.NewRaw(`SELECT jsonb_build_array(r.matching_review,
			(SELECT jsonb_agg(e ORDER BY e.position_id) FROM metadata_edition e WHERE e.release_id=r.id),
			(SELECT to_jsonb(p) FROM track_publication p WHERE p.position_id=?),
			(SELECT to_jsonb(q) FROM publication_reconciliation_request q WHERE q.position_id=? AND q.output_epoch=?),
			(SELECT count(*) FROM operation), (SELECT count(*) FROM river_job))::text
			FROM local_release r WHERE r.id=?`, f.position, f.position, base.guard.Epoch, f.release).Scan(ctx, &snapshot); err != nil {
			t.Fatal(err)
		}
		return snapshot
	}
	read := func() (CatalogPriorityAlbum, string) {
		t.Helper()
		before := state()
		result, err := repo.PreviewCatalogPriorities(ctx)
		if err != nil || result.Token == "" || len(result.Albums) != 1 {
			t.Fatalf("preview = %+v, %v", result, err)
		}
		if state() != before {
			t.Fatal("preview changed album, publication or job state")
		}
		return result.Albums[0], result.Token
	}
	preview := func(covered int) string {
		t.Helper()
		album, token := read()
		if album.ReleaseID != f.release || album.Current == nil || album.Current.ProviderReleaseID != local ||
			album.Proposed == nil || album.Proposed.ProviderReleaseID != mb || album.Coverage == nil ||
			*album.Coverage != (CatalogPriorityCoverage{Covered: covered, Total: 1}) {
			t.Fatalf("album %v current=%+v proposed=%+v coverage=%+v reason=%s, want Local to MB with %d/1",
				album.ReleaseID, album.Current, album.Proposed, album.Coverage, album.Reason, covered)
		}
		return token
	}

	token := preview(1)
	if preview(1) != token {
		t.Fatal("unchanged preview produced a different token")
	}
	if err := repo.SetCatalogPolicy(ctx, "musicbrainz", 5, true); err != nil {
		t.Fatal(err)
	}
	updated := preview(1)
	if updated == token {
		t.Fatal("priority change with the same candidate retained the token")
	}
	generation := uuid.New()
	exec(`UPDATE track_publication SET generation=? WHERE position_id=?`, generation, f.position)
	if preview(1) == updated {
		t.Fatal("new CURRENT generation retained the token")
	}
	exec(`UPDATE metadata_edition SET pinned=true WHERE release_id=?`, f.release)
	if pinned, _ := read(); pinned.Reason != "fixed" {
		t.Fatalf("album pin ignored: %+v", pinned)
	}
	exec(`UPDATE metadata_edition SET pinned=false WHERE release_id=?`, f.release)
	if err := repo.SetMetadataEdition(ctx, f.release, f.position, local); err != nil {
		t.Fatal(err)
	}
	if pinned, _ := read(); pinned.PinnedPositions != 1 || pinned.Reason != "change" {
		t.Fatalf("position pin treated as an album pin: %+v", pinned)
	}
	exec(`UPDATE provider_source_release_track SET present=false
		WHERE provider_source_id=? AND release_id=?`, f.source.ID, mb)
	preview(1) // The live Local pin outranks the missing MusicBrainz position.
	if err := repo.SetMetadataEdition(ctx, f.release, f.position, uuid.Nil); err != nil {
		t.Fatal(err)
	}
	missing := preview(0)
	exec(`UPDATE provider_source_entity SET content_revision=content_revision+1
		WHERE provider_source_id=? AND entity_kind='artist'`, f.source.ID)
	if preview(0) == missing {
		t.Fatal("album artist revision retained the preview token")
	}
	for _, code := range []string{"musicbrainz", "local"} {
		if err := repo.SetCatalogPolicy(ctx, code, 5, false); err != nil {
			t.Fatal(err)
		}
	}
	if disabled, _ := read(); disabled.Reason != "unavailable" || disabled.Current == nil || disabled.Current.ProviderReleaseID != local {
		t.Fatalf("disabled catalogs must preserve the admitted edition: %+v", disabled)
	}
	seedLocalNoopAuthority(t, ctx, base.db, base.guard.Epoch, f.position, generation)
	if manual, _ := read(); manual.Reason != "fixed" {
		t.Fatalf("manual source ignored: %+v", manual)
	}
	exec(`UPDATE publication_namespace_state SET output_epoch=? WHERE singleton`, uuid.New())
	if result, err := repo.PreviewCatalogPriorities(ctx); err != nil || len(result.Albums) != 0 {
		t.Fatalf("old epoch included: %+v, %v", result, err)
	}
}
