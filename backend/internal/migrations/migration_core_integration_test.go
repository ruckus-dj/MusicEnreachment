//go:build integration

package migrations_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/ruckus/MusicEnreachment/backend/internal/testpostgres"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/migrate"
)

const initialSchemaMigration = "20261127000600"

const scanPipelineMigration = "20261129000000"

const incomingGroupLocationScopeMigration = "20261130000000"

const publicationPreparedLyricsMigration = "20261201000000"

const publicationAlbumHandoffMigration = "20261201010000"

const publicationLyricsLookupMigration = "20261202000000"

const publicationAlbumArtworkMigration = "20261202010000"

const operationChangeNotificationsMigration = "20261202020000"
const dataChangeNotificationsMigration = "20261202030000"
const coverArtArchiveFrontLinkMigration = "20261203000000"
const publicationCoverDerivativeMigration = "20261203010000"
const publicationPreparedCandidateMigration = "20261203020000"
const operationCompletionReceiptMigration = "20261203030000"
const coverArtArchiveResumeMigration = "20261203050000"
const artistPhotoAppleMusicMigration = "20261203060000"
const releaseFrontAppleMusicMigration = "20261203070000"
const publicationCleanupHoldWaitMigration = "20261204120000"
const providerSourceEntityChangeMigration = "20261204130000"
const libraryRecordingSearchResultMigration = "20261204140000"
const artistDiscographyCheckpointMigration = "20261204141000"
const artistDiscographyMembershipMigration = "20261204143000"
const artistLookupOperationMigration = "20261204144000"
const matchingCanonicalDependenciesMigration = "20261204145000"
const musicBrainzEnrichmentMigration = "20261205120000"
const musicBrainzTTLCooldownMigration = "20261205130000"

var currentMigrationNames = []string{
	initialSchemaMigration, scanPipelineMigration, incomingGroupLocationScopeMigration,
	publicationPreparedLyricsMigration, publicationAlbumHandoffMigration, publicationLyricsLookupMigration,
	publicationAlbumArtworkMigration, operationChangeNotificationsMigration, dataChangeNotificationsMigration,
	coverArtArchiveFrontLinkMigration, publicationCoverDerivativeMigration, publicationPreparedCandidateMigration,
	operationCompletionReceiptMigration, coverArtArchiveResumeMigration,
	artistPhotoAppleMusicMigration, releaseFrontAppleMusicMigration, publicationCleanupHoldWaitMigration,
	providerSourceEntityChangeMigration, libraryRecordingSearchResultMigration, artistDiscographyCheckpointMigration,
	artistDiscographyMembershipMigration,
	artistLookupOperationMigration, matchingCanonicalDependenciesMigration, musicBrainzEnrichmentMigration, musicBrainzTTLCooldownMigration,
}

