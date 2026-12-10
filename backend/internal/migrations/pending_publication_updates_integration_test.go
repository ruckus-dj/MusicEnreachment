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

func TestPendingPublicationUpdatesUpgradePreservesWork(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	// A template starts with both migrations in one group. Put the upgrade in
	// a separate group to model a previously deployed baseline.
	exec(`UPDATE bun_migrations SET group_id=2 WHERE name IN (?,?)`, currentMigrationNames[1], currentMigrationNames[2])
	group, err := migrations.RollbackLastGroup(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	assertMigrationGroup(t, group, currentMigrationNames[1:], "rolled back")

	var epoch uuid.UUID
	if err := db.NewRaw(`SELECT output_epoch FROM publication_namespace_state`).Scan(ctx, &epoch); err != nil {
		t.Fatal(err)
	}
	position, release, track, artist := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	parent, pending, dispatched, parked, historical := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	scan, matchGroup := uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		for _, seed := range []struct {
			query string
			args  []any
		}{
			{`INSERT INTO local_artist(id) VALUES (?)`, []any{artist}},
			{`INSERT INTO local_release(id,title) VALUES (?,'release')`, []any{release}},
			{`INSERT INTO release_artist(release_id,"position",artist_id) VALUES (?,0,?)`, []any{release, artist}},
			{`INSERT INTO local_track(id,title) VALUES (?,'track')`, []any{track}},
			{`INSERT INTO release_track(id,release_id,track_id,medium,position) VALUES (?,?,?,0,0)`, []any{position, release, track}},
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
			{`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at,safe_error)
				SELECT id,'publication_reconcile_v1',state,stage,
					jsonb_build_object('version',1,'output_epoch',?::uuid,'position_id',?::uuid),
					CASE WHEN state IN ('failed','succeeded') THEN now() END, reason
				FROM (VALUES (?::uuid,'queued','queued',NULL),(?::uuid,'running','running',NULL),
					(?::uuid,'failed','waiting','publication attempt is retained'),(?::uuid,'succeeded','completed',NULL))
					AS seed(id,state,stage,reason)`, []any{epoch, position, pending, dispatched, parked, historical}},
			{`WITH job AS (
				INSERT INTO river_job(kind,args,state) VALUES ('publication_reconcile_v1','{}','running') RETURNING id
			) INSERT INTO publication_reconciliation_event
				(id,output_epoch,position_id,operation_id,observed_generation,state,registered_job_id,
					delivery_epoch,highest_delivery_attempt,delivery_claimed,claim_token)
				SELECT ?,?,?,?,2,'dispatched',id,1,1,true,? FROM job`, []any{uuid.New(), epoch, position, dispatched, uuid.New()}},
			{`INSERT INTO publication_reconciliation_event(id,output_epoch,position_id,operation_id,observed_generation)
				VALUES (?,?,?,?,3)`, []any{uuid.New(), epoch, position, pending}},
			{`INSERT INTO publication_reconciliation_event(id,output_epoch,position_id,operation_id,observed_generation,state,completed_at)
				VALUES (?,?,?,?,1,'completed',now()),(?,?,?,?,1,'completed',now())`,
				[]any{uuid.New(), epoch, position, parked, uuid.New(), epoch, position, historical}},
			{`INSERT INTO scan_pipeline_publication(parent_operation_id,operation_id) VALUES (?,?),(?,?),(?,?),(?,?)`,
				[]any{parent, pending, parent, dispatched, parent, historical, parent, parked}},
			{`INSERT INTO river_job(kind,args,state) VALUES ('publication_reconcile_v1','{}','scheduled'),('unrelated','{}','available')`, nil},
		} {
			if _, err := tx.ExecContext(ctx, seed.query, seed.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	installation := uuid.New()
	exec(`INSERT INTO tool_installation(id,package_kind,platform_goos,platform_goarch,source_name,
		release_identity,relative_path,state,verified_at,version)
		VALUES (?,'ffmpeg','linux','amd64','test','1','ffmpeg/1','ready',now(),'ffmpeg + ffprobe')`, installation)
	exec(`WITH marked AS (
		UPDATE operation SET tools_read_required=true WHERE id=? RETURNING id
	) INSERT INTO operation_tool_read_hold(operation_id,installation_id) SELECT id,? FROM marked`, dispatched, installation)
	if err := migrations.Apply(ctx, db); err == nil || !strings.Contains(err.Error(), "tool read hold is retained") {
		t.Fatalf("upgrade with retained tool safety authority: %v", err)
	}
	var retained bool
	if err := db.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM operation_tool_read_hold WHERE operation_id=? AND installation_id=?
	)`, dispatched, installation).Scan(ctx, &retained); err != nil || !retained {
		t.Fatalf("tool hold retained after refusal: %v, %v", retained, err)
	}
	// Model an operator establishing native quiescence through the old path.
	exec(`WITH cleared AS (
		DELETE FROM operation_tool_read_hold WHERE operation_id=? AND installation_id=? RETURNING operation_id
	) UPDATE operation SET tools_read_required=false WHERE id IN (SELECT operation_id FROM cleared)`, dispatched, installation)
	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	checkCount := func(want int, query string, args ...any) {
		t.Helper()
		var got int
		if err := db.NewRaw(query, args...).Scan(ctx, &got); err != nil || got != want {
			t.Fatalf("count = %d, want %d: %v (%s)", got, want, err, query)
		}
	}
	checkCount(2, `SELECT count(*) FROM river_job WHERE kind='publication_reconcile_v1' AND state='cancelled' AND finalized_at IS NOT NULL`)
	checkCount(1, `SELECT count(*) FROM river_job WHERE kind='unrelated' AND state='available'`)
	checkCount(2, `SELECT count(*) FROM operation WHERE id IN (?,?) AND state='failed' AND stage='retired' AND finished_at IS NOT NULL`, pending, dispatched)
	checkCount(2, `SELECT count(*) FROM publication_reconciliation_event WHERE operation_id IN (?,?) AND state='completed'`, historical, parked)
	checkCount(0, `SELECT count(*) FROM publication_reconciliation_event WHERE state IN ('pending','dispatched')`)
	checkCount(1, `SELECT count(*) FROM publication_reconciliation_dirty_scope WHERE output_epoch=? AND position_id=? AND generation=3
		AND provider_delta='{"test":"retain"}'`, epoch, position)
	checkCount(4, `SELECT count(*) FROM scan_pipeline_publication WHERE parent_operation_id=?`, parent)
	checkCount(3, `SELECT count(*) FROM scan_pipeline_publication_request
		WHERE parent_operation_id IN (?,?,?) AND generation=3 AND settled_at IS NULL`, pending, dispatched, parked)
	inventory := persistence.NewSourceInventoryRepository(db)
	status, err := inventory.ReadScanPipelineStatus(ctx, scan, 1)
	if err != nil || status.FinishedAt != nil || status.Publication.Pending != 1 || status.Publication.TerminalErrors != 0 {
		t.Fatalf("upgraded scan status = %+v, %v", status, err)
	}
	current, err := inventory.ReadScanPipelineCurrentErrors(ctx, []persistence.PipelineScanRunRef{{ScanID: scan, Attempt: 1}})
	if err != nil || len(current) != 1 || current[0].Publication == nil || *current[0].Publication != 0 {
		t.Fatalf("upgraded scan current errors = %+v, %v", current, err)
	}
	if _, err := migrations.RollbackLastGroup(ctx, db); err == nil || !strings.Contains(err.Error(), "scan provenance is retained") {
		t.Fatalf("rollback with retained work: %v", err)
	}
}
