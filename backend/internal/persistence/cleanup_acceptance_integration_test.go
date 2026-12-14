//go:build integration

package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

// This deliberately uses a real migrated PostgreSQL database: cleanup admission
// must commit the operation, its snapshot, and its one-shot River delivery as a
// single transaction while holding the output admission gate.
type cleanupAcceptanceInserter struct {
	called  int
	args    river.JobArgs
	options *river.InsertOpts
	jobID   int64
	err     error
}

func (inserter *cleanupAcceptanceInserter) InsertTx(_ context.Context, _ *sql.Tx, args river.JobArgs, options *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	inserter.called++
	inserter.args, inserter.options = args, options
	if inserter.err != nil {
		return nil, inserter.err
	}
	return &rivertype.JobInsertResult{Job: &rivertype.JobRow{ID: inserter.jobID}}, nil
}

type cleanupAcceptanceArgs struct {
	OperationID uuid.UUID `json:"operation_id"`
}

var cleanupAcceptanceJobID atomic.Int64

func (cleanupAcceptanceArgs) Kind() string { return SourceAnalysisArtifactCleanupJobKind }

func runCleanupAcceptanceAdmissionAndAtomicRollback(t *testing.T, db *bun.DB) {
	ctx := context.Background()
	repo := NewSetupManagerRepository(db)
	artifactID := insertCleanupAcceptanceArtifactAtRoot(t, ctx, db, SourceAnalysisArtifactCleanupEligible, t.TempDir())
	client := &cleanupAcceptanceInserter{jobID: 981234}
	var factoryID uuid.UUID
	op, err := repo.AdmitSourceAnalysisArtifactCleanupWithArgsFactory(ctx, []uuid.UUID{artifactID}, client, func(id uuid.UUID) river.JobArgs {
		factoryID = id
		return cleanupAcceptanceArgs{OperationID: id}
	}, &river.InsertOpts{MaxAttempts: 7})
	if err != nil {
		t.Fatalf("admit cleanup: %v", err)
	}
	if factoryID == uuid.Nil || op.ID != factoryID || op.Attempt != 1 || op.RiverJobID == nil || *op.RiverJobID != client.jobID {
		t.Fatalf("operation/factory identity mismatch: op=%+v factory=%s", op, factoryID)
	}
	if client.called != 1 || client.options == nil || client.options.MaxAttempts != 1 {
		t.Fatalf("River insert calls/options = %d/%+v, want once and MaxAttempts=1", client.called, client.options)
	}
	jobArgs, ok := client.args.(cleanupAcceptanceArgs)
	if !ok || jobArgs.OperationID != op.ID {
		t.Fatalf("job args = %#v, want operation ID %s", client.args, op.ID)
	}
	var persistedSnapshot []byte
	if err := db.NewRaw(`SELECT input_snapshot FROM operation WHERE id = ?`, op.ID).Scan(ctx, &persistedSnapshot); err != nil {
		t.Fatalf("read operation snapshot: %v", err)
	}
	var snapshot SourceAnalysisArtifactCleanupSnapshot
	if err := json.Unmarshal(persistedSnapshot, &snapshot); err != nil || len(snapshot.ArtifactIDs) != 1 || snapshot.ArtifactIDs[0] != artifactID {
		t.Fatalf("snapshot = %s, %v", persistedSnapshot, err)
	}

	rollbackID := insertCleanupAcceptanceArtifactAtRoot(t, ctx, db, SourceAnalysisArtifactCleanupEligible, t.TempDir())
	failedClient := &cleanupAcceptanceInserter{jobID: 981235, err: errors.New("insert deliberately failed")}
	if _, err := repo.AdmitSourceAnalysisArtifactCleanupWithArgsFactory(ctx, []uuid.UUID{rollbackID}, failedClient, func(id uuid.UUID) river.JobArgs { return cleanupAcceptanceArgs{OperationID: id} }, nil); err == nil {
		t.Fatal("admission succeeded despite River insert failure")
	}
	var operations, jobs int
	if err := db.NewRaw(`SELECT count(*) FROM operation WHERE kind = ? AND input_snapshot @> jsonb_build_object('artifact_ids', jsonb_build_array(?::text))`, SourceAnalysisArtifactCleanupOperationKind, rollbackID).Scan(ctx, &operations); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE id = ?`, failedClient.jobID).Scan(ctx, &jobs); err != nil {
		t.Fatal(err)
	}
	if operations != 0 || jobs != 0 {
		t.Fatalf("failed admission left operation/job rows: %d/%d", operations, jobs)
	}
}

func TestAutomaticSourceAnalysisArtifactCleanupPagingAndAdmission(t *testing.T) {
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	repo := NewSetupManagerRepository(db)
	for range 3 {
		insertCleanupAcceptanceArtifactAtRoot(t, ctx, db, SourceAnalysisArtifactCleanupEligible, t.TempDir())
	}
	var ids []uuid.UUID
	var after uuid.UUID
	for range 3 {
		page, err := repo.ListAutomaticSourceAnalysisArtifactCleanupCandidatesAfter(ctx, after, 1)
		if err != nil || len(page) != 1 {
			t.Fatalf("list after %s: %v, %v", after, page, err)
		}
		after = page[0].ArtifactID
		ids = append(ids, after)
	}
	if page, err := repo.ListAutomaticSourceAnalysisArtifactCleanupCandidatesAfter(ctx, after, 1); err != nil || len(page) != 0 {
		t.Fatalf("list after final ID %s: %v, %v", after, page, err)
	}

	// Reserve the prefix and fail another artifact between listing and
	// automatic admission. Neither may enter the exact automatic snapshot.
	manual := &cleanupAcceptanceInserter{jobID: 765410}
	if _, err := repo.AdmitSourceAnalysisArtifactCleanupWithArgsFactory(ctx, ids[:1], manual, cleanupAcceptanceArgsFactory, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE source_analysis_artifact SET state='cleanup_failed',cleanup_error='failed',cleanup_at=now() WHERE id=?`, ids[1]); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AdmitSourceAnalysisArtifactCleanupWithArgsFactory(ctx, ids, manual, cleanupAcceptanceArgsFactory, nil); err == nil || manual.called != 1 {
		t.Fatalf("manual admission did not reject stale selection: err=%v inserts=%d", err, manual.called)
	}
	page, err := repo.ListAutomaticSourceAnalysisArtifactCleanupCandidatesAfter(ctx, uuid.Nil, 3)
	if err != nil || len(page) != 1 || page[0].ArtifactID != ids[2] {
		t.Fatalf("list with reserved and failed prefix: %v, %v", page, err)
	}
	automatic := &cleanupAcceptanceInserter{jobID: 765411}
	if count, err := repo.AdmitAutomaticSourceAnalysisArtifactCleanup(ctx, ids, automatic, cleanupAcceptanceArgsFactory); err != nil || count != 1 || automatic.called != 1 {
		t.Fatalf("automatic admission: count=%d err=%v inserts=%d", count, err, automatic.called)
	}
	var snapshot []byte
	if err := db.NewRaw(`SELECT input_snapshot FROM operation WHERE river_job_id=?`, automatic.jobID).Scan(ctx, &snapshot); err != nil {
		t.Fatal(err)
	}
	actual, err := decodeCleanupArtifactIDs(snapshot)
	if err != nil || len(actual) != 1 || actual[0] != ids[2] {
		t.Fatalf("automatic snapshot: %s (%v), want only %s", snapshot, err, ids[2])
	}
	if count, err := repo.AdmitAutomaticSourceAnalysisArtifactCleanup(ctx, ids, automatic, cleanupAcceptanceArgsFactory); err != nil || count != 0 || automatic.called != 1 {
		t.Fatalf("fully blocked admission: count=%d err=%v inserts=%d", count, err, automatic.called)
	}
	manualRetry := &cleanupAcceptanceInserter{jobID: 765412}
	if _, err := repo.AdmitSourceAnalysisArtifactCleanupWithArgsFactory(ctx, ids[1:2], manualRetry, cleanupAcceptanceArgsFactory, nil); err != nil || manualRetry.called != 1 {
		t.Fatalf("explicit retry of failed item: err=%v inserts=%d", err, manualRetry.called)
	}
}