func TestScanPipelineMigrationUpgradesExistingSchemaAndRollsBackSeparately(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.Open(t)
	baseline := migrate.NewMigrations()
	baseline.Add(loadMigrations(t).Sorted()[0])
	migrator := migrate.NewMigrator(db, baseline, migrate.WithMarkAppliedOnSuccess(true))
	if err := migrator.Init(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := migrator.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	if relationName(t, db, "scan_pipeline_run") == nil {
		t.Fatal("upgrade did not create the scan pipeline table")
	}
	if relationName(t, db, "incoming_group_member_location_location_idx") == nil {
		t.Fatal("upgrade did not create the scoped invalidation index")
	}
	group, err := migrations.RollbackLastGroup(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	assertMigrationGroup(t, group, currentMigrationNames[1:], "rolled back upgrade")
	if relationName(t, db, "scan_pipeline_run") != nil || relationName(t, db, "incoming_group_member_location_location_idx") != nil ||
		relationName(t, db, "publication_lyrics_lookup") != nil ||
		relationName(t, db, "publication_source_cleanup_hold_wait") != nil ||
		relationName(t, db, "operation") == nil || columnExists(t, db, "track_publication_attempt", "prepared_lyrics") ||
		columnExists(t, db, "publication_automatic_album", "album_delivery") ||
		columnExists(t, db, "publication_source_cleanup_request", "waiting_for_analysis") {
		t.Fatal("rollback should remove only the additive schema")
	}
}

func TestCurrentMigrationsApplyIdempotentlyAndRollbackAsOneGroup(t *testing.T) {
	t.Parallel()
	db := testpostgres.Open(t)
	testpostgres.Reset(t, db)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `CREATE TABLE river_job (id bigint PRIMARY KEY, state text NOT NULL, kind text NOT NULL DEFAULT 'fixture')`); err != nil {
		t.Fatalf("create River-owned table fixture: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO river_job(id,state) VALUES(1,'available')`); err != nil {
		t.Fatalf("insert River-owned row: %v", err)
	}
	collection := loadMigrations(t)
	assertMigrationInventory(t, collection, currentMigrationNames)

	migrator := migrate.NewMigrator(db, collection, migrate.WithMarkAppliedOnSuccess(true))
	if err := migrator.Init(ctx); err != nil {
		t.Fatalf("initialize baseline migrations: %v", err)
	}
	group, err := migrator.Migrate(ctx)
	if err != nil {
		t.Fatalf("apply baseline migrations: %v", err)
	}
	assertMigrationGroup(t, group, currentMigrationNames, "applied")
	assertCurrentSchema(t, db)
	if group, err = migrator.Migrate(ctx); err != nil || group == nil || len(group.Migrations) != 0 {
		t.Fatalf("reapplying baseline schema = %#v, %v; want an empty migration group", group, err)
	}

	rolledBack, err := migrations.RollbackLastGroup(ctx, db)
	if err != nil {
		t.Fatalf("rollback clean baseline migration group: %v", err)
	}
	assertMigrationGroup(t, rolledBack, currentMigrationNames, "rolled back")
	for _, table := range []string{"scan_pipeline_run", "scan_pipeline_analysis"} {
		if relationName(t, db, table) != nil {
			t.Errorf("scan attribution table %s remains after rollback", table)
		}
	}
	for _, table := range []string{"app_setting", "operation", "source_root", "media_metadata_result", "release_track", "publication_manual_lyrics_receipt", "publication_lyrics_lookup", "publication_cover_derivative", "collection", "collection_artist", "collection_release"} {
		if relationName(t, db, table) != nil {
			t.Errorf("application table %s remains after baseline rollback", table)
		}
	}
	var riverState string
	if err := db.NewRaw(`SELECT state FROM river_job WHERE id=1`).Scan(ctx, &riverState); err != nil || riverState != "available" {
		t.Fatalf("River data after clean rollback = %q, %v; want unchanged", riverState, err)
	}

	group, err = migrator.Migrate(ctx)
	if err != nil {
		t.Fatalf("reapply baseline migrations after rollback: %v", err)
	}
	assertMigrationGroup(t, group, currentMigrationNames, "reapplied")
	assertCurrentSchema(t, db)
}

func TestPublicationAlbumHandoffMigrationRefusesPendingWork(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.Open(t)
	prior := migrate.NewMigrations()
	for _, migration := range loadMigrations(t).Sorted() {
		if migration.Name == publicationAlbumHandoffMigration {
			break
		}
		prior.Add(migration)
	}
	migrator := migrate.NewMigrator(db, prior, migrate.WithMarkAppliedOnSuccess(true))
	if err := migrator.Init(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := migrator.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	// Exercise the historical rollback against the schema immediately before
	// M02.4 retires the discography owner.
	historical := migrate.NewMigrations()
	for _, migration := range loadMigrations(t).Sorted() {
		if migration.Name == musicBrainzEnrichmentMigration {
			break
		}
		historical.Add(migration)
	}
	if _, err := migrate.NewMigrator(db, historical, migrate.WithMarkAppliedOnSuccess(true)).Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	id, delivery, owner := uuid.New(), uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		// Only the pending request matters to the rollback guard. Don't build
		// a full matching receipt just to give this row its foreign key.
		if _, err := tx.ExecContext(ctx, `SET LOCAL session_replication_role=replica`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO publication_automatic_album
			(apply_operation_id,output_epoch,release_id,scope,album_delivery,discography_owner)
			VALUES (?,?,?,'[{}]',?,?)`, id, uuid.New(), uuid.New(), delivery, owner)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	_, err := migrations.RollbackLastGroup(ctx, db)
	if err == nil || !strings.Contains(err.Error(), "finish pending automatic album work before rolling back") {
		t.Fatalf("rollback with a provider-owned request = %v; want a refusal", err)
	}
	var retainedDelivery, retainedOwner uuid.UUID
	err = db.NewRaw(`SELECT album_delivery,discography_owner FROM publication_automatic_album WHERE apply_operation_id=?`, id).
		Scan(ctx, &retainedDelivery, &retainedOwner)
	if err != nil || retainedDelivery != delivery || retainedOwner != owner {
		t.Fatalf("rollback changed the delivery or owner: %s %s, %v", retainedDelivery, retainedOwner, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE publication_automatic_album SET artwork_job_id=1 WHERE apply_operation_id=?`, id); err == nil {
		t.Fatal("automatic album accepted simultaneous discography and artwork owners")
	}
	if _, err := db.ExecContext(ctx, `UPDATE publication_automatic_album SET discography_owner=NULL,artwork_job_id=1
		WHERE apply_operation_id=?`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := migrations.RollbackLastGroup(ctx, db); err == nil {
		t.Fatal("rollback discarded a retained cover job handoff")
	}
	var artworkJobID int64
	if err := db.NewRaw(`SELECT artwork_job_id FROM publication_automatic_album WHERE apply_operation_id=?`, id).Scan(ctx, &artworkJobID); err != nil || artworkJobID != 1 {
		t.Fatalf("rollback changed the artwork job owner: %d, %v", artworkJobID, err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM publication_automatic_album WHERE apply_operation_id=?`, id); err != nil {
		t.Fatal(err)
	}
	group, err := migrations.RollbackLastGroup(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	assertMigrationGroup(t, group, []string{
		publicationAlbumHandoffMigration, publicationLyricsLookupMigration, publicationAlbumArtworkMigration,
		operationChangeNotificationsMigration, dataChangeNotificationsMigration, coverArtArchiveFrontLinkMigration,
		publicationCoverDerivativeMigration, publicationPreparedCandidateMigration,
		operationCompletionReceiptMigration, coverArtArchiveResumeMigration,
		artistPhotoAppleMusicMigration, releaseFrontAppleMusicMigration, publicationCleanupHoldWaitMigration,
		providerSourceEntityChangeMigration, libraryRecordingSearchResultMigration, artistDiscographyCheckpointMigration,
		artistDiscographyMembershipMigration,
		artistLookupOperationMigration, matchingCanonicalDependenciesMigration,
	}, "rolled back album handoffs and lyrics lookup")
}

func TestUnsafeBaselineRollbackIsAtomic(t *testing.T) {
	t.Parallel()
	db := testpostgres.Open(t)
	testpostgres.Reset(t, db)
	ctx := context.Background()
	collection := loadMigrations(t)
	assertMigrationInventory(t, collection, currentMigrationNames)
	migrator := migrate.NewMigrator(db, collection, migrate.WithMarkAppliedOnSuccess(true))
	if err := migrator.Init(ctx); err != nil {
		t.Fatalf("initialize baseline migrations: %v", err)
	}
	if _, err := migrator.Migrate(ctx); err != nil {
		t.Fatalf("apply baseline migrations: %v", err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE river_job (id bigint PRIMARY KEY, state text NOT NULL, kind text NOT NULL DEFAULT 'fixture')`); err != nil {
		t.Fatalf("create River-owned table fixture: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO river_job(id,state) VALUES(1,'available')`); err != nil {
		t.Fatalf("insert River-owned row: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value) VALUES('rollback-guard','preserve')`); err != nil {
		t.Fatalf("insert rollback-guard data: %v", err)
	}
	artistID := uuid.New()
	if _, err := db.NewRaw(`INSERT INTO local_artist(id,name,metadata) VALUES(?,?,?::jsonb)`, artistID, "Rollback Guard Artist", `{"local_metadata":{"version":1,"scope":"artist","desired":{"genre":{"state":"explicit_empty","authority":"manual","provenance":{"kind":"manual"}}}}}`).Exec(ctx); err != nil {
		t.Fatalf("insert edited local artist: %v", err)
	}
	statusBefore, err := migrator.MigrationsWithStatus(ctx)
	if err != nil {
		t.Fatalf("read migration status before unsafe rollback: %v", err)
	}
	var schemaTablesBefore int
	if err := db.NewRaw(`SELECT count(*) FROM information_schema.tables WHERE table_schema='public'`).Scan(ctx, &schemaTablesBefore); err != nil {
		t.Fatalf("count application tables before unsafe rollback: %v", err)
	}
	if _, err := migrations.RollbackLastGroup(ctx, db); err == nil {
		t.Fatal("rollback with live application data succeeded")
	}
	var setting string
	if err := db.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='rollback-guard'`).Scan(ctx, &setting); err != nil || setting != "preserve" {
		t.Fatalf("rollback-guard data after refusal = %q, %v; want unchanged", setting, err)
	}
	var artistGenreState string
	if err := db.NewRaw(`SELECT metadata->'local_metadata'->'desired'->'genre'->>'state' FROM local_artist WHERE id=?`, artistID).Scan(ctx, &artistGenreState); err != nil || artistGenreState != "explicit_empty" {
		t.Fatalf("edited artist genre state after refusal = %q, %v; want preserved", artistGenreState, err)
	}
	var riverState string
	if err := db.NewRaw(`SELECT state FROM river_job WHERE id=1`).Scan(ctx, &riverState); err != nil || riverState != "available" {
		t.Fatalf("River data after refusal = %q, %v; want unchanged", riverState, err)
	}
	var riverTable string
	if err := db.NewRaw(`SELECT to_regclass('public.river_job')::text`).Scan(ctx, &riverTable); err != nil || riverTable == "" {
		t.Fatalf("River table after refusal = %q, %v; want it intact", riverTable, err)
	}
	statusAfter, err := migrator.MigrationsWithStatus(ctx)
	if err != nil {
		t.Fatalf("read migration status after unsafe rollback: %v", err)
	}
	if !slices.EqualFunc(statusAfter, statusBefore, func(after, before migrate.Migration) bool {
		return after.Name == before.Name && after.ID == before.ID &&
			after.GroupID == before.GroupID && after.MigratedAt.Equal(before.MigratedAt)
	}) {
		t.Fatalf("migration status changed after refused rollback: before=%#v after=%#v", statusBefore, statusAfter)
	}
	var schemaTablesAfter int
	if err := db.NewRaw(`SELECT count(*) FROM information_schema.tables WHERE table_schema='public'`).Scan(ctx, &schemaTablesAfter); err != nil {
		t.Fatalf("count application tables after unsafe rollback: %v", err)
	}
	if schemaTablesAfter != schemaTablesBefore {
		t.Fatalf("schema table count after refused rollback = %d, want unchanged count %d", schemaTablesAfter, schemaTablesBefore)
	}
}

func TestBaselineRollbackRefusesRetainedRecheckOwners(t *testing.T) {
	t.Parallel()
	db := testpostgres.Open(t)
	testpostgres.Reset(t, db)
	ctx := context.Background()
	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatalf("apply baseline migrations: %v", err)
	}
	operationID, recheckID := uuid.New(), uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at) VALUES (?,'matching_apply_v1','succeeded','succeeded','{}',now())`, operationID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO matching_local_recheck(id,local_apply_operation_id,state,next_recheck_at,incumbent_snapshot)
		VALUES (?,?,'waiting',now(),'{"version":1}')`, recheckID, operationID); err != nil {
		t.Fatal(err)
	}
	if _, err := migrations.RollbackLastGroup(ctx, db); err == nil {
		t.Fatal("rollback discarded a durable Local recheck owner")
	}
	var rechecks int
	if err := db.NewRaw(`SELECT count(*) FROM matching_local_recheck WHERE id=?`, recheckID).Scan(ctx, &rechecks); err != nil || rechecks != 1 {
		t.Fatalf("recheck owner after refused rollback = %d, %v; want it retained", rechecks, err)
	}
	var applied int
	if err := db.NewRaw(`SELECT count(*) FROM bun_migrations WHERE name=?`, initialSchemaMigration).Scan(ctx, &applied); err != nil || applied != 1 {
		t.Fatalf("baseline history after refused rollback = %d, %v; want it retained", applied, err)
	}

	// Once the retained owner and its operation are gone, the baseline can be
	// rolled back again; the guard is data-driven, not permanent.
	if _, err := db.ExecContext(ctx, `DELETE FROM matching_local_recheck WHERE id=?`, recheckID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM operation WHERE id=?`, operationID); err != nil {
		t.Fatal(err)
	}
	group, err := migrations.RollbackLastGroup(ctx, db)
	if err != nil {
		t.Fatalf("roll back baseline after clearing retained recheck owners: %v", err)
	}
	assertMigrationGroup(t, group, currentMigrationNames, "rolled back")
}

func TestSourceRepublishCoverPreparationRollbackRetainsOutcome(t *testing.T) {
	t.Parallel()
	db := testpostgres.Open(t)
	testpostgres.Reset(t, db)
	ctx := context.Background()
	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatalf("apply baseline migrations: %v", err)
	}
	releaseID, trackID, positionID, artistID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO local_artist(id) VALUES (?)`, artistID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO local_release(id,title) VALUES (?,'cover rollback')`, releaseID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO release_artist(release_id,"position",artist_id) VALUES (?,0,?)`, releaseID, artistID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO local_track(id,title) VALUES (?,'cover rollback')`, trackID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,0)`, positionID, releaseID, trackID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO track_publication(position_id,epoch,generation,relative_path,ownership,actual_audio,actual_metadata,actual_assets,cover_embedding,quality_policy_version,validated_at)
		VALUES (?,?,?,'Track.flac','{}','{}','{}','{}',jsonb_build_object(
		'version',2,'generation',?::text,'receipt_operation_id',?::text,'receipt_release_id',?::text,
		'receipt_revision',1,'receipt_mode','automatic','requested_generation',?::text,
		'requested_sha256',repeat('a',64),'outcome','preparation_failed','warning_code','decode_failed'),1,now())`,
		positionID, uuid.New(), uuid.New(), uuid.New(), uuid.New(), releaseID, uuid.New()); err != nil {
		t.Fatalf("insert retained preparation failure projection: %v", err)
	}
	if _, err := migrations.RollbackLastGroup(ctx, db); err == nil {
		t.Fatal("rollback discarded a retained cover preparation failure outcome")
	}
	var retained bool
	if err := db.NewRaw(`SELECT cover_embedding->>'warning_code'='decode_failed' FROM track_publication WHERE position_id=?`, positionID).Scan(ctx, &retained); err != nil || !retained {
		t.Fatalf("retained preparation failure after rollback refusal = %t, %v", retained, err)
	}
}

func TestCoverProjectionOutcomeConstraintAndBaselineRollback(t *testing.T) {
	t.Parallel()
	db := testpostgres.Open(t)
	testpostgres.Reset(t, db)
	ctx := context.Background()
	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatalf("apply baseline migrations: %v", err)
	}

	insertProjection := func(positionID, releaseID uuid.UUID, projection string) error {
		trackID, artistID := uuid.New(), uuid.New()
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO local_artist(id) VALUES (?)`, artistID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO local_release(id,title) VALUES (?,'recovered cover')`, releaseID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO release_artist(release_id,"position",artist_id) VALUES (?,0,?)`, releaseID, artistID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO local_track(id,title) VALUES (?,'recovered cover')`, trackID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,0)`, positionID, releaseID, trackID); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO track_publication(position_id,epoch,generation,relative_path,ownership,actual_audio,actual_metadata,actual_assets,cover_embedding,quality_policy_version,validated_at)
				VALUES (?,?,?,'Track.flac','{}','{}','{}','{}',?::jsonb,1,now())`, positionID, uuid.New(), uuid.New(), projection)
			return err
		})
	}

	// Version 1 keeps its pre-recovery contract in the final schema.
	v1Position := uuid.New()
	v1Projection := fmt.Sprintf(`{"version":1,"generation":%q,"receipt_operation_id":%q,"receipt_release_id":%q,"receipt_revision":1,"receipt_mode":"automatic","requested_generation":%q,"requested_sha256":"%s","outcome":"mismatch","warning_code":"cover_mismatch"}`,
		uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), strings.Repeat("a", 64))
	if err := insertProjection(v1Position, uuid.New(), v1Projection); err != nil {
		t.Fatalf("insert legacy v1 cover projection: %v", err)
	}

	// The recovered outcome requires all projection keys and its exact diagnostic.
	recoveredPosition, recoveredRelease := uuid.New(), uuid.New()
	recoveredProjection := fmt.Sprintf(`{"version":2,"generation":%q,"receipt_operation_id":%q,"receipt_release_id":%q,"receipt_revision":1,"receipt_mode":"automatic","requested_generation":%q,"requested_sha256":"%s","outcome":"absent_after_interruption","warning_code":"cover_absent_after_interruption"}`,
		uuid.NewString(), uuid.NewString(), recoveredRelease.String(), uuid.NewString(), strings.Repeat("b", 64))
	if err := insertProjection(recoveredPosition, recoveredRelease, recoveredProjection); err != nil {
		t.Fatalf("insert recovered cover absence projection: %v", err)
	}

	malformedPosition := uuid.New()
	malformed := fmt.Sprintf(`{"version":2,"generation":%q,"receipt_operation_id":%q,"receipt_release_id":%q,"receipt_revision":1,"receipt_mode":"automatic","requested_generation":%q,"requested_sha256":"%s","outcome":"absent_after_interruption"}`,
		uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), strings.Repeat("c", 64))
	if err := insertProjection(malformedPosition, uuid.New(), malformed); err == nil {
		t.Fatal("cover projection with missing required warning_code was accepted")
	}

	if _, err := migrations.RollbackLastGroup(ctx, db); err == nil {
		t.Fatal("rollback discarded retained recovered cover outcome")
	}
	var retained bool
	if err := db.NewRaw(`SELECT cover_embedding->>'warning_code'='cover_absent_after_interruption' FROM track_publication WHERE position_id=?`, recoveredPosition).Scan(ctx, &retained); err != nil || !retained {
		t.Fatalf("recovered cover outcome retained after rollback refusal = %t, %v", retained, err)
	}
	var legacyRetained bool
	if err := db.NewRaw(`SELECT cover_embedding->>'outcome'='mismatch' FROM track_publication WHERE position_id=?`, v1Position).Scan(ctx, &legacyRetained); err != nil || !legacyRetained {
		t.Fatalf("legacy v1 cover outcome retained = %t, %v", legacyRetained, err)
	}
}

