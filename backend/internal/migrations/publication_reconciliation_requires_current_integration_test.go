//go:build integration

package migrations_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestPublicationReconciliationRequiresCurrentMigration(t *testing.T) {
	t.Parallel()
	db := testpostgres.Open(t)
	ctx := t.Context()
	applyMigrationsThrough(t, db, publicationResultReceiptMigration)

	var epoch uuid.UUID
	if err := db.NewRaw(`SELECT output_epoch FROM publication_namespace_state`).Scan(ctx, &epoch); err != nil {
		t.Fatal(err)
	}
	artist, release, track := uuid.New(), uuid.New(), uuid.New()
	legacyPosition, latentPosition := uuid.New(), uuid.New()
	const insertRequest = `INSERT INTO publication_reconciliation_request
		(output_epoch,position_id,requested_generation) VALUES (?,?,?)`
	const insertDirtyScope = `INSERT INTO publication_reconciliation_dirty_scope
		(output_epoch,position_id,scope,generation) VALUES (?,?,'musicbrainz_metadata',?)`
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		for _, seed := range []struct {
			query string
			args  []any
		}{
			{`INSERT INTO local_artist(id) VALUES (?)`, []any{artist}},
			{`INSERT INTO local_release(id,title) VALUES (?,'release')`, []any{release}},
			{`INSERT INTO release_artist(release_id,position,artist_id) VALUES (?,0,?)`, []any{release, artist}},
			{`INSERT INTO local_track(id,title) VALUES (?,'track')`, []any{track}},
			{`INSERT INTO release_track(id,release_id,track_id,medium,position) VALUES (?,?,?,0,0),(?,?,?,0,1)`,
				[]any{legacyPosition, release, track, latentPosition, release, track}},
			{insertRequest, []any{epoch, legacyPosition, 3}},
			{insertDirtyScope, []any{epoch, legacyPosition, 3}},
		} {
			if _, err := tx.ExecContext(ctx, seed.query, seed.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed legacy reconciliation: %v", err)
	}
	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(insertRequest, epoch, latentPosition, 2)

	assertRequiresCurrent := func(position uuid.UUID, want bool) {
		t.Helper()
		var got bool
		if err := db.NewRaw(`SELECT requires_current FROM publication_reconciliation_request
			WHERE output_epoch=? AND position_id=?`, epoch, position).Scan(ctx, &got); err != nil || got != want {
			t.Fatalf("requires_current for %s = %t, %v; want %t", position, got, err, want)
		}
	}
	assertRequiresCurrent(legacyPosition, false)
	assertRequiresCurrent(latentPosition, false)

	assertRequest := func(position uuid.UUID, requested, reconciled, dirtyGeneration int) {
		t.Helper()
		var gotRequested, gotReconciled, gotDirtyGeneration int
		err := db.NewRaw(`SELECT r.requested_generation,r.reconciled_generation,COALESCE(s.generation,0)
			FROM publication_reconciliation_request r
			LEFT JOIN publication_reconciliation_dirty_scope s USING (output_epoch,position_id)
			WHERE r.output_epoch=? AND r.position_id=?`, epoch, position).
			Scan(ctx, &gotRequested, &gotReconciled, &gotDirtyGeneration)
		if err != nil || gotRequested != requested || gotReconciled != reconciled || gotDirtyGeneration != dirtyGeneration {
			t.Fatalf("request for %s = (%d, %d, %d), %v; want (%d, %d, %d)",
				position, gotRequested, gotReconciled, gotDirtyGeneration, err, requested, reconciled, dirtyGeneration)
		}
	}
	assertRollbackRefused := func(reason string) {
		t.Helper()
		if _, err := migrations.RollbackLastGroup(ctx, db); err == nil ||
			!strings.Contains(err.Error(), "cannot discard pending publication reconciliation that requires a current publication") {
			t.Fatalf("rollback with %s = %v; want a refusal", reason, err)
		}
		assertRequiresCurrent(latentPosition, true)
		var history int
		if err := db.NewRaw(`SELECT count(*) FROM bun_migrations WHERE name=?`, publicationReconciliationRequiresCurrentMigration).
			Scan(ctx, &history); err != nil || history != 1 {
			t.Fatalf("migration history after refusal = %d, %v; want one row", history, err)
		}
	}

	exec(`UPDATE publication_reconciliation_request SET requires_current=true WHERE output_epoch=? AND position_id=?`,
		epoch, latentPosition)
	assertRollbackRefused("an outstanding generation")
	assertRequest(latentPosition, 2, 0, 0)

	exec(`UPDATE publication_reconciliation_request SET reconciled_generation=requested_generation
		WHERE output_epoch=? AND position_id=?`, epoch, latentPosition)
	exec(insertDirtyScope, epoch, latentPosition, 2)
	assertRollbackRefused("a retained dirty scope alone")
	assertRequest(latentPosition, 2, 2, 2)

	exec(`DELETE FROM publication_reconciliation_dirty_scope WHERE output_epoch=? AND position_id=?`, epoch, latentPosition)
	group, err := migrations.RollbackLastGroup(ctx, db)
	if err != nil {
		t.Fatalf("rollback after settlement: %v", err)
	}
	assertMigrationGroup(t, group, []string{publicationReconciliationRequiresCurrentMigration, musicBrainzBindingEligibilityMigration, trackEditionRevisionMigration, catalogEdgeRevisionMigration, providerLayoutRevisionMigration, musicBrainzGraphRevisionMigration, musicBrainzEvidenceRevisionMigration, lookupOutcomeMigration, providerDeliveryResultMigration, operationDiagnosticRevisionMigration, matchingWakeGenerationMigration, matchingDeliveryClaimMigration}, "rolled back")
	if columnExists(t, db, "publication_reconciliation_request", "requires_current") {
		t.Fatal("requires_current remains after rollback")
	}
	assertRequest(latentPosition, 2, 2, 0)
	assertRequest(legacyPosition, 3, 0, 3)
}