func TestRetireIdleSourceAnalysisArtifactsSkipsNonReadyPrefix(t *testing.T) {
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	repo := NewSetupManagerRepository(db)
	for range 2 {
		insertCleanupAcceptanceArtifactAtRoot(t, ctx, db, SourceAnalysisArtifactAcquiring, t.TempDir())
	}
	var ordered []uuid.UUID
	if err := db.NewRaw(`SELECT id FROM source_analysis_artifact ORDER BY work_id`).Scan(ctx, &ordered); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO source_analysis_work_artifact_binding (work_id,artifact_id)
		SELECT work_id,id FROM source_analysis_artifact`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE source_analysis_artifact SET state='ready',staged_size_bytes=5,staged_mtime=now() WHERE id=?`, ordered[1]); err != nil {
		t.Fatal(err)
	}
	if count, err := repo.RetireIdleSourceAnalysisArtifacts(ctx, 1); err != nil || count != 1 {
		t.Fatalf("retire past acquiring prefix: count=%d err=%v", count, err)
	}
	page, err := repo.ListAutomaticSourceAnalysisArtifactCleanupCandidatesAfter(ctx, uuid.Nil, 2)
	if err != nil || len(page) != 1 || page[0].ArtifactID != ordered[1] {
		t.Fatalf("retired candidates: %v, %v", page, err)
	}
}

