//go:build integration

package persistence

import (
	"database/sql"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestScanPipelineAttemptSnapshotMixedMatchingWorkload(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	inventory := NewSourceInventoryRepository(db)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	scan, _ := seedScanPipelineErrorLineage(t, db)
	provider, source := uuid.New(), uuid.New()
	exec(`INSERT INTO provider(id,code) VALUES(?,'snapshot-matching')`, provider)
	exec(`INSERT INTO provider_source(id,provider_id,namespace,endpoint,configuration_identity)
		VALUES(?,?,'snapshot-matching','https://musicbrainz.invalid/ws/2','test')`, source, provider)
	createRun := func(attempt int, state string) uuid.UUID {
		t.Helper()
		run, group := uuid.New(), uuid.New()
		exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot) VALUES(?,'matching_evaluation_v1','running',?,'{}')`, run, state)
		exec(`INSERT INTO matching_run(id,operation_id,plan_admission_key,plan_digest,immutable_plan,
			grouping_revision,grouping_epoch,provider_source_id,provider_configuration_identity,policy_version,state)
			VALUES(?,?,?,?,'{}',1,1,?,'test','test',?)`, run, run, run.String(), make([]byte, 32), source, state)
		exec(`INSERT INTO scan_pipeline_match_request VALUES(?,?,?,1,false)`, scan.ScanID, attempt, group)
		exec(`INSERT INTO scan_pipeline_match_admission(group_id,generation,run_id,acknowledged_at)
			VALUES(?,1,?,clock_timestamp())`, group, run)
		return run
	}
	bindJob := func(operation uuid.UUID, kind, queue, state, offset string) int64 {
		t.Helper()
		var job int64
		if err := db.NewRaw(`INSERT INTO river_job(kind,args,state,queue,attempt,attempted_at,scheduled_at)
			VALUES(?,jsonb_build_object('operation_id',?::text),?::river_job_state,?,1,now()-interval '1 minute',now()+?::interval)
			RETURNING id`, kind, operation, state, queue, offset).Scan(ctx, &job); err != nil {
			t.Fatal(err)
		}
		exec(`UPDATE operation SET river_job_id=? WHERE id=?`, job, operation)
		return job
	}
	running, waiting := createRun(1, "running"), createRun(1, "waiting_provider")
	job := bindJob(running, "matching_evaluation_v1", MatchingLocalQueue, "running", "-1 minute")
	exec(`INSERT INTO matching_delivery(run_id,river_job_id,operation_attempt) VALUES(?,?,1)`, running, job)
	exec(`UPDATE matching_run SET current_river_job_id=?,active_river_job_id=?,active_river_attempt=1,
		execution_epoch=2,active_execution_epoch=2 WHERE id=?`, job, job, running)
	providerRequest := func(parent uuid.UUID, state string) uuid.UUID {
		t.Helper()
		child := uuid.New()
		exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,provider_source_id,provider_configuration_identity,
			provider_cache_key,finished_at,safe_error) VALUES(?,'provider_release_lookup',?,'fetch','{}',?,'test',?,
			CASE WHEN ?='failed' THEN now() END,CASE WHEN ?='failed' THEN 'lookup failed' END)`,
			child, state, source, child.String(), state, state)
		exec(`INSERT INTO matching_provider_dependency(parent_run_id,request_id,cache_key) VALUES(?,?,?)`, parent, child, child.String())
		return child
	}
	due := providerRequest(waiting, "queued")
	bindJob(due, "provider_fetch_v1", MusicBrainzFetchQueue, "retryable", "-1 minute")
	later := providerRequest(waiting, "running")
	bindJob(later, "provider_fetch_v1", MusicBrainzFetchQueue, "retryable", "1 hour")
	bad := providerRequest(waiting, "queued")
	bindJob(bad, "provider_fetch_v1", "other-queue", "scheduled", "1 hour")
	providerRequest(waiting, "failed")

	// This child is recorded after the parent's frozen end and must not be
	// reachable even though the same operation row is now running.
	ended := createRun(1, "running")
	exec(`INSERT INTO scan_pipeline_operation_end(operation_id,stage,settled_at) VALUES(?,'failed',now()-interval '1 hour')`, ended)
	late := providerRequest(ended, "queued")
	bindJob(late, "provider_fetch_v1", MusicBrainzFetchQueue, "scheduled", "1 hour")

	// A second attempt of the same scan must not contribute even when its
	// successor has a valid current delivery.
	exec(`INSERT INTO scan_pipeline_run(scan_operation_id,scan_attempt,started_at,scan_finished_at)
		VALUES(?,2,now(),now())`, scan.ScanID)
	unrelated := createRun(2, "waiting_provider")
	unrelatedDue := providerRequest(unrelated, "queued")
	bindJob(unrelatedDue, "provider_fetch_v1", MusicBrainzFetchQueue, "scheduled", "-1 minute")
	assertWorkload := func(want ScanPipelineWorkload) {
		t.Helper()
		snapshot, err := inventory.ReadScanPipelineAttemptSnapshot(ctx, scan.ScanID, 1)
		if err != nil {
			t.Fatal(err)
		}
		if got := snapshot.Workload["matching"]; got != want {
			t.Fatalf("matching workload = %+v, want %+v (%+v)", got, want, snapshot.Workload)
		}
		if snapshot.CurrentErrors.Matching == nil || *snapshot.CurrentErrors.Matching != 1 || snapshot.AsOf.IsZero() {
			t.Fatalf("missing current matching error or clock: %+v", snapshot)
		}
	}
	assertWorkload(ScanPipelineWorkload{Active: 1, Ready: 1, WaitingDependency: 1, Delayed: 1, Blocked: 1, Failed: 1})
	exec(`UPDATE matching_run SET active_river_attempt=2 WHERE id=?`, running)
	assertWorkload(ScanPipelineWorkload{Ready: 1, WaitingDependency: 1, Delayed: 1, Blocked: 2, Failed: 1})
	exec(`UPDATE matching_delivery SET consumed_at=now() WHERE run_id=?`, running)
	assertWorkload(ScanPipelineWorkload{Ready: 1, WaitingDependency: 1, Delayed: 1, Blocked: 2, Failed: 1})
}