func TestBaselineRollbackRefusesFinishedGenreCatalogEvidence(t *testing.T) {
	for name, update := range map[string]string{
		"successful refresh": `UPDATE genre_catalog SET items='["retained"]'::jsonb, updated_at=now(), last_attempt_at=now(), configuration_identity='config-A', refresh_request='{"status":"finished"}'::jsonb WHERE singleton=true`,
		"failed refresh":     `UPDATE genre_catalog SET last_attempt_at=now(), last_error='provider unavailable', configuration_identity='config-A', refresh_request='{"status":"finished"}'::jsonb WHERE singleton=true`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			db := testpostgres.Open(t)
			testpostgres.Reset(t, db)
			ctx := context.Background()
			if err := migrations.Apply(ctx, db); err != nil {
				t.Fatalf("apply baseline migrations: %v", err)
			}
			if _, err := db.ExecContext(ctx, update); err != nil {
				t.Fatalf("seed finished catalog evidence: %v", err)
			}
			if _, err := migrations.RollbackLastGroup(ctx, db); err == nil {
				t.Fatal("rollback discarded finished genre catalog evidence")
			}
			for _, table := range []string{"release_medium", "track_publication"} {
				var present bool
				if err := db.NewRaw(`SELECT to_regclass(?) IS NOT NULL`, "public."+table).Scan(ctx, &present); err != nil || !present {
					t.Fatalf("baseline table %s survived refused rollback = %v, %v", table, present, err)
				}
			}
			var history int
			if err := db.NewRaw(`SELECT count(*) FROM bun_migrations WHERE name=?`, initialSchemaMigration).Scan(ctx, &history); err != nil || history != 1 {
				t.Fatalf("baseline history after refused rollback = %d, %v; want it retained", history, err)
			}
			var retained bool
			if err := db.NewRaw(`SELECT EXISTS (SELECT 1 FROM genre_catalog WHERE refresh_request->>'status'='finished')`).Scan(ctx, &retained); err != nil || !retained {
				t.Fatalf("finished catalog evidence retained = %v, %v", retained, err)
			}
		})
	}
}