func runCleanupReservationLocksOnlyOverlappingArtifacts(t *testing.T, db *bun.DB) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	repo := NewSetupManagerRepository(db)
	overlapping := insertCleanupAcceptanceArtifactAtRoot(t, ctx, db, SourceAnalysisArtifactCleanupEligible, t.TempDir())
	disjoint := insertCleanupAcceptanceArtifactAtRoot(t, ctx, db, SourceAnalysisArtifactCleanupEligible, t.TempDir())
	blockedClient := &pausingCleanupInserter{entered: make(chan struct{}), release: make(chan struct{})}
	firstDone := make(chan error, 1)
	go func() {
		_, err := repo.AdmitSourceAnalysisArtifactCleanupWithArgsFactory(ctx, []uuid.UUID{overlapping}, blockedClient,
			cleanupAcceptanceArgsFactory, nil)
		firstDone <- err
	}()
	select {
	case <-blockedClient.entered:
	case err := <-firstDone:
		t.Fatalf("first admission returned before holding the reservation lock: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	secondClient := &cleanupAcceptanceInserter{jobID: 765402}
	overlap := startCoordinationTransaction(t, db, func(ctx context.Context, tx bun.Tx) error {
		return resumeCleanupReservationForTest(ctx, tx, overlapping, secondClient)
	})
	assertWaitingForPostgresLock(t, db, awaitCoordinationPID(t, overlap.pid))

	disjointCtx, cancelDisjoint := context.WithTimeout(ctx, 3*time.Second)
	defer cancelDisjoint()
	disjointClient := &cleanupAcceptanceInserter{jobID: 765403}
	if _, err := repo.AdmitSourceAnalysisArtifactCleanupWithArgsFactory(disjointCtx, []uuid.UUID{disjoint}, disjointClient,
		cleanupAcceptanceArgsFactory, nil); err != nil {
		t.Fatalf("disjoint reservation did not proceed while the first was uncommitted: %v", err)
	}
	close(blockedClient.release)
	assertTransactionSucceeded(t, firstDone)
	assertTransactionSucceeded(t, overlap.done)
	if secondClient.called != 0 {
		t.Fatal("automatic admission reserved an artifact already reserved by the concurrent explicit admission")
	}
}

type pausingCleanupInserter struct {
	entered chan struct{}
	release chan struct{}
}

func (inserter *pausingCleanupInserter) InsertTx(
	ctx context.Context,
	_ *sql.Tx,
	_ river.JobArgs,
	_ *river.InsertOpts,
) (*rivertype.JobInsertResult, error) {
	close(inserter.entered)
	select {
	case <-inserter.release:
		return &rivertype.JobInsertResult{Job: &rivertype.JobRow{ID: 765401}}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func cleanupAcceptanceArgsFactory(id uuid.UUID) river.JobArgs {
	return cleanupAcceptanceArgs{OperationID: id}
}

func resumeCleanupReservationForTest(ctx context.Context, tx bun.Tx, artifactID uuid.UUID, client RiverInserter) error {
	if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
		return err
	}
	var workID uuid.UUID
	if err := tx.NewRaw(`SELECT work_id FROM source_analysis_artifact WHERE id=?`, artifactID).Scan(ctx, &workID); err != nil {
		return err
	}
	return ResumeSourceAnalysisArtifactCleanupTx(ctx, tx, []uuid.UUID{workID}, client)
}

func initializeRiver(t *testing.T, _ context.Context, db *bun.DB) {
	t.Helper()
	driver := riverdatabasesql.New(db.DB)
	if _, err := river.NewClient(driver, &river.Config{}); err != nil {
		t.Fatalf("create River client: %v", err)
	}
}

func insertCleanupAcceptanceArtifactAtRoot(t *testing.T, ctx context.Context, db *bun.DB, state, rootPath string) uuid.UUID {
	t.Helper()
	rootID, locationID, workID, creatorID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	jobID := cleanupAcceptanceJobID.Add(1) + 700000
	artifactID := uuid.New()
	relativeOutputPath := sourcefs.StagedArtifactPath(rootID, workID, artifactID, "music/song.flac")
	for _, queryArgs := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO source_root(id,configured_path,display_name,processing_mode) VALUES(?,?,?,'staged')`, []any{rootID, rootPath, "cleanup acceptance"}},
		{`INSERT INTO source_location(id,source_root_id,relative_path,size_bytes,mtime,last_seen_scan_generation,probe_status) VALUES(?,?,'music/song.flac',5,now(),1,'audio')`, []any{locationID, rootID}},
		{`INSERT INTO source_analysis_work(id,location_id,source_root_id,configured_path,inventory_path,relative_path,size_bytes,mtime,sha256_enabled,origin_scan_operation_id,current_location_id) VALUES(?,?,?,?,?,'music/song.flac',5,now(),true,?,?)`, []any{workID, locationID, rootID, rootPath, rootPath, uuid.New(), locationID}},
		{`INSERT INTO operation(id,kind,state,stage,input_snapshot,attempt,river_job_id,created_at,updated_at,finished_at) VALUES(?,'analyze_source','succeeded','complete','{}',1,?,now(),now(),now())`, []any{creatorID, jobID}},
		{`INSERT INTO source_analysis_work_execution(work_id,operation_id,operation_attempt,job_id,processing_mode) VALUES(?,?,1,?,'staged')`, []any{workID, creatorID, jobID}},
	} {
		if _, err := db.ExecContext(ctx, queryArgs.query, queryArgs.args...); err != nil {
			t.Fatalf("insert cleanup fixture: %v", err)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO source_analysis_artifact(id,work_id,relative_output_path,source_size_bytes,source_mtime,owner_operation_id,owner_operation_attempt,owner_job_id,state) VALUES(?,?,?,5,now(),?,1,?,?)`, artifactID, workID, relativeOutputPath, creatorID, jobID, state); err != nil {
		t.Fatalf("insert artifact: %v", err)
	}
	return artifactID
}