func TestScanPipelineAttemptSnapshotScanFenceAndFrozenResult(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	inventory := NewSourceInventoryRepository(db)
	scan, _ := seedScanPipelineErrorLineage(t, db)
	frozen, err := inventory.ReadScanPipelineStatus(ctx, scan.ScanID, 1)
	if err != nil || frozen.FinishedAt == nil {
		t.Fatalf("freeze first attempt: %+v, %v", frozen, err)
	}
	readResult := func(attempt int) sql.NullString {
		t.Helper()
		var result sql.NullString
		if err := db.NewRaw(`SELECT result::text FROM scan_pipeline_run WHERE scan_operation_id=? AND scan_attempt=?`,
			scan.ScanID, attempt).Scan(ctx, &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	raw := readResult(1)
	root := uuid.New()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO source_root(id,configured_path,display_name,processing_mode) VALUES(?,'/snapshot','snapshot','in_place')`, root)
	var job int64
	if err := db.NewRaw(`INSERT INTO river_job(kind,args,state,queue,attempt,attempted_at)
		VALUES('scan_source_v1',jsonb_build_object('operation_id',?::text),'running','source-scan',1,now())
		RETURNING id`, scan.ScanID).Scan(ctx, &job); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE operation SET state='running',finished_at=NULL,attempt=2,river_job_id=?,target_source_root_id=?,
		input_snapshot=jsonb_build_object('schema_version',?::int,'source_root_id',?::text) WHERE id=?`,
		job, root, SourceScanSnapshotVersion, root, scan.ScanID)
	exec(`INSERT INTO scan_pipeline_run(scan_operation_id,scan_attempt,started_at) VALUES(?,2,now())`, scan.ScanID)
	read := func(attempt int) ScanPipelineAttemptSnapshot {
		t.Helper()
		snapshot, err := inventory.ReadScanPipelineAttemptSnapshot(ctx, scan.ScanID, attempt)
		if err != nil {
			t.Fatal(err)
		}
		return snapshot
	}
	latest := read(2)
	if latest.Workload["scan"] != (ScanPipelineWorkload{Active: 1}) || latest.Status.FinishedAt != nil || readResult(2).Valid {
		t.Fatalf("running attempt = %+v", latest)
	}
	older := read(1)
	if _, ok := older.Workload["scan"]; ok || !reflect.DeepEqual(frozen, older.Status) || readResult(1) != raw {
		t.Fatalf("old attempt changed: got %+v and %v, want %+v and %v", older, readResult(1), frozen, raw)
	}
	exec(`UPDATE river_job SET state='retryable',scheduled_at=now()+interval '1 hour' WHERE id=?`, job)
	if got := read(2).Workload["scan"]; got != (ScanPipelineWorkload{Delayed: 1}) {
		t.Fatalf("scheduled retry = %+v", got)
	}
	exec(`UPDATE river_job SET queue='other-queue' WHERE id=?`, job)
	if got := read(2).Workload["scan"]; got != (ScanPipelineWorkload{Blocked: 1}) {
		t.Fatalf("mismatched delivery = %+v", got)
	}
	if _, err := inventory.ReadScanPipelineAttemptSnapshot(ctx, scan.ScanID, 3); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("missing attempt error = %v, want sql.ErrNoRows", err)
	}
}

