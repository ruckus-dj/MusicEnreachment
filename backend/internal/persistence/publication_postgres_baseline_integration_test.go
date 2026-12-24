//go:build integration

package persistence

import (
	"bytes"
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

// Keep this test serial. The fixture isolates database state, but it does not
// isolate CPU or storage from other measurements. No worker or provider runs.
func TestPublicationR31PostgreSQLBaseline(t *testing.T) {
	f := newPublicationWorkloadFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	repo := NewSetupManagerRepository(testpostgres.CheckOptimisticSQL(t, f.db))
	f.exec(`INSERT INTO scan_pipeline_publication VALUES (?,?)`, f.parent, f.guard.OperationID)

	cover := f.album(f.positions[:2]...)
	coverJob := f.coverJob(cover, f.positions[0])
	f.exec(`UPDATE river_job SET state='running' WHERE id=?`, coverJob)
	children := f.album(f.positions[2:]...)
	childJobs := make([]int64, 0, 3)
	for _, position := range f.positions[2:] {
		childJobs = append(childJobs, f.positionJob(children, position))
	}
	staleChild := AutomaticAlbumPositionArgs{ApplyOperationID: children.parent, Delivery: uuid.New(), PositionID: f.positions[2]}
	f.job(staleChild.Kind(), PublicationAutoAlbumQueue, "running", map[string]any{
		"apply_operation_id": staleChild.ApplyOperationID, "delivery": staleChild.Delivery, "position_id": staleChild.PositionID,
	})
	planner := PublicationAutoAlbumArgs{ApplyOperationID: cover.parent, Delivery: cover.delivery}
	plannerJob := f.job(planner.Kind(), PublicationAutoAlbumQueue, "running", map[string]any{
		"apply_operation_id": planner.ApplyOperationID, "delivery": planner.Delivery,
	})

	replacement := f.baselineTrackClaims(ctx, repo)

	// Both the cover and track are active on position 0. Position 1 has
	// no delivery of its own: a shared cover gates it. Positions 2–4 own
	// ready children, despite a stale delivery for position 2.
	workload, unknown, err := readScanPipelinePublicationWorkload(ctx, f.db, f.scan, 1, f.asOf)
	want := ScanPipelineWorkload{Active: 1, Ready: 3, WaitingDependency: 1}
	if err != nil || unknown || workload != want {
		t.Fatalf("publication workload = %+v, unknown=%t, sqlstate=%s; want %+v", workload, unknown, deliverydiagnostic.SQLStateOf(err), want)
	}
	var positions, positionRows, plannerRows, trackRows, coverRows int
	err = f.db.NewRaw(`SELECT
		(SELECT count(DISTINCT id) FROM release_track WHERE release_id=?),
		count(*) FILTER (WHERE kind='automatic_album_position_v1'),
		count(*) FILTER (WHERE kind='publication_auto_album_v1'),
		count(*) FILTER (WHERE kind='publish_track_v1'),
		count(*) FILTER (WHERE kind='automatic_album_first_cover_v1')
		FROM river_job`, f.release).Scan(ctx, &positions, &positionRows, &plannerRows, &trackRows, &coverRows)
	if err != nil || positions != 5 || positionRows != 4 || plannerRows != 3 || trackRows != 1 || coverRows != 1 {
		t.Fatalf("fixture counts: positions=%d position_rows=%d planner_rows=%d track_rows=%d cover_rows=%d sqlstate=%s",
			positions, positionRows, plannerRows, trackRows, coverRows, deliverydiagnostic.SQLStateOf(err))
	}
	t.Logf("r31 workload unique_positions=%d seeded_delivery_rows=%d automatic_album_position_v1=%d publication_auto_album_v1=%d publish_track_v1=%d cover_dependency_delivery_rows=%d active=%d ready=%d waiting_dependency=%d",
		positions, positionRows+plannerRows+trackRows+coverRows, positionRows, plannerRows, trackRows, coverRows, workload.Active, workload.Ready, workload.WaitingDependency)

	f.baselineTrackPositionIndependence(ctx, repo, replacement)
	f.baselinePlannerGrantDrift(ctx, repo, planner, plannerJob)
	f.baselinePositionVersionConflict(ctx, repo, AutomaticAlbumPositionArgs{
		ApplyOperationID: children.parent, Delivery: children.delivery, PositionID: f.positions[2],
	}, childJobs[0])
}

// Keep the baseline fixture while requiring cover commits to reuse its
// unstarted successor.
func TestPublicationR31PostgreSQLBaselinePlannerWakes(t *testing.T) {
	f := newPublicationWorkloadFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	db := testpostgres.CheckOptimisticSQL(t, f.db)
	repo := NewSetupManagerRepository(db)
	client, err := river.NewClient(riverdatabasesql.New(f.db.DB), &river.Config{})
	if err != nil {
		t.Fatal("create River inserter")
	}
	library := NewLibraryRepository(db).WithAutomaticFirstCoverWakes(client)
	album := f.album(f.positions...)
	edition, providerRelease := uuid.New(), uuid.New()
	f.exec(testpostgres.ResolvedBindingSQL("release", `WITH provider_row AS (
		INSERT INTO provider(id,code) VALUES (?,'musicbrainz')
		ON CONFLICT (code) DO UPDATE SET code=EXCLUDED.code RETURNING id
	), edition_row AS (
		INSERT INTO provider_release(id,provider_id,provider_key,title)
		SELECT ?,id,?,'Baseline edition' FROM provider_row RETURNING id,provider_id,binding_provider_key
	), binding_destination AS (
		SELECT provider_id,id AS entity_id,?::uuid AS local_id,'manual'::text AS method,
			NULL::text AS decision_origin,binding_provider_key FROM edition_row
	)`), uuid.New(), providerRelease, edition, f.release)
	f.exec(`INSERT INTO publication_automatic_album_cover_demand(apply_operation_id,album_delivery,position_id,edition_id)
		VALUES (?,?,?,?)`, album.parent, album.delivery, f.positions[0], edition)

	args := PublicationAutoAlbumArgs{ApplyOperationID: album.parent, Delivery: album.delivery}
	runningID := f.job(args.Kind(), PublicationAutoAlbumQueue, "running", map[string]any{
		"apply_operation_id": args.ApplyOperationID, "delivery": args.Delivery,
	})
	type wakes struct {
		Running int
		Pending int
	}
	countWakes := func() wakes {
		t.Helper()
		var got wakes
		err := f.db.NewRaw(`SELECT count(*) FILTER (WHERE state='running' AND attempt=1 AND id=?) AS running,
			count(*) FILTER (WHERE state='available' AND attempt=0 AND attempted_at IS NULL) AS pending
			FROM river_job WHERE kind=? AND queue=? AND args=?::jsonb`,
			runningID, args.Kind(), PublicationAutoAlbumQueue, string(mustJSON(args))).Scan(ctx, &got)
		if err != nil {
			t.Fatalf("count exact planner wakes: sqlstate=%s", deliverydiagnostic.SQLStateOf(err))
		}
		return got
	}
	commitFront := func(revision byte) {
		t.Helper()
		// The production repository writes the new front and enqueues through
		// the real River client in the same transaction. No provider is called.
		data := []byte{revision}
		if err := library.SaveCoverArtArchiveFront(ctx, edition.String(), "", data, "image/png"); err != nil {
			t.Fatalf("commit fixture front: %v", err)
		}
		front, err := library.ReadCoverArtArchiveFront(ctx, edition.String())
		if err != nil || !front.Found || !bytes.Equal(front.Data, data) {
			t.Fatalf("front revision did not commit: sqlstate=%s", deliverydiagnostic.SQLStateOf(err))
		}
	}

	// Represent a claimed planner that may have read before the first
	// committed change. No worker consumes jobs in this fixture.
	front, err := library.ReadCoverArtArchiveFront(ctx, edition.String())
	if err != nil || front.Found || countWakes() != (wakes{Running: 1}) {
		t.Fatal("expected a running planner that observed no front and no pending successor")
	}
	commitFront(1)
	first := countWakes()
	if first != (wakes{Running: 1, Pending: 1}) {
		t.Fatalf("first update during a running claim must leave one successor: %+v", first)
	}
	const burst = 3
	for i := range burst {
		commitFront(byte(i + 2))
		got := countWakes()
		if got != first {
			t.Fatalf("commit did not reuse the exact pending successor: %+v", got)
		}
	}
	final := countWakes()
	var attributedToPending bool
	if err := f.db.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM scan_pipeline_album s JOIN river_job j ON j.id=s.job_id
		WHERE s.apply_operation_id=? AND s.completed_at IS NULL
			AND j.kind=? AND j.queue=? AND j.args=?::jsonb AND j.state='available' AND j.attempt=0)`,
		album.parent, args.Kind(), PublicationAutoAlbumQueue, string(mustJSON(args))).Scan(ctx, &attributedToPending); err != nil || !attributedToPending {
		t.Fatalf("scan attribution did not follow the exact pending wake: sqlstate=%s", deliverydiagnostic.SQLStateOf(err))
	}
	t.Logf("r31 planner_wakes producer=cover_front_commit running_claim_seeded=%d commits_without_pending=1 required_pending_successors=%d commits_with_pending=%d extra_pending_successors=%d final_pending_successors=%d",
		final.Running, first.Pending, burst, final.Pending-first.Pending, final.Pending)

	// Exercise the real durable handoff and count the distinct units it
	// creates. The handoff is one step, not a full planner worker run.
	request := PublicationAutoAlbumRequest{
		ApplyOperationID: album.parent, Delivery: album.delivery, ReleaseID: f.release, OutputEpoch: f.guard.Epoch,
	}
	for _, position := range f.positions {
		request.Scope = append(request.Scope, PublicationAutoAlbumPosition{PositionID: position})
	}
	if dispatched, err := repo.DispatchCurrentAutomaticAlbum(ctx, request, f.positions, client); err != nil || !dispatched {
		t.Fatalf("dispatch album positions: dispatched=%t sqlstate=%s", dispatched, deliverydiagnostic.SQLStateOf(err))
	}
	var children int
	if err := f.db.NewRaw(`SELECT count(*) FROM publication_automatic_album_position p JOIN river_job j ON j.id=p.position_job_id
		WHERE p.apply_operation_id=? AND p.album_delivery=? AND NOT p.done AND j.kind=?`,
		album.parent, album.delivery, (AutomaticAlbumPositionArgs{}).Kind()).Scan(ctx, &children); err != nil || children != len(f.positions) {
		t.Fatalf("durable child deliveries=%d sqlstate=%s", children, deliverydiagnostic.SQLStateOf(err))
	}
	if dispatched, err := repo.AutomaticAlbumPositionsAlreadyDispatched(ctx, album.parent, album.delivery); err != nil || !dispatched {
		t.Fatalf("planner replay probe did not see handoff: dispatched=%t sqlstate=%s", dispatched, deliverydiagnostic.SQLStateOf(err))
	}
	t.Logf("r31 planner_handoff dispatch_calls=1 automatic_album_position_delivery_rows=%d early_replay_probe_calls=1 full_planner_worker_runs=unmeasured position_admissions=unmeasured",
		children)
}

func (f publicationWorkloadFixture) baselineTrackClaims(ctx context.Context, repo *SetupManagerRepository) PublicationDeliveryGuard {
	f.t.Helper()
	type durableState struct {
		CandidateGeneration uuid.UUID
		ExpectedGeneration  *uuid.UUID
		Epoch               uuid.UUID
		Phase               string
		ApplicationAttempt  int
	}
	readDurable := func() durableState {
		f.t.Helper()
		var got durableState
		if err := f.db.NewRaw(`SELECT a.candidate_generation,a.expected_generation,a.epoch,a.phase,o.attempt AS application_attempt
			FROM track_publication_attempt a JOIN operation o ON o.id=a.operation_id WHERE a.operation_id=?`,
			f.guard.OperationID).Scan(ctx, &got); err != nil {
			f.t.Fatalf("read durable claim basis: sqlstate=%s", deliverydiagnostic.SQLStateOf(err))
		}
		return got
	}
	claim := func(guard PublicationDeliveryGuard, want PublicationDeliveryClaimOutcome) {
		f.t.Helper()
		if got, err := repo.ClaimPublicationDelivery(ctx, guard); err != nil || got != want {
			f.t.Fatalf("claim = %q, sqlstate=%s; want %q", got, deliverydiagnostic.SQLStateOf(err), want)
		}
		var current PublicationExecutionClaim
		if err := f.db.NewSelect().Model(&current).Where("operation_id=?", guard.OperationID).Scan(ctx); err != nil ||
			!publicationClaimMatches(current, guard) || current.State != "executing" {
			f.t.Fatalf("claim did not persist the exact delivery identity: sqlstate=%s", deliverydiagnostic.SQLStateOf(err))
		}
	}
	queued := readDurable()
	if queued.Phase != "queued" || queued.ExpectedGeneration != nil {
		f.t.Fatal("claim fixture did not start in the queued first-publication phase")
	}
	stampPublicationExecution(f.t, f.db, &f.guard)
	claim(f.guard, PublicationDeliveryAcquired)
	preparing := readDurable()
	queued.Phase = "preparing" // The first claim must advance queued -> preparing.
	if preparing != queued {
		f.t.Fatal("initial claim did not keep the original attempt and enter preparing")
	}

	guard := f.guard
	reacquired := 0
	for range 2 {
		guard.RiverAttempt++
		guard.ClaimUUID, guard.DeliveryToken = uuid.New(), uuid.NewString()
		// Seed a new delivery of the same River job, not a new job row.
		stampPublicationExecution(f.t, f.db, &guard)
		claim(guard, PublicationDeliveryAcquired)
		if readDurable() != preparing {
			f.t.Fatal("reacquisition changed the durable phase or generation")
		}
		reacquired++
	}
	claim(guard, PublicationDeliveryAlreadyOwned)
	if readDurable() != preparing {
		f.t.Fatal("exact replay changed the durable phase or generation")
	}
	f.t.Logf("r31 claims kind=publish_track_v1 seeded_river_attempts=%d claim_calls_before_lock_probe=%d acquired=%d reacquired_without_durable_progress=%d already_owned=1 durable_phase=preparing",
		guard.RiverAttempt, reacquired+2, reacquired+1, reacquired)
	return guard
}

func (f publicationWorkloadFixture) baselineTrackPositionIndependence(ctx context.Context, repo *SetupManagerRepository, guard PublicationDeliveryGuard) {
	f.t.Helper()
	holder, _ := beginPublicationNamespaceBlocker(f.t, ctx, f.db)
	defer func() { _ = holder.Rollback() }()
	if _, err := holder.ExecContext(ctx, `UPDATE release_track SET metadata_revision=metadata_revision+1 WHERE id=?`, guard.ExpectedPositionID); err != nil {
		f.t.Fatalf("hold an uncommitted position edit: %v", err)
	}
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	start := time.Now()
	outcome, err := repo.ClaimPublicationDelivery(probeCtx, guard)
	if err != nil || outcome != PublicationDeliveryAlreadyOwned {
		f.t.Fatalf("claim replay while an uncommitted position edit holds the row = %q, %v", outcome, err)
	}
	if live, err := repo.CheckPublicationDelivery(probeCtx, guard); err != nil || !live {
		f.t.Fatalf("delivery check while an uncommitted position edit holds the row = %t, %v", live, err)
	}
	f.t.Logf("r31 lock kind=publish_track_v1 relation=release_track position_edit=uncommitted claim_calls=1 outcome=already_owned live=true client_probe_us=%d",
		time.Since(start).Microseconds())
}

func (f publicationWorkloadFixture) baselinePlannerGrantDrift(ctx context.Context, repo *SetupManagerRepository, args PublicationAutoAlbumArgs, id int64) {
	f.t.Helper()
	execution := f.baselineAlbumExecution(ctx, id)
	deliveryCtx, _ := automaticAlbumDiagnosticContext(ctx, execution)
	facts := deliverydiagnostic.Facts{Reason: "database_unavailable", Impact: deliverydiagnostic.ImpactFailed, SQLState: "08006"}
	holder, pid := beginPublicationNamespaceBlocker(f.t, ctx, f.db)
	defer func() { _ = holder.Rollback() }()
	if _, err := holder.ExecContext(ctx, `UPDATE river_job SET metadata=metadata || '{"baseline":true}'::jsonb WHERE id=?`, id); err != nil {
		f.t.Fatalf("stage concurrent River metadata edit: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		done <- repo.SettleAutomaticAlbumPlanner(deliveryCtx, args.ApplyOperationID, args.Delivery, true, &facts)
	}()
	waitForPublicationNamespaceBlocker(f.t, ctx, f.db, pid, done)
	// The attempted River write has the old snapshot. Change the grant and
	// commit before it resumes; no prerequisite read may pin the parent.
	editCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if _, err := holder.ExecContext(editCtx, `UPDATE publication_automatic_album SET scope=jsonb_set(scope,'{0,r31_drift}','true')
		WHERE apply_operation_id=? AND album_delivery=?`, args.ApplyOperationID, args.Delivery); err != nil {
		f.t.Fatalf("edit planner grant while diagnostic write is paused: %v", err)
	}
	if err := holder.Commit(); err != nil {
		f.t.Fatalf("commit concurrent grant edit: %v", err)
	}
	if err := <-done; err != nil || deliverydiagnostic.RiverFailureWasPersisted(deliveryCtx) {
		f.t.Fatalf("planner with stale grant did not roll back: %v", err)
	}
	var unchanged bool
	if err := f.db.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM publication_automatic_album a JOIN scan_pipeline_album s USING (apply_operation_id)
		WHERE a.apply_operation_id=? AND a.album_delivery=? AND a.scope->0->>'r31_drift'='true' AND s.completed_at IS NULL
		) AND NOT EXISTS (SELECT 1 FROM automatic_publication_outcome WHERE apply_operation_id=?)
		AND EXISTS (SELECT 1 FROM river_job WHERE id=? AND metadata @> '{"baseline":true}' AND NOT metadata ? 'output')`,
		args.ApplyOperationID, args.Delivery, args.ApplyOperationID, id).Scan(ctx, &unchanged); err != nil || !unchanged {
		f.t.Fatalf("planner with stale grant changed durable state: unchanged=%t sqlstate=%s", unchanged, deliverydiagnostic.SQLStateOf(err))
	}
	if err := repo.SettleAutomaticAlbumPlanner(deliveryCtx, args.ApplyOperationID, args.Delivery, true, &facts); err != nil ||
		!deliverydiagnostic.RiverFailureWasPersisted(deliveryCtx) {
		f.t.Fatalf("fresh planner settlement could not commit: sqlstate=%s", deliverydiagnostic.SQLStateOf(err))
	}
	f.t.Log("r31 grant drift kind=publication_auto_album_v1 action=rollback_then_fresh_settlement_commits")
}

