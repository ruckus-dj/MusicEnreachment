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

func TestPublicationInstallEndpointMigrationRefusesPendingPermits(t *testing.T) {
	for _, tt := range []struct {
		kind, legacyColumns, legacyValues string
	}{
		{"ordinary", "relative_path,receipt", "'album/track.flac','{}'"},
		{"prepared", "native_authorized,candidate_receipt,result_receipt", "true,'{}','{}'"},
	} {
		t.Run(tt.kind, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			db := testpostgres.Open(t)
			applyMigrationsThrough(t, db, sourceCleanupRetryNoMutationMigration)
			operation, position, release, track, epoch, generation, token := uuid.New(), uuid.New(), uuid.New(),
				uuid.New(), uuid.New(), uuid.New(), uuid.New()
			artist := uuid.New()
			if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				for _, statement := range []struct {
					query string
					args  []any
				}{
					{`INSERT INTO local_artist(id) VALUES (?)`, []any{artist}},
					{`INSERT INTO local_release(id,title) VALUES (?,'test release')`, []any{release}},
					{`INSERT INTO release_artist(release_id,position,artist_id) VALUES (?,0,?)`, []any{release, artist}},
					{`INSERT INTO local_track(id,title) VALUES (?,'test track')`, []any{track}},
					{`INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,0)`, []any{position, release, track}},
					{`INSERT INTO operation(id,kind,state,stage,input_snapshot) VALUES
						(?,'publish_track_v1','queued','queued',jsonb_build_object('version',1,'position_id',?::text,'output_epoch',?::text,'intent_kind','audio'))`, []any{operation, position, epoch}},
					{`INSERT INTO track_publication_attempt(operation_id,position_id,epoch,candidate_generation,intent_kind,phase,frozen_inputs,namespace_manifest)
						VALUES (?,?,?,?,'audio','queued','{}','{}')`, []any{operation, position, epoch, generation}},
				} {
					if _, err := tx.ExecContext(ctx, statement.query, statement.args...); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			table := "publication_" + tt.kind + "_install_permit"
			insertPrefix := `INSERT INTO ` + table + ` (token,operation_id,position_id,epoch,candidate_generation,
				application_attempt,river_job_id,river_attempt,claim_uuid,boot_uuid,delivery_token,` + tt.legacyColumns
			valuePrefix := ` VALUES (?,?,?,?,?,1,1,1,?,?,'delivery',` + tt.legacyValues
			args := []any{token, operation, position, epoch, generation, uuid.New(), uuid.New()}
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec(insertPrefix+`)`+valuePrefix+`)`, args...)
			if err := migrations.Apply(ctx, db); err == nil || !strings.Contains(err.Error(), "cannot migrate unresolved publication installations") {
				t.Fatalf("migration with unresolved permit = %v", err)
			}
			if columnExists(t, db, table, "install_scope") {
				t.Fatal("refused migration left a partial schema")
			}
			exec(`DELETE FROM `+table+` WHERE token=?`, token)
			if err := migrations.Apply(ctx, db); err != nil {
				t.Fatal(err)
			}
			scope := `{"Root":"/output","Target":{"PositionID":"` + position.String() + `","CanonicalKey":"album/track.flac","RelativePath":"album/track.flac"}}`
			exec(insertPrefix+`,install_scope)`+valuePrefix+`,?::jsonb)`, append(args, scope)...)
			if _, err := migrations.RollbackLastGroup(ctx, db); err == nil || !strings.Contains(err.Error(), "cannot discard unresolved publication installation endpoints") {
				t.Fatalf("rollback with unresolved permit = %v", err)
			}
			exec(`UPDATE `+table+` SET automatic_recovery_rearmed=true WHERE token=?`, token)
			if _, err := db.ExecContext(ctx, `UPDATE `+table+` SET automatic_recovery_rearmed=false WHERE token=?`, token); err == nil {
				t.Fatal("consumed automatic rearm budget was reset")
			}
			if _, err := db.ExecContext(ctx, `UPDATE `+table+` SET river_attempt=2 WHERE token=?`, token); err == nil {
				t.Fatal("receipt became mutable after consuming the rearm budget")
			}
			if _, err := migrations.RollbackLastGroup(ctx, db); err == nil || !strings.Contains(err.Error(), "cannot discard a consumed automatic native publication recovery budget") {
				t.Fatalf("rollback with consumed rearm budget = %v", err)
			}
			var pending int
			if err := db.NewRaw(`SELECT count(*) FROM publication_install_endpoint WHERE operation_id=?`, operation).Scan(ctx, &pending); err != nil || pending != 3 {
				t.Fatalf("endpoint custody after refusal = %d, %v", pending, err)
			}
			exec(`DELETE FROM `+table+` WHERE token=?`, token)
			group, err := migrations.RollbackLastGroup(ctx, db)
			if err != nil {
				t.Fatal(err)
			}
			assertMigrationGroup(t, group, []string{publicationInstallEndpointsMigration, publicationNativeRecoveryRearmMigration, mandatoryArtistSearchBudgetMigration, mandatoryArtistSearchReceiptMigration, coverArtOriginalRequestBudgetMigration, coverArtOriginalRequestProgressMigration, coverArtArchiveResumeGenerationMigration, releaseArtworkContinuationMigration, coverArtOriginalLastFailureMigration, publicationResultReceiptMigration, publicationReconciliationRequiresCurrentMigration, musicBrainzBindingEligibilityMigration, trackEditionRevisionMigration, catalogEdgeRevisionMigration, providerLayoutRevisionMigration, musicBrainzGraphRevisionMigration, musicBrainzEvidenceRevisionMigration, lookupOutcomeMigration, providerDeliveryResultMigration, operationDiagnosticRevisionMigration, matchingWakeGenerationMigration, matchingDeliveryClaimMigration}, "rolled back migrations")
		})
	}
}