func TestScanPipelineAttemptSnapshotPreservesPartialWorkload(t *testing.T) {
	t.Parallel()
	f := newPublicationWorkloadFixture(t)
	f.exec(`INSERT INTO scan_pipeline_publication VALUES (?,?)`, f.parent, f.guard.OperationID)
	f.claim()
	legacy := f.album(f.positions[1])
	// Without the retained planner grant there is an unfinished album, but
	// no reliable way to attribute it to a publication position.
	f.exec(`DELETE FROM publication_automatic_album WHERE apply_operation_id=?`, legacy.parent)
	inventory := NewSourceInventoryRepository(f.db)
	read := func() ScanPipelineAttemptSnapshot {
		t.Helper()
		snapshot, err := inventory.ReadScanPipelineAttemptSnapshot(t.Context(), f.scan, 1)
		if err != nil {
			t.Fatal(err)
		}
		return snapshot
	}
	want := ScanPipelineWorkload{Active: 1, Partial: true}
	if got := read().Workload["publication"]; got != want {
		t.Fatalf("publication workload = %+v, want %+v", got, want)
	}
	f.exec(`DELETE FROM scan_pipeline_publication WHERE operation_id=?`, f.guard.OperationID)
	if got, ok := read().Workload["publication"]; ok {
		t.Fatalf("unattributable workload should be absent, got %+v", got)
	}
}

