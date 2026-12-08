//go:build integration

package migrations_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestBaselineRollbackRefusesMusicBrainzEnrichmentAuthority(t *testing.T) {
	for _, test := range []struct {
		name    string
		settled bool
	}{
		{name: "pending"},
		{name: "settled", settled: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			db := testpostgres.OpenMigrated(t)
			source := uuid.New()
			err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				if _, err := tx.ExecContext(ctx, `SET LOCAL session_replication_role=replica`); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `INSERT INTO provider_musicbrainz_enrichment
					(provider_source_id,configuration_identity,predecessor_kind,predecessor_mbid,content_revision,settled_at)
					VALUES (?,'config','release',?,1,CASE WHEN ? THEN now() END)`, source, uuid.New(), test.settled)
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := migrations.RollbackLastGroup(ctx, db); err == nil {
				t.Fatal("rollback discarded enrichment authority")
			}
			var count int
			if err := db.NewRaw(`SELECT count(*) FROM provider_musicbrainz_enrichment WHERE provider_source_id=?`, source).Scan(ctx, &count); err != nil || count != 1 {
				t.Fatalf("retained enrichment rows = %d, %v", count, err)
			}
		})
	}
}
