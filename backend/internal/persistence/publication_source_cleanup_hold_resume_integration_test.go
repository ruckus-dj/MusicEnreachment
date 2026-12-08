//go:build integration

package persistence

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestPublicationCleanupHoldReleasePostgreSQL(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"notification", "reconnect", "installation gate"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			testPublicationCleanupHoldRelease(t, mode)
		})
	}
}

func testPublicationCleanupHoldRelease(t *testing.T, mode string) {
	t.Helper()
	ctx := context.Background()
	f := preparePublicationResultFixture(t)
	repo := NewSetupManagerRepository(f.db)
	repo.SetRiverInserter(newSourceRepublishRiverClient(t, ctx, f.db))
	_, _, variant, _ := pubSourceProtectionHoldWithFixture(t, f)
	if _, err := f.db.NewRaw(`INSERT INTO source_work_variant_identity(work_id,media_variant_id)
		SELECT work_id,media_variant_id FROM publication_source_hold WHERE operation_id=?`, f.guard.OperationID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.NewRaw(`INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method)
		SELECT ?,track_id,?,false,true,'manual' FROM release_track WHERE id=?`, uuid.New(), variant, f.guard.ExpectedPositionID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.NewRaw(`UPDATE source_root SET inventory_path=configured_path WHERE id IN (SELECT source_root_id FROM publication_source_hold WHERE operation_id=?)`, f.guard.OperationID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.NewRaw(`UPDATE source_analysis_work SET inventory_path=configured_path WHERE id IN (SELECT work_id FROM publication_source_hold WHERE operation_id=?)`, f.guard.OperationID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.NewRaw(`CREATE TABLE saved_cleanup_attempt AS SELECT * FROM track_publication_attempt WHERE operation_id=?`, f.guard.OperationID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if committed, err := repo.CommitPublicationResult(ctx, f.guard, publicationResultForFixture(f)); err != nil || !committed {
		t.Fatalf("commit publication = %v, %v", committed, err)
	}
	if err := NewSettingsRepository(f.db).Set(ctx, "publication_remove_sources", "true"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.NewRaw(`INSERT INTO track_publication_attempt SELECT * FROM saved_cleanup_attempt`).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	var work, location uuid.UUID
	if err := f.db.NewRaw(`SELECT w.id,w.current_location_id FROM source_analysis_work w
		JOIN source_work_variant_identity i ON i.work_id=w.id WHERE i.media_variant_id=?`, variant).Scan(ctx, &work, &location); err != nil {
		t.Fatal(err)
	}
	insertHold := `INSERT INTO publication_source_hold
		(operation_id,application_attempt,river_job_id,epoch,hold_uuid,source_root_id,source_location_id,work_id,media_variant_id,configured_path,inventory_path,relative_path,size_bytes,mtime)
		SELECT ?,1,?,?,?,w.source_root_id,w.current_location_id,w.id,?,w.configured_path,w.inventory_path,w.relative_path,w.size_bytes,w.mtime
		FROM source_analysis_work w WHERE w.id=?`
	if _, err := f.db.NewRaw(insertHold, f.guard.OperationID, f.guard.RiverJobID, f.guard.Epoch, uuid.New(), variant, work).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return repo.requestSourceCleanupTx(ctx, tx, f.guard.OperationID, f.guard.ExpectedPositionID, f.guard.Epoch, f.guard.CandidateGeneration)
	}); err != nil {
		t.Fatal(err)
	}
	inserter := new(publicationSourceCleanupTestInserter)
	result, err := repo.ConsumePublicationSourceCleanupRequest(ctx, f.guard.OperationID, inserter)
	if err != nil || len(result.publicationHoldCandidates) == 0 {
		t.Fatalf("park publication hold = %+v, %v", result, err)
	}
	countJobs := func() int {
		t.Helper()
		var count int
		if err := f.db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=? AND args->>'origin_id'=?`,
			(PublicationSourceCleanupRequestArgs{}).Kind(), f.guard.OperationID.String()).Scan(ctx, &count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	before := countJobs()
	var attemptedBefore time.Time
	if err := f.db.NewRaw(`SELECT last_attempted_at FROM publication_source_cleanup_request WHERE originating_operation_id=?`, f.guard.OperationID).Scan(ctx, &attemptedBefore); err != nil {
		t.Fatal(err)
	}
	if err := repo.WakePublicationCleanupHold(ctx, uuid.Nil, uuid.New(), uuid.New(), inserter); err != nil {
		t.Fatal(err)
	}
	if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewRaw(`DELETE FROM publication_source_hold WHERE operation_id=?`, f.guard.OperationID).Exec(ctx); err != nil {
			return err
		}
		_, err := tx.NewRaw(insertHold, f.guard.OperationID, f.guard.RiverJobID, f.guard.Epoch, uuid.New(), variant, work).Exec(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := repo.WakePublicationCleanupHold(ctx, uuid.Nil, location, work, inserter); err != nil {
		t.Fatal(err)
	}
	if err := repo.CatchUpPublicationCleanupHoldWaits(ctx, inserter); err != nil {
		t.Fatal(err)
	}
	if got := countJobs(); got != before {
		t.Fatalf("unchanged or unrelated hold queued %d jobs, want %d", got, before)
	}
	var attemptedAfter time.Time
	var waiting bool
	if err := f.db.NewRaw(`SELECT last_attempted_at, EXISTS (SELECT 1 FROM publication_source_cleanup_hold_wait WHERE origin_id=?)
		FROM publication_source_cleanup_request WHERE originating_operation_id=?`, f.guard.OperationID, f.guard.OperationID).Scan(ctx, &attemptedAfter, &waiting); err != nil || !waiting || !attemptedAfter.Equal(attemptedBefore) {
		t.Fatalf("blocked wake changed request or wait: attempted=%v waiting=%v err=%v", attemptedAfter, waiting, err)
	}
	conn, err := pgx.Connect(ctx, testpostgres.URL(t, f.db))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	if _, err := conn.Exec(ctx, `LISTEN publication_cleanup_hold_wake`); err != nil {
		t.Fatal(err)
	}
	var wakeClient RiverInserter = inserter
	var unlockInstallation func()
	if mode == "installation gate" {
		client, err := river.NewClient(riverdatabasesql.New(f.db.DB), &river.Config{})
		if err != nil {
			t.Fatal(err)
		}
		wakeClient = NewWorkEnqueuer(f.db.DB, client)
		tx, err := f.db.DB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1, $2)`, toolsCoordinationNamespace, toolsInstallationAdmissionKey); err != nil {
			t.Fatal(err)
		}
		unlockInstallation = func() {
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := f.db.NewRaw(`DELETE FROM publication_source_hold WHERE operation_id=?`, f.guard.OperationID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if mode != "reconnect" {
		notifyCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		notification, notifyErr := conn.WaitForNotification(notifyCtx)
		if notifyErr != nil || notification.Payload != location.String()+":"+work.String() {
			t.Fatalf("hold notification = %v, %v", notification, notifyErr)
		}
		err = repo.WakePublicationCleanupHold(ctx, uuid.Nil, location, work, wakeClient)
	} else {
		err = repo.CatchUpPublicationCleanupHoldWaits(ctx, wakeClient)
	}
	if mode == "installation gate" {
		if !errors.Is(err, ErrToolInstallationActive) {
			t.Fatalf("cleanup during installation = %v, want tool gate", err)
		}
		var retained bool
		if err := f.db.NewRaw(`SELECT EXISTS (SELECT 1 FROM publication_source_cleanup_hold_wait WHERE origin_id=?)`, f.guard.OperationID).Scan(ctx, &retained); err != nil || !retained {
			t.Fatalf("wait retained after tool gate = %v, %v", retained, err)
		}
		unlockInstallation()
		if err := repo.WakePublicationCleanupHold(ctx, uuid.Nil, location, work, wakeClient); err != nil {
			t.Fatal(err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
	if err := repo.WakePublicationCleanupHold(ctx, uuid.Nil, location, work, wakeClient); err != nil {
		t.Fatal(err)
	}
	if got := countJobs(); got != before {
		t.Fatalf("released hold queued %d request jobs, want %d", got, before)
	}
	var retained bool
	if err := f.db.NewRaw(`SELECT EXISTS (SELECT 1 FROM publication_source_cleanup_request WHERE originating_operation_id=?)`, f.guard.OperationID).Scan(ctx, &retained); err != nil || retained {
		t.Fatalf("request after release = %v, %v", retained, err)
	}
	var cleanupCount int
	if err := f.db.NewRaw(`SELECT count(*) FROM operation WHERE kind=?`, "cleanup_publication_sources_v1").Scan(ctx, &cleanupCount); err != nil || cleanupCount != 1 {
		t.Fatalf("admitted cleanup operations = %d, %v", cleanupCount, err)
	}
}