func (f publicationWorkloadFixture) baselinePositionVersionConflict(ctx context.Context, repo *SetupManagerRepository, args AutomaticAlbumPositionArgs, id int64) {
	f.t.Helper()
	f.exec(`UPDATE river_job SET state='running' WHERE id=?`, id)
	execution := f.baselineAlbumExecution(ctx, id)
	snapshot, err := f.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		f.t.Fatalf("begin child snapshot: sqlstate=%s", deliverydiagnostic.SQLStateOf(err))
	}
	defer func() { _ = snapshot.Rollback() }()
	var done bool
	if err := snapshot.NewRaw(`SELECT done FROM publication_automatic_album_position
		WHERE apply_operation_id=? AND position_id=?`, args.ApplyOperationID, args.PositionID).Scan(ctx, &done); err != nil || done {
		f.t.Fatalf("establish unfinished child snapshot: sqlstate=%s", deliverydiagnostic.SQLStateOf(err))
	}
	// Completion changes the row after the older snapshot. The old snapshot
	// can still read readiness, but cannot consume that version.
	if err := repo.CompleteAutomaticAlbumReadyPosition(ctx, args, execution, false, nil); err != nil {
		f.t.Fatalf("commit competing child completion: sqlstate=%s", deliverydiagnostic.SQLStateOf(err))
	}
	ready, err := readAutomaticAlbumReadyPosition(ctx, snapshot, args, execution)
	if err != nil || ready == nil {
		f.t.Fatalf("read-only probe did not see readiness in its older snapshot: sqlstate=%s ready=%t", deliverydiagnostic.SQLStateOf(err), ready != nil)
	}
	operationID := uuid.New()
	err = completeAutomaticAlbumReadyPositionTx(ctx, snapshot, args, execution, "", &operationID)
	state := deliverydiagnostic.SQLStateOf(err)
	if state != "40001" || deliverydiagnostic.DatabaseActionOf(err) != deliverydiagnostic.UpdateAutomaticAlbumPosition {
		f.t.Fatalf("expected a stale MVCC version conflict on consumption: sqlstate=%s", state)
	}
	if err := snapshot.Rollback(); err != nil {
		f.t.Fatalf("rollback child snapshot: sqlstate=%s", deliverydiagnostic.SQLStateOf(err))
	}
	if ready, err := repo.ReadAutomaticAlbumReadyPosition(ctx, args, execution); err != nil || ready != nil {
		f.t.Fatalf("fresh read did not see consumed child: sqlstate=%s ready=%t", deliverydiagnostic.SQLStateOf(err), ready != nil)
	}
	f.t.Logf("r31 stale_version probe=controlled_repeatable_read kind=automatic_album_position_v1 statement=consume_ready_automatic_album_position relation=publication_automatic_album_position sqlstate=%s count=1 action=rollback_then_fresh_read_consumed production_worker_sqlstate=unmeasured", state)
}

func (f publicationWorkloadFixture) baselineAlbumExecution(ctx context.Context, id int64) AutomaticAlbumJobExecution {
	f.t.Helper()
	execution := AutomaticAlbumJobExecution{ID: id}
	if err := f.db.NewRaw(`SELECT attempt,attempted_at FROM river_job WHERE id=? AND state='running'`, id).
		Scan(ctx, &execution.Attempt, &execution.AttemptedAt); err != nil || execution.AttemptedAt == nil {
		f.t.Fatalf("read running album delivery stamp: sqlstate=%s", deliverydiagnostic.SQLStateOf(err))
	}
	return execution
}
