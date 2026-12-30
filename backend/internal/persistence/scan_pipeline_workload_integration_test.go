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
			grouping_revision,grouping_epoch,provider_source_id,provider_configuration_identity,state)
			VALUES(?,?,?,?,'{}',1,1,?,'test',?)`, run, run, run.String(), make([]byte, 32), source, state)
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
	laterJob := bindJob(later, "provider_fetch_v1", MusicBrainzFetchQueue, "retryable", "1 hour")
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
	// A lost delivery without a resumable request is not a Local wait.
	apply, group := uuid.New(), uuid.New()
	exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot) VALUES(?,'matching_apply_v1','running','waiting_local','{}')`, apply)
	rows, _, _, err := NewSetupManagerRepository(db).ListCurrentOperationsWithIssueCount(ctx, CurrentOperationsFilter{Kind: "matching", Status: "attention"})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, row := range rows {
		if row.ID == apply {
			found = row.DisplayState == "unconfirmed"
		}
	}
	if !found {
		t.Fatal("missing Apply request must remain unconfirmed")
	}
	exec(`INSERT INTO matching_apply_request(group_id,parent_run_id,evaluation_revision,apply_operation_id,schema_version)
		VALUES(?,?,'current',?,3)`, group, waiting, apply)
	assertWorkload(ScanPipelineWorkload{Active: 1, Ready: 1, WaitingDependency: 2, Delayed: 1, Blocked: 1, Failed: 1})
	exec(`INSERT INTO matching_apply_receipt(apply_operation_id,group_id,outcome) VALUES(?,?,'stale')`, apply, group)
	assertWorkload(ScanPipelineWorkload{Active: 1, Ready: 1, WaitingDependency: 1, Delayed: 1, Blocked: 2, Failed: 1})
	exec(`UPDATE operation SET state='succeeded', stage='stale', finished_at=now() WHERE id=?`, apply)
	checkRetry := func(jobID int64, operationID uuid.UUID, kind string) {
		t.Helper()
		snapshot, err := inventory.ReadScanPipelineAttemptSnapshot(ctx, scan.ScanID, 1)
		if err != nil {
			t.Fatal(err)
		}
		got, ok := snapshot.Retries["matching"]
		if len(snapshot.Retries) != 1 || !ok || got.JobID != jobID || got.OperationID != operationID ||
			got.Kind != kind || got.Positions != nil || !got.Partial {
			t.Fatalf("matching retry = %+v, all: %+v", got, snapshot.Retries)
		}
	}
	checkRetry(laterJob, later, "provider_fetch_v1")
	exec(`UPDATE matching_run SET active_river_attempt=2 WHERE id=?`, running)
	assertWorkload(ScanPipelineWorkload{Ready: 1, WaitingDependency: 1, Delayed: 1, Blocked: 2, Failed: 1})
	exec(`UPDATE matching_delivery SET consumed_at=now() WHERE run_id=?`, running)
	assertWorkload(ScanPipelineWorkload{Ready: 1, WaitingDependency: 1, Delayed: 1, Blocked: 2, Failed: 1})
	// A tied registration wins by int64 River ID, not application ID or
	// generic workload precedence. A consumed registration does not retry.
	exec(`UPDATE river_job SET state='retryable',scheduled_at=(SELECT scheduled_at FROM river_job WHERE id=?) WHERE id=?`, laterJob, job)
	checkRetry(laterJob, later, "provider_fetch_v1")
	exec(`UPDATE matching_delivery SET consumed_at=NULL WHERE run_id=?`, running)
	checkRetry(job, running, "matching_evaluation_v1")
	exec(`INSERT INTO scan_pipeline_operation_end(operation_id,stage,settled_at) VALUES(?,'failed',now())`, running)
	checkRetry(laterJob, later, "provider_fetch_v1")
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
	if _, ok := older.Workload["scan"]; ok || !equalScanPipelineHistory(frozen, older.Status) || readResult(1) != raw {
		t.Fatalf("old attempt changed: got %+v and %v, want %+v and %v", older, readResult(1), frozen, raw)
	}
	exec(`UPDATE river_job SET state='retryable',scheduled_at=now()+interval '1 hour' WHERE id=?`, job)
	retrySnapshot := read(2)
	if got := retrySnapshot.Workload["scan"]; got != (ScanPipelineWorkload{Delayed: 1}) {
		t.Fatalf("scheduled retry = %+v", got)
	}
	retry := retrySnapshot.Retries["scan"]
	if len(retrySnapshot.Retries) != 1 || retry.JobID != job || retry.Kind != "scan_source_v1" ||
		retry.OperationID != scan.ScanID || retry.Positions != nil || !retry.Partial ||
		retry.Reason != "reason_unknown" || retry.RiverAttempt == nil || *retry.RiverAttempt != 1 {
		t.Fatalf("scan retry = %+v", retrySnapshot.Retries)
	}
	if retries := read(1).Retries; len(retries) != 0 {
		t.Fatalf("scan retry leaked to prior attempt: %+v", retries)
	}
	future := retry.ScheduledAt
	due, err := readScanPipelineRetries(ctx, db, scan.ScanID, 2, future)
	if err != nil || len(due) != 0 {
		t.Fatalf("due boundary still projects a future retry: %+v, %v", due, err)
	}
	// The same future timestamp as an initial scheduled job is still delayed
	// workload, but not a retry.
	exec(`UPDATE river_job SET state='scheduled',attempt=0,attempted_at=NULL WHERE id=?`, job)
	if initial := read(2); len(initial.Retries) != 0 || initial.Workload["scan"].Delayed != 1 {
		t.Fatalf("initial scheduled scan = %+v", initial)
	}
	exec(`UPDATE river_job SET state='available',attempted_at='2000-01-01 00:00:00+00',
		metadata='{"snoozes":1,"output":{"delivery_attempt":1,"delivery_attempted_at":"2000-01-01T00:00:00Z",
			"delivery_reason":"provider_cooldown","delivery_http_status":429,"untrusted":"secret"}}' WHERE id=?`, job)
	if got := read(2).Retries["scan"]; got.Reason != "provider_cooldown" ||
		got.HTTPStatus == nil || *got.HTTPStatus != 429 || got.DeliveryDiagnostic == nil || !got.ScheduledAt.Equal(future) ||
		got.RiverAttempt == nil || *got.RiverAttempt != 1 {
		t.Fatalf("exact snooze diagnostic = %+v", got)
	}
	exec(`UPDATE river_job SET state='scheduled' WHERE id=?`, job)
	if got := read(2).Retries["scan"]; got.RiverAttempt == nil || *got.RiverAttempt != 1 || got.Reason != "provider_cooldown" {
		t.Fatalf("scheduled snooze lost its exact execution: %+v", got)
	}
	exec(`UPDATE river_job SET attempt=1,attempted_at='2000-01-02 00:00:00+00' WHERE id=?`, job)
	if got := read(2).Retries["scan"]; got.JobID != job || got.Reason != "reason_unknown" ||
		got.DeliveryDiagnostic != nil || got.HTTPStatus != nil || got.RiverAttempt != nil {
		t.Fatalf("stale snooze output reused: %+v", got)
	}
	exec(`UPDATE river_job SET state='available',metadata='{}',errors=ARRAY['{"attempt":1}'::jsonb] WHERE id=?`, job)
	if got := read(2).Retries["scan"]; got.RiverAttempt == nil || *got.RiverAttempt != 1 || got.JobID != job {
		t.Fatalf("short ordinary retry lost its attempt: %+v", got)
	}
	exec(`INSERT INTO operation_delivery_diagnostic(operation_id,operation_attempt,river_job_id,river_attempt,
		river_attempted_at,business_failed,terminal_failure,facts)
		SELECT ?,2,id,attempt,attempted_at,false,false,'{"delivery_reason":"database_error","unsafe":"secret"}'
		FROM river_job WHERE id=?`, scan.ScanID, job)
	if got := read(2).Retries["scan"]; got.Reason != "database_error" || got.DeliveryDiagnostic == nil {
		t.Fatalf("exact persisted diagnosis lost: %+v", got)
	}
	exec(`UPDATE operation_delivery_diagnostic SET operation_attempt=1 WHERE operation_id=?`, scan.ScanID)
	if got := read(2).Retries["scan"]; got.Reason != "reason_unknown" || got.DeliveryDiagnostic != nil {
		t.Fatalf("persisted diagnosis from prior application attempt leaked: %+v", got)
	}
	exec(`UPDATE river_job SET queue='other-queue' WHERE id=?`, job)
	if mismatched := read(2); mismatched.Workload["scan"] != (ScanPipelineWorkload{Blocked: 1}) || len(mismatched.Retries) != 0 {
		t.Fatalf("mismatched delivery = %+v", mismatched)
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
		if len(snapshot.Retries) != 0 {
			t.Fatalf("unexpected retry from obligation timer or non-retry job: %+v", snapshot.Retries)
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
	exec(`UPDATE river_job SET state='retryable',attempt=1,attempted_at=now()-interval '2 hours',
		scheduled_at=now()-interval '1 hour' WHERE args->>'recheck_id'=?::text`, recheck)
	// The derived recheck time is future, but the original River time is due.
	assertWorkload(ScanPipelineWorkload{Delayed: 1})

	exec(`UPDATE matching_local_recheck SET next_recheck_at=now()-interval '1 hour' WHERE id=?`, recheck)
	// The otherwise valid route refers to the previous obligation version.
	assertWorkload(ScanPipelineWorkload{Blocked: 1})
	exec(`UPDATE river_job job SET state='available', scheduled_at=r.next_recheck_at,
		args=jsonb_set(job.args,'{due_at}',to_jsonb(r.next_recheck_at))
		FROM matching_local_recheck r WHERE r.id=? AND job.args->>'recheck_id'=r.id::text`, recheck)
	assertWorkload(ScanPipelineWorkload{Ready: 1})

	var futureJobID int64
	if err := db.NewRaw(`INSERT INTO river_job(kind,args,state,queue,attempt,attempted_at,scheduled_at)
		SELECT ?,jsonb_build_object('recheck_id',id,'due_at',next_recheck_at),'retryable',?,1,now(),now()+interval '1 hour'
		FROM matching_local_recheck WHERE id=? RETURNING id`,
		MatchingLocalRecheckDueJobKind, MatchingLocalRecheckQueue, recheck).Scan(ctx, &futureJobID); err != nil {
		t.Fatal(err)
	}
	// A later retry is not the selected owner while a ready route exists.
	assertWorkload(ScanPipelineWorkload{Ready: 1})
	exec(`UPDATE river_job SET state='running',attempt=2,attempted_at=now(),scheduled_at=now()+interval '2 hours'
		WHERE args->>'recheck_id'=?::text AND id<>?`, recheck, futureJobID)
	// Even with a later scheduled_at, the exact running route wins.
	assertWorkload(ScanPipelineWorkload{Active: 1})
	exec(`DELETE FROM river_job WHERE args->>'recheck_id'=?::text AND id<>?`, recheck, futureJobID)
	snapshot, err := inventory.ReadScanPipelineAttemptSnapshot(ctx, scan.ScanID, scan.Attempt)
	if err != nil {
		t.Fatal(err)
	}
	if got := snapshot.Retries["matching"]; got.JobID != futureJobID || got.Kind != MatchingLocalRecheckDueJobKind ||
		got.Positions != nil || got.OperationID != uuid.Nil || got.RiverAttempt == nil || *got.RiverAttempt != 1 ||
		!got.ScheduledAt.After(snapshot.AsOf) {
		t.Fatalf("selected future recheck route lost: %+v", snapshot.Retries)
	}
}
