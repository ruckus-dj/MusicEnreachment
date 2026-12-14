//go:build integration

package migrations_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestBaselineSupportsPendingPublicationScanProvenance(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	var epoch uuid.UUID
	if err := db.NewRaw(`SELECT output_epoch FROM publication_namespace_state`).Scan(ctx, &epoch); err != nil {
		t.Fatal(err)
	}
	position, release, track, artist := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	parent, scan, matchGroup := uuid.New(), uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		for _, seed := range []struct {
			query string
			args  []any
		}{
			{`INSERT INTO local_artist(id) VALUES (?)`, []any{artist}},
			{`INSERT INTO local_release(id,title) VALUES (?,'release')`, []any{release}},
			{`INSERT INTO release_artist(release_id,"position",artist_id) VALUES (?,0,?)`, []any{release, artist}},
			{`INSERT INTO local_track(id,title) VALUES (?,'track')`, []any{track}},
			{`WITH fixture_position AS (
				INSERT INTO release_track(id,release_id,track_id,medium,position) VALUES (?,?,?,0,0) RETURNING release_id, medium
			), fixture_medium AS (
				INSERT INTO release_medium(release_id,medium)
				SELECT DISTINCT release_id, medium FROM fixture_position
				ON CONFLICT (release_id,medium) DO NOTHING
			) SELECT 1 FROM fixture_position`, []any{position, release, track}},
			{`INSERT INTO publication_reconciliation_request(output_epoch,position_id,requested_generation) VALUES (?,?,3)`, []any{epoch, position}},
			{`INSERT INTO publication_reconciliation_dirty_scope(output_epoch,position_id,scope,generation,provider_delta)
				VALUES (?,?,'musicbrainz_metadata',3,'{"test":"retain"}')`, []any{epoch, position}},
			{`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
				VALUES (?,'matching_evaluation_v1','succeeded','finished','{}',now()),
					(?,'scan_source','succeeded','finished','{}',now())`, []any{parent, scan}},
			{`INSERT INTO scan_pipeline_run(scan_operation_id,scan_attempt,started_at,scan_finished_at)
				VALUES (?,1,now(),now())`, []any{scan}},
			{`INSERT INTO scan_pipeline_match_request VALUES (?,1,?,1,false)`, []any{scan, matchGroup}},
			{`INSERT INTO scan_pipeline_match_admission(group_id,generation,run_id,acknowledged_at)
				VALUES (?,1,?,now())`, []any{matchGroup, parent}},
			{`INSERT INTO scan_pipeline_publication_request(parent_operation_id,output_epoch,position_id,generation)
				VALUES (?,?,?,3)`, []any{parent, epoch, position}},
		} {
			if _, err := tx.ExecContext(ctx, seed.query, seed.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	inventory := persistence.NewSourceInventoryRepository(db)
	status, err := inventory.ReadScanPipelineStatus(ctx, scan, 1)
	if err != nil || status.FinishedAt != nil || status.Publication.Pending != 1 || status.Publication.TerminalErrors != 0 {
		t.Fatalf("scan status while publication is pending = %+v, %v", status, err)
	}
	current, err := inventory.ReadScanPipelineCurrentErrors(ctx, []persistence.PipelineScanRunRef{{ScanID: scan, Attempt: 1}})
	if err != nil || len(current) != 1 || current[0].Publication == nil || *current[0].Publication != 0 {
		t.Fatalf("scan current errors = %+v, %v", current, err)
	}
	repository := persistence.NewSetupManagerRepository(db)
	update, err := repository.ReadPendingPublicationUpdate(ctx, epoch, position)
	if err != nil || update == nil || update.ObservedGeneration != 3 {
		t.Fatalf("read pending update = %+v, %v", update, err)
	}
	if acknowledged, err := repository.AcknowledgePublicationReconciliationUnpublished(ctx, release, *update); err != nil || !acknowledged {
		t.Fatalf("acknowledge pending update = %t, %v", acknowledged, err)
	}
	status, err = inventory.ReadScanPipelineStatus(ctx, scan, 1)
	if err != nil || status.FinishedAt == nil || status.Publication.Pending != 0 || status.Publication.TerminalErrors != 0 {
		t.Fatalf("scan status after settling publication = %+v, %v", status, err)
	}
}

func TestBaselineRollbackRefusesRetainedDeliveryEvidence(t *testing.T) {
	for _, test := range []struct {
		table string
		query string
	}{
		{
			table: "scan_pipeline_publication_request",
			query: `INSERT INTO scan_pipeline_publication_request(parent_operation_id,output_epoch,position_id,generation)
				VALUES (gen_random_uuid(),gen_random_uuid(),gen_random_uuid(),1)`,
		},
		{
			table: "automatic_publication_outcome",
			query: `INSERT INTO automatic_publication_outcome(apply_operation_id,output_epoch,release_id,position_id,state)
				VALUES (gen_random_uuid(),gen_random_uuid(),gen_random_uuid(),gen_random_uuid(),'superseded')`,
		},
		{
			table: "library_artwork_delivery",
			query: `INSERT INTO library_artwork_delivery(river_job_id,job_kind,job_args,priority)
				VALUES (1,'library_artist_photo_v1','{}',1)`,
		},
		{
			table: "provider_artist_card_delivery",
			query: `WITH s AS (INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity)
					SELECT gen_random_uuid(),id,'fixture','https://example.test','fixture' FROM provider WHERE code='local' RETURNING id)
				INSERT INTO provider_artist_card_delivery(river_job_id,provider_source_id,configuration_identity,artist_mbid)
				SELECT 1,id,'fixture',gen_random_uuid() FROM s`,
		},
	} {
		t.Run(test.table, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			db := testpostgres.OpenMigrated(t)
			if _, err := db.ExecContext(ctx, test.query); err != nil {
				t.Fatal(err)
			}
			if _, err := migrations.RollbackLastGroup(ctx, db); err == nil || !strings.Contains(err.Error(), test.table+" contains data") {
				t.Fatalf("rollback with retained %s = %v; want a refusal", test.table, err)
			}
			assertBaselineHistory(t, db, 1)
			var count int
			if err := db.NewSelect().Table(test.table).ColumnExpr("count(*)").Scan(ctx, &count); err != nil || count != 1 {
				t.Fatalf("rows retained after rollback refusal = %d, %v; want 1", count, err)
			}
		})
	}
}