func TestScanPipelineAttemptSnapshotSeparatesPublicationFailuresFromErrors(t *testing.T) {
	t.Parallel()
	f := newPublicationWorkloadFixture(t)
	for range 3 {
		op := uuid.New()
		f.exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at,safe_error)
			VALUES (?,'publish_track_v1','failed','failed',
			jsonb_build_object('version',1,'position_id',?::text,'output_epoch',?::text,'intent_kind','audio'),
			now(),'track publication failed')`, op, f.positions[0], f.guard.Epoch)
		f.exec(`INSERT INTO scan_pipeline_publication VALUES (?,?)`, f.parent, op)
	}

	// This failed automatic album has exact release-level evidence, but no
	// retained position scope. It remains visible as a current artwork error.
	artwork := currentArtworkIssueFixture{t: t, db: f.db, artist: uuid.New(), now: time.Now().UTC()}
	if err := f.db.NewRaw(`INSERT INTO provider(id,code) VALUES (?,'musicbrainz')
		ON CONFLICT (code) DO UPDATE SET code=EXCLUDED.code RETURNING id`, uuid.New()).Scan(t.Context(), &artwork.provider); err != nil {
		t.Fatal(err)
	}
	artwork.exec(`INSERT INTO local_artist(id,name) VALUES (?,'Artwork release artist')`, artwork.artist)
	release, edition := artwork.release()
	f.exec(`INSERT INTO scan_pipeline_publication VALUES (?,?)`, f.parent, artwork.failure(release, edition, artwork.now, false))

	snapshot, err := NewSourceInventoryRepository(f.db).ReadScanPipelineAttemptSnapshot(t.Context(), f.scan, 1)
	if err != nil {
		t.Fatal(err)
	}
	if got := snapshot.Workload["publication"].Failed; got != 1 {
		t.Fatalf("failed publication positions = %d, want 1", got)
	}
	if got := snapshot.CurrentErrors.Publication; got == nil || *got != 4 {
		t.Fatalf("current publication errors = %+v, want 4", snapshot.CurrentErrors)
	}
	want := []ScanPipelineArtworkFailure{{Reason: ScanPipelineAutomaticAlbumCoverUnavailable, ReleaseID: release}}
	if !reflect.DeepEqual(snapshot.CurrentErrors.ArtworkFailures, want) {
		t.Fatalf("current artwork errors = %+v, want %+v", snapshot.CurrentErrors.ArtworkFailures, want)
	}
}

func TestScanPipelineAttemptSnapshotRecheckRequiresEligibleRoute(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	inventory := NewSourceInventoryRepository(db)
	scan, parent := seedScanPipelineErrorLineage(t, db)
	recheck := uuid.New()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	assertWorkload := func(want ScanPipelineWorkload) {
		t.Helper()
		snapshot, err := inventory.ReadScanPipelineAttemptSnapshot(ctx, scan.ScanID, scan.Attempt)
		if err != nil {
			t.Fatal(err)
		}
		if got := snapshot.Workload["matching"]; got != want {
			t.Fatalf("matching recheck workload = %+v, want %+v", got, want)
		}
	}
	exec(`INSERT INTO matching_local_recheck(id,local_apply_operation_id,state,next_recheck_at,incumbent_snapshot)
		VALUES(?,?,'waiting',now()-interval '1 hour','{"version":1}')`, recheck, parent)
	assertWorkload(ScanPipelineWorkload{Blocked: 1})
	exec(`UPDATE matching_local_recheck SET next_recheck_at=now()+interval '1 hour' WHERE id=?`, recheck)
	assertWorkload(ScanPipelineWorkload{Blocked: 1})
	exec(`INSERT INTO river_job(kind,args,state,queue,scheduled_at)
		SELECT ?,jsonb_build_object('recheck_id',id,'due_at',next_recheck_at),'pending',?,next_recheck_at
		FROM matching_local_recheck WHERE id=?`, MatchingLocalRecheckDueJobKind, MatchingLocalRecheckQueue, recheck)
	assertWorkload(ScanPipelineWorkload{Blocked: 1})
	exec(`UPDATE river_job SET state='scheduled' WHERE args->>'recheck_id'=?::text`, recheck)
	assertWorkload(ScanPipelineWorkload{Delayed: 1})

	exec(`UPDATE matching_local_recheck SET next_recheck_at=now()-interval '1 hour' WHERE id=?`, recheck)
	// The otherwise valid route refers to the previous obligation version.
	assertWorkload(ScanPipelineWorkload{Blocked: 1})
	exec(`UPDATE river_job job SET state='available', scheduled_at=r.next_recheck_at,
		args=jsonb_set(job.args,'{due_at}',to_jsonb(r.next_recheck_at))
		FROM matching_local_recheck r WHERE r.id=? AND job.args->>'recheck_id'=r.id::text`, recheck)
	assertWorkload(ScanPipelineWorkload{Ready: 1})
}
