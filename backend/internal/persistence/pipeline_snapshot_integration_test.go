//go:build integration

package persistence_test

import (
	"database/sql"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestReadScanPipelineStatusReadOnlyDoesNotFreezeTheLedger(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	inventory := persistence.NewSourceInventoryRepository(db)
	root := createInventoryRoot(t, ctx, inventory, "/srv/pipeline-readonly")
	scan := newSourceScanOperation(t, ctx, db, root, "running")
	if _, err := db.NewRaw(`UPDATE scan_pipeline_run
		SET scan_finished_at=now(), grouping_pending=false, grouped_at=now()
		WHERE scan_operation_id=? AND scan_attempt=?`, scan.ID, scan.Attempt).Exec(ctx); err != nil {
		t.Fatalf("finish scan pipeline fixture: %v", err)
	}

	readOnly, err := inventory.ReadScanPipelineStatusReadOnly(ctx, scan.ID, scan.Attempt)
	if err != nil {
		t.Fatalf("read-only status: %v", err)
	}
	if readOnly.FinishedAt == nil {
		t.Fatalf("read-only terminal status = %+v", readOnly)
	}
	var stored sql.NullString
	if err := db.NewRaw(`SELECT result::text FROM scan_pipeline_run WHERE scan_operation_id=? AND scan_attempt=?`,
		scan.ID, scan.Attempt).Scan(ctx, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Valid {
		t.Fatalf("read-only status froze the ledger: %s", stored.String)
	}

	frozen, err := inventory.ReadScanPipelineStatus(ctx, scan.ID, scan.Attempt)
	if err != nil {
		t.Fatalf("freezing status: %v", err)
	}
	if frozen.FinishedAt == nil {
		t.Fatalf("frozen terminal status = %+v", frozen)
	}
	if err := db.NewRaw(`SELECT result::text FROM scan_pipeline_run WHERE scan_operation_id=? AND scan_attempt=?`,
		scan.ID, scan.Attempt).Scan(ctx, &stored); err != nil {
		t.Fatal(err)
	}
	if !stored.Valid {
		t.Fatal("terminal status was not frozen by the ledger reader")
	}
}

func TestReadPipelineQueueSnapshotReadsRunningAndReadyJobs(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	repository := persistence.NewSetupManagerRepository(db)
	inventory := persistence.NewSourceInventoryRepository(db)
	root := createInventoryRoot(t, ctx, inventory, "/srv/pipeline-queues")
	scan := newSourceScanOperation(t, ctx, db, root, "running")
	if _, err := db.NewRaw(`INSERT INTO river_job(kind,args,state,queue,attempt,attempted_at)
		VALUES('provider_fetch_v1',jsonb_build_object('operation_id', ?::text),'running','provider-musicbrainz-public',1,now())`,
		scan.ID).Exec(ctx); err != nil {
		t.Fatalf("insert running job: %v", err)
	}
	if _, err := db.NewRaw(`INSERT INTO river_job(kind,args,state,queue,attempt)
		VALUES('provider_fetch_v1','{}'::jsonb,'available','provider-musicbrainz-public',0)`).Exec(ctx); err != nil {
		t.Fatalf("insert ready job: %v", err)
	}
	if _, err := db.NewRaw(`INSERT INTO river_job(kind,args,state,queue,attempt,scheduled_at)
		VALUES('provider_fetch_v1','{}'::jsonb,'available','provider-musicbrainz-public',1,now()+interval '10 minutes')`).Exec(ctx); err != nil {
		t.Fatalf("insert not-yet-due job: %v", err)
	}

	queueSnapshot, err := repository.ReadPipelineQueueSnapshot(ctx, []string{"provider-musicbrainz-public", "missing"})
	if err != nil {
		t.Fatalf("read queue states: %v", err)
	}
	states := queueSnapshot.Queues
	if len(states) != 2 || states[0].Name != "provider-musicbrainz-public" || states[1].Name != "missing" {
		t.Fatalf("queue states = %#v", states)
	}
	provider := states[0]
	if provider.Busy != 1 || provider.Ready != 1 || len(provider.Running) != 1 {
		t.Fatalf("provider state = %+v", provider)
	}
	running := provider.Running[0]
	if running.Kind != "provider_fetch_v1" || running.OperationID == nil ||
		*running.OperationID != scan.ID || running.OperationState != "running" || running.AttemptedAt == nil {
		t.Fatalf("running job = %+v", running)
	}
	if states[1].Busy != 0 || states[1].Ready != 0 || len(states[1].Running) != 0 {
		t.Fatalf("missing queue state = %+v", states[1])
	}

	runs, err := inventory.ListRecentScanPipelineRuns(ctx, 10)
	if err != nil {
		t.Fatalf("list recent runs: %v", err)
	}
	if len(runs) != 1 || runs[0].ScanID != scan.ID || runs[0].Attempt != scan.Attempt ||
		runs[0].Target != root.ConfiguredPath {
		t.Fatalf("recent runs = %#v", runs)
	}
}
