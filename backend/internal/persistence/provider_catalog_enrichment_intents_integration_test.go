//go:build integration

package persistence

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestMusicBrainzEnrichmentIntentRevisionAndRollback(t *testing.T) {
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	repo := NewProviderCacheRepository(db)
	provider := Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := repo.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "test", Endpoint: "https://example.test", ConfigurationIdentity: "config"}
	if err := repo.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	mbid := uuid.New()
	record := func(revision int64, renew, rollback bool) error {
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if err := recordMusicBrainzEnrichmentIntentTx(ctx, tx, source.ID, "config", musicBrainzEnrichmentRelease, mbid, revision, renew); err != nil {
				return err
			}
			if rollback {
				return errors.New("rollback")
			}
			return nil
		})
	}
	if err := record(1, false, true); err == nil {
		t.Fatal("expected rollback")
	}
	var count int
	if err := db.NewRaw(`SELECT count(*) FROM provider_musicbrainz_enrichment`).Scan(ctx, &count); err != nil || count != 0 {
		t.Fatalf("rolled-back intent count = %d: %v", count, err)
	}
	if err := record(1, false, false); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_musicbrainz_enrichment SET next_offset=7, settled_at=now()`); err != nil {
		t.Fatal(err)
	}
	if err := record(1, false, false); err != nil {
		t.Fatal(err)
	}
	var revision int64
	var offset int
	var settled sql.NullTime
	check := func() {
		t.Helper()
		if err := db.NewRaw(`SELECT content_revision,next_offset,settled_at FROM provider_musicbrainz_enrichment`).Scan(ctx, &revision, &offset, &settled); err != nil {
			t.Fatal(err)
		}
	}
	check()
	if revision != 1 || offset != 7 || !settled.Valid {
		t.Fatalf("replay changed settled cursor: revision=%d offset=%d settled=%v", revision, offset, settled.Valid)
	}
	if err := record(2, false, false); err != nil {
		t.Fatal(err)
	}
	check()
	if revision != 2 || offset != 0 || settled.Valid {
		t.Fatalf("new revision did not reset cursor: revision=%d offset=%d settled=%v", revision, offset, settled.Valid)
	}
	if err := record(1, true, false); err != nil {
		t.Fatal(err)
	}
	check()
	if revision != 2 || offset != 0 || settled.Valid {
		t.Fatal("older revision changed cursor")
	}
}