func loadMigrations(t *testing.T) *migrate.Migrations {
	t.Helper()
	collection, err := migrations.Collection()
	if err != nil {
		t.Fatalf("load application migrations: %v", err)
	}
	return collection
}

func assertMigrationInventory(t *testing.T, collection *migrate.Migrations, want []string) {
	t.Helper()
	got := collection.Sorted()
	if len(got) != len(want) {
		t.Fatalf("discovered %d migrations, want %d: %#v", len(got), len(want), got)
	}
	for i, name := range want {
		if got[i].Name != name {
			t.Fatalf("discovered migration %d = %q, want %q", i, got[i].Name, name)
		}
	}
}

func assertMigrationGroup(t *testing.T, group *migrate.MigrationGroup, want []string, direction string) {
	t.Helper()
	if group == nil {
		t.Fatalf("%s migration group is nil", direction)
	}
	got := make([]string, 0, len(group.Migrations))
	for _, migration := range group.Migrations {
		got = append(got, migration.Name)
	}
	// Bun returns rollback groups in reverse execution order.
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("%s migration names = %v, want %v", direction, got, want)
	}
}

func assertCurrentSchema(t *testing.T, database *bun.DB) {
	t.Helper()
	var nativeColumns, nativeConstraints, identityColumns, identityConstraints, positionMetadataColumns, artistMetadataRevision, artistMetadataConstraint, coverObserved, coverConstraint, sourceMetadataReference, coverPreparationDiagnostic, publicationResumeMode, publicationResumeModeConstraint, publicationPreparedLyricsColumns int
	var deletionShape, deletionTargetShape, manualReceiptOriginalRelease, manualReceiptRetirementShape, artistCatalogVisibility, artistDeletionScopeShape int
	var deletionOperationKind, deletionMutationTarget, deletionTargetIdentity, deletionUUIDArrayValidator, manualReceiptRetirementGuard, manualReceiptDeleteGuard, manualReceiptWriteOnce int
	var tagEncodingColumns, tagEncodingConstraint int
	var obsoleteCollectionTables int
	var lyricsLookupTable, lyricsLookupKeyIndex, lyricsPreparationKind int
	var operationChangeTrigger int
	var coverFrontImageReference, coverFrontTuple int
	var coverOriginalMIME, coverFrontImageMIME, coverOriginalIdentityKey, coverImageTuple int
	var coverDerivativeTable, coverDerivativeVersionColumn, coverDerivativeReference, coverDerivativeImmutable int
	var publicationPreparedCandidateColumns, publicationPreparedCandidateConstraint int
	ctx := context.Background()
	checks := []struct {
		query  string
		result *int
		want   int
	}{
		{`SELECT count(*) FROM information_schema.columns WHERE table_schema='public' AND table_name='media_metadata_result' AND column_name='native_matroska'`, &nativeColumns, 0},
		{`SELECT count(*) FROM pg_constraint WHERE conrelid='public.media_metadata_result'::regclass AND conname='media_metadata_result_native_matroska_check'`, &nativeConstraints, 0},
		{`SELECT count(*) FROM information_schema.columns WHERE table_schema='public' AND table_name='release_track' AND column_name='id' AND data_type='uuid' AND is_nullable='NO'`, &identityColumns, 1},
		{`SELECT count(*) FROM pg_constraint WHERE conrelid='public.release_track'::regclass AND conname='release_track_id_key' AND contype='u'`, &identityConstraints, 1},
		{`SELECT count(*) FROM information_schema.columns WHERE table_schema='public' AND table_name='release_track' AND column_name='metadata' AND data_type='jsonb' AND is_nullable='NO'`, &positionMetadataColumns, 1},
		{`SELECT count(*) FROM information_schema.columns WHERE table_schema='public' AND table_name='local_artist' AND column_name='metadata_revision' AND data_type='bigint' AND is_nullable='NO' AND column_default IS NOT NULL`, &artistMetadataRevision, 1},
		{`SELECT count(*) FROM pg_constraint WHERE conrelid='public.local_artist'::regclass AND conname='local_artist_metadata_revision_check' AND contype='c'`, &artistMetadataConstraint, 1},
		{`SELECT count(*) FROM information_schema.columns WHERE table_schema='public' AND table_name='media_metadata_result' AND column_name='cover_observed' AND is_nullable='NO'`, &coverObserved, 1},
		{`SELECT count(*) FROM pg_constraint WHERE conrelid='public.media_metadata_result'::regclass AND conname='media_metadata_result_cover_facts_check'`, &coverConstraint, 1},
		{`SELECT count(*) FROM pg_constraint WHERE conrelid='public.track_source'::regclass AND conname='track_source_source_metadata_result_fk' AND confdeltype='r'`, &sourceMetadataReference, 1},
		{`SELECT count(*) FROM pg_constraint WHERE conrelid='public.track_publication'::regclass AND conname='track_publication_cover_embedding_projection_check' AND pg_get_constraintdef(oid) LIKE '%unsupported_source%' AND pg_get_constraintdef(oid) LIKE '%decode_failed%' AND pg_get_constraintdef(oid) LIKE '%derivative_failed%' AND pg_get_constraintdef(oid) LIKE '%source_unavailable%'`, &coverPreparationDiagnostic, 1},
		{`SELECT count(*) FROM information_schema.columns WHERE table_schema='public' AND table_name='track_publication_attempt' AND column_name='resume_mode' AND data_type='text' AND is_nullable='NO' AND column_default LIKE '%prepare%'`, &publicationResumeMode, 1},
		{`SELECT count(*) FROM pg_constraint WHERE conrelid='public.track_publication_attempt'::regclass AND conname='track_publication_attempt_resume_mode_check' AND contype='c'`, &publicationResumeModeConstraint, 1},
		{`SELECT count(*) FROM information_schema.columns WHERE table_schema='public' AND table_name='track_publication_attempt' AND column_name='prepared_lyrics' AND data_type='jsonb' AND is_nullable='YES'`, &publicationPreparedLyricsColumns, 1},
		{`SELECT count(*) FROM pg_constraint WHERE conrelid='public.operation'::regclass AND conname='operation_library_deletion_shape' AND contype='c' AND pg_get_constraintdef(oid) LIKE '%confirmation_digest%'`, &deletionShape, 1},
		{`SELECT count(*) FROM pg_constraint WHERE conrelid='public.operation'::regclass AND conname='operation_library_deletion_target_shape' AND contype='c'`, &deletionTargetShape, 1},
		{`SELECT count(*) FROM information_schema.columns WHERE table_schema='public' AND table_name='local_artist' AND column_name='catalog_visible' AND data_type='boolean' AND is_nullable='NO' AND column_default='true'`, &artistCatalogVisibility, 1},
		{`SELECT count(*) FROM pg_constraint WHERE conrelid='public.operation'::regclass AND conname='operation_library_deletion_target_shape' AND pg_get_constraintdef(oid) LIKE '%artist_release_ids%' AND pg_get_constraintdef(oid) LIKE '%artist_reference_release_ids%' AND pg_get_constraintdef(oid) LIKE '%warning_release_ids%'`, &artistDeletionScopeShape, 1},
		{`SELECT count(*) FROM information_schema.columns WHERE table_schema='public' AND table_name='manual_matching_receipt' AND column_name='original_local_release_id' AND is_nullable='NO'`, &manualReceiptOriginalRelease, 1},
		{`SELECT count(*) FROM pg_constraint WHERE conrelid='public.manual_matching_receipt'::regclass AND conname='manual_matching_receipt_retirement_shape' AND contype='c'`, &manualReceiptRetirementShape, 1},
		{`SELECT count(*) FROM pg_constraint WHERE conrelid='public.operation'::regclass AND conname='operation_kind_check' AND contype='c' AND pg_get_constraintdef(oid) LIKE '%delete_library_v1%' AND pg_get_constraintdef(oid) LIKE '%publish_track_v1%' AND pg_get_constraintdef(oid) LIKE '%cleanup_publication_sources_v1%' AND pg_get_constraintdef(oid) LIKE '%publication_reconcile_v1%' AND pg_get_constraintdef(oid) LIKE '%retry_publication_sources_v1%' AND pg_get_constraintdef(oid) LIKE '%obsolete_publication_output_cleanup_v1%' AND pg_get_constraintdef(oid) LIKE '%refresh_genre_catalog_v1%'`, &deletionOperationKind, 1},
		{`SELECT count(*) FROM pg_constraint WHERE conrelid='public.operation'::regclass AND conname='operation_mutation_has_target_installation' AND contype='c' AND pg_get_constraintdef(oid) LIKE '%delete_library_v1%' AND pg_get_constraintdef(oid) LIKE '%refresh_genre_catalog_v1%'`, &deletionMutationTarget, 1},
		{`SELECT count(*) FROM pg_constraint WHERE conrelid='public.operation'::regclass AND conname='operation_target_identity' AND contype='c' AND pg_get_constraintdef(oid) LIKE '%delete_library_v1%' AND pg_get_constraintdef(oid) LIKE '%refresh_genre_catalog_v1%'`, &deletionTargetIdentity, 1},
		{`SELECT count(*) FROM pg_proc WHERE pronamespace='public'::regnamespace AND proname='valid_library_deletion_uuid_array' AND proargtypes='3802'::oidvector`, &deletionUUIDArrayValidator, 1},
		{`SELECT count(*) FROM pg_trigger WHERE tgrelid='public.manual_matching_receipt'::regclass AND tgname='manual_matching_receipt_retirement_guard' AND NOT tgisinternal`, &manualReceiptRetirementGuard, 1},
		{`SELECT count(*) FROM pg_trigger WHERE tgrelid='public.manual_matching_receipt'::regclass AND tgname='manual_matching_receipt_delete_write_once' AND NOT tgisinternal`, &manualReceiptDeleteGuard, 1},
		{`SELECT count(*) FROM pg_trigger WHERE tgrelid='public.manual_matching_receipt'::regclass AND tgname='manual_matching_receipt_write_once' AND NOT tgisinternal`, &manualReceiptWriteOnce, 0},
		{`SELECT count(*) FROM information_schema.columns WHERE table_schema='public' AND table_name='media_metadata_result' AND column_name='tag_encoding' AND data_type='jsonb' AND is_nullable='YES'`, &tagEncodingColumns, 1},
		{`SELECT count(*) FROM pg_constraint WHERE conrelid='public.media_metadata_result'::regclass AND conname='media_metadata_result_tag_encoding_check' AND contype='c'`, &tagEncodingConstraint, 1},
		{`SELECT count(*) FROM pg_class WHERE relnamespace='public'::regnamespace AND relname IN ('collection','collection_artist','collection_release')`, &obsoleteCollectionTables, 0},
		{`SELECT count(*) FROM pg_class WHERE relnamespace='public'::regnamespace AND relname='publication_lyrics_lookup' AND relkind='r'`, &lyricsLookupTable, 1},
		{`SELECT count(*) FROM pg_indexes WHERE schemaname='public' AND tablename='publication_lyrics_lookup' AND indexname='publication_lyrics_lookup_operation_id_key'`, &lyricsLookupKeyIndex, 1},
		{`SELECT count(*) FROM pg_constraint WHERE conrelid='public.operation'::regclass AND conname='operation_kind_check' AND pg_get_constraintdef(oid) LIKE '%prepare_publication_lyrics_v1%'`, &lyricsPreparationKind, 1},
		{`SELECT count(*) FROM pg_trigger WHERE tgrelid='public.operation'::regclass AND tgname='operation_change_notify' AND NOT tgisinternal`, &operationChangeTrigger, 1},
		{`SELECT count(*) FROM pg_constraint WHERE conrelid='public.cover_art_archive_release'::regclass AND conname='cover_art_archive_release_front_image_fkey' AND contype='f' AND confrelid='public.cover_art_archive_image'::regclass AND pg_get_constraintdef(oid) LIKE '%front_image_id%' AND pg_get_constraintdef(oid) LIKE '%front_image_mime%'`, &coverFrontImageReference, 1},
		{`SELECT count(*) FROM pg_constraint WHERE conrelid='public.cover_art_archive_release'::regclass AND conname='cover_art_archive_release_front_tuple_check' AND contype='c' AND pg_get_constraintdef(oid) LIKE '%front_image_mime IS NOT NULL%' AND pg_get_constraintdef(oid) LIKE '%front_data IS NULL%'`, &coverFrontTuple, 1},
		{`SELECT count(*) FROM information_schema.columns WHERE table_schema='public' AND table_name='cover_art_archive_image' AND column_name='original_mime' AND data_type='text' AND is_nullable='YES'`, &coverOriginalMIME, 1},
		{`SELECT count(*) FROM information_schema.columns WHERE table_schema='public' AND table_name='cover_art_archive_release' AND column_name='front_image_mime' AND data_type='text' AND is_nullable='YES'`, &coverFrontImageMIME, 1},
		{`SELECT count(*) FROM pg_constraint WHERE conrelid='public.cover_art_archive_image'::regclass AND conname='cover_art_archive_image_original_identity_key' AND contype='u'`, &coverOriginalIdentityKey, 1},
		{`SELECT count(*) FROM pg_constraint WHERE conrelid='public.cover_art_archive_image'::regclass AND conname='cover_art_archive_image_data_check' AND contype='c' AND pg_get_constraintdef(oid) LIKE '%original_mime IS NOT NULL%'`, &coverImageTuple, 1},
		{`SELECT count(*) FROM pg_class WHERE relnamespace='public'::regnamespace AND relname='publication_cover_derivative' AND relkind='r'`, &coverDerivativeTable, 1},
		{`SELECT count(*) FROM information_schema.columns WHERE table_schema='public' AND table_name='publication_attempt_cover_input' AND column_name='cover_transform_version' AND data_type='integer' AND is_nullable='YES'`, &coverDerivativeVersionColumn, 1},
		{`SELECT count(*) FROM pg_constraint WHERE conrelid='public.publication_attempt_cover_input'::regclass AND conname='publication_attempt_cover_input_cover_derivative_fkey' AND contype='f' AND confrelid='public.publication_cover_derivative'::regclass`, &coverDerivativeReference, 1},
		{`SELECT count(*) FROM pg_trigger WHERE tgrelid='public.publication_cover_derivative'::regclass AND tgname='publication_cover_derivative_immutable' AND NOT tgisinternal`, &coverDerivativeImmutable, 1},
		{`SELECT count(*) FROM information_schema.columns WHERE table_schema='public' AND table_name='track_publication_attempt' AND column_name='prepared_candidate' AND data_type='jsonb' AND is_nullable='YES'`, &publicationPreparedCandidateColumns, 1},
		{`SELECT count(*) FROM pg_constraint WHERE conrelid='public.track_publication_attempt'::regclass AND conname='track_publication_attempt_prepared_candidate_object' AND contype='c'`, &publicationPreparedCandidateConstraint, 1},
	}
	for _, check := range checks {
		if err := database.NewRaw(check.query).Scan(ctx, check.result); err != nil {
			t.Fatalf("inspect current schema: %v", err)
		}
		if *check.result != check.want {
			t.Fatalf("schema check %q = %d, want %d", check.query, *check.result, check.want)
		}
	}
}
