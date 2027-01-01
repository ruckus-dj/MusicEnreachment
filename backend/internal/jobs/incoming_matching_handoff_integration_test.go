//go:build integration

package jobs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestIncomingMatchingHandoffRestartsAfterCommitPostgreSQL(t *testing.T) {
	t.Parallel()
	fixture := newAnalysisDispatchFixtureWithMetadata(t)
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()

	// Real analysis commits before there is any grouping/matching listener.
	analysis := fixture.startWithMetadata(t, ctx)
	awaitRiverCompletion(t, ctx, fixture.events, *analysis.RiverJobID)
	stopRiverClient(t, fixture.client)

	grouping := persistence.NewIncomingGroupingRepository(fixture.database)
	if state, err := grouping.State(ctx); err != nil || !state.NeedsRefresh {
		t.Fatalf("grouping state after analysis commit = %+v, %v; want dirty", state, err)
	}
	var eventID uuid.UUID
	if err := fixture.database.NewRaw(`SELECT id FROM incoming_matching_reconcile_event
		WHERE source_operation_id=? AND reason='analysis_success' AND state='pending'`, analysis.ID).Scan(ctx, &eventID); err != nil {
		t.Fatalf("read committed analysis event: %v", err)
	}

	// A second folder of the same root starts real River analysis and stays
	// inside its preparer while the first folder's matching is admitted.
	const secondPath = "still-analyzing/track.flac"
	writeScanDispatchFile(t, filepath.Join(fixture.source, secondPath), "different audio bytes")
	loc := registerAnalysisDispatchLocation(t, ctx, fixture.database, fixture.root, secondPath, 1)
	work := persistence.SourceAnalysisWork{
		ID: uuid.New(), LocationID: loc.ID, SourceRootID: loc.SourceRootID,
		ConfiguredPath: fixture.root.ConfiguredPath, InventoryPath: fixture.root.ConfiguredPath,
		RelativePath: loc.RelativePath, SizeBytes: loc.SizeBytes, Mtime: loc.Mtime,
		OriginScanOperationID: uuid.New(),
	}
	steps := []persistence.SourceAnalysisStepInput{{Step: persistence.SourceStepSHA256, State: "pending"}}
	if err := fixture.inventory.StoreSourceAnalysisWork(ctx, &work, steps); err != nil {
		t.Fatalf("store second folder work: %v", err)
	}
	analysisStarted, releaseAnalysis := make(chan struct{}), make(chan struct{})
	defer close(releaseAnalysis)
	var once sync.Once
	preparer := service.NewSourceAnalysisPreparer(service.SourceAnalysisPreparerConfig{})
	fixture.worker.WithPreparer(workerGroupPreparingFunc(func(ctx context.Context, request service.SourceAnalysisPrepareRequest) service.SourceAnalysisPreparation {
		once.Do(func() { close(analysisStarted) })
		select {
		case <-releaseAnalysis:
		case <-ctx.Done():
		}
		return preparer.Prepare(ctx, request)
	}))

	if err := fixture.registry.SetMusicBrainzConfig(ctx, "self-hosted", "http://127.0.0.1:9"); err != nil {
		t.Fatal(err)
	}
	inserter := newMatchingHandoffInserter(t, fixture.database)
	groups := service.NewIncomingGroups(grouping)
	// Publish A through the normal startup handoff before starting consumers.
	// Then leave LISTEN disconnected so even the last transfer wake is missed.
	drained := make(chan struct{}, 1)
	drain := func(ctx context.Context) error {
		if err := fixture.inventory.DispatchNewMatchingReconciliations(ctx, inserter); err != nil {
			return err
		}
		select {
		case drained <- struct{}{}:
		default:
		}
		return nil
	}
	fixture.client = inserter
	changeB := prepareFolderChanges(t, ctx, fixture)
	stopInitial := startMatchingHandoffForTest(t, ctx, fixture.databaseURL, NewIncomingGroupingPool(groups.RefreshIfNeeded), drain)
	waitMatchingHandoff(t, ctx, drained, "initial handoff")
	stopInitial()
	requests, err := fixture.inventory.ReadPendingCurrentRequests(ctx)
	if err != nil || len(requests) != 1 || requests[0].RequestedGeneration <= requests[0].ReconciledGeneration {
		t.Fatalf("ready folder obligation: %+v %v", requests, err)
	}
	ready := requests[0]
	var dispatched uuid.UUID
	if err := fixture.database.NewRaw(`SELECT id FROM incoming_matching_reconcile_event WHERE reason='current' AND state='dispatched'`).Scan(ctx, &dispatched); err != nil {
		t.Fatal(err)
	}
	if err := changeB(ctx); err != nil {
		t.Fatal(err)
	}
	blocked, stable := make(chan struct{}), make(chan struct{})
	store := &changingFolderStore{IncomingGroupingRepository: grouping, change: changeB}
	background := service.NewIncomingGroups(store)
	groupingPool := NewIncomingGroupingPool(func(ctx context.Context) error {
		if store.attempts == 3 {
			close(blocked)
			select {
			case <-stable:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return background.RefreshIfNeeded(ctx)
	})
	factory := service.NewProviderFactory(fixture.registry, nil, nil, nil, nil)
	cache := persistence.NewProviderCacheRepository(fixture.database)
	provider := service.NewProviderFetchService(fixture.registry, factory, cache)
	reconcile := service.NewIncomingMatchingReconciliation(
		groups.WithScheduledRefresh(groupingPool.RefreshIfNeeded),
		grouping,
		provider,
		fixture.setup,
		inserter,
		fixture.inventory,
	)
	matchingStarted := make(chan struct{}, 1)
	client, pool, err := StartWithWorkers(t.Context(), fixture.databaseURL, fixture.database.DB, func(workers *river.Workers) {
		river.AddWorker(workers, fixture.worker)
		river.AddWorker(workers, NewIncomingMatchingReconcileWorker(fixture.inventory, reconcile))
		// Record that River started matching without making a provider request.
		river.AddWorker(workers, river.WorkFunc(func(context.Context, *river.Job[service.MatchingEvaluationOperationArgs]) error {
			select {
			case matchingStarted <- struct{}{}:
			default:
			}
			return nil
		}))
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stopRiverClient(t, client)
		pool.Close()
	})
	fixture.client = client
	second := enqueueMatchingHandoffAnalysis(t, ctx, fixture, work.ID, time.Time{})
	waitMatchingHandoff(t, ctx, analysisStarted, "second folder to start analysis")

	awaitIncomingMatchingReconcileEventDone(t, ctx, fixture.inventory, eventID)
	awaitIncomingMatchingReconcileEventDone(t, ctx, fixture.inventory, dispatched)
	var pending uuid.UUID
	if err := fixture.database.NewRaw(`SELECT id FROM incoming_matching_reconcile_event WHERE reason='current' AND state='pending'`).Scan(ctx, &pending); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	stopHandoff := recoverFolderHandoff(t, ctx, groupingPool, grouping, fixture.inventory, inserter, drain, &logs)
	waitMatchingHandoff(t, ctx, blocked, "retry after three conflicts")
	state, err := grouping.State(ctx)
	if err != nil || !state.NeedsRefresh {
		t.Fatalf("lost dirty marker after failed pass: %+v %v", state, err)
	}
	eventBefore, err := fixture.inventory.GetIncomingMatchingReconciliationEvent(ctx, pending)
	if err != nil || eventBefore.State != "pending" || eventBefore.RegisteredJobID != nil {
		t.Fatalf("premature dispatch: %+v %v", eventBefore, err)
	}
	if got, err := fixture.inventory.ReadPendingCurrentRequests(ctx); err != nil || len(got) != 1 || got[0] != ready {
		t.Fatalf("changed generation while dirty: %+v %v", got, err)
	}
	if countScanDispatchRows(t, ctx, fixture.database, "SELECT count(*) FROM matching_run_target") != 0 {
		t.Fatal("admitted a target before successful grouping")
	}
	close(stable)
	awaitIncomingMatchingReconcileEventDone(t, ctx, fixture.inventory, pending)
	waitMatchingHandoff(t, ctx, matchingStarted, "first folder to start matching")
	stopHandoff()
	checkFolderPassLogs(t, &logs)
	if after, err := grouping.State(ctx); err != nil || after.NeedsRefresh || after.Revision != state.Revision+1 {
		t.Fatalf("stable pass did not publish: %+v %v", after, err)
	}
	current, err := fixture.inventory.GetIncomingMatchingReconciliationEvent(ctx, pending)
	if err != nil || current.RegisteredJobID == nil {
		t.Fatalf("missing successor delivery: %+v %v", current, err)
	}
	if err := NewIncomingMatchingReconcileWorker(fixture.inventory, reconcile).Work(ctx, &river.Job[persistence.IncomingMatchingReconcileJobArgs]{
		JobRow: &rivertype.JobRow{ID: *current.RegisteredJobID, Attempt: 1},
		Args:   persistence.IncomingMatchingReconcileJobArgs{EventID: pending},
	}); err != nil {
		t.Fatalf("replayed current: %v", err)
	}
	if countScanDispatchRows(t, ctx, fixture.database, `SELECT count(*) FROM matching_run_target t
		JOIN incoming_matching_generation g ON g.group_id=t.group_id
		WHERE g.group_id=? AND t.reconciliation_generation=? AND g.requested_generation=t.reconciliation_generation
		AND g.reconciled_generation=g.requested_generation`, ready.GroupID, ready.RequestedGeneration) != 1 {
		t.Fatal("expected exactly one accepted and acknowledged generation of folder A")
	}
	if operation := fixture.readOperation(t, ctx, second.ID); operation.State != "running" {
		t.Fatalf("second analysis = %s; want running while first folder matches", operation.State)
	}
	var matched []string
	if err := fixture.database.NewRaw(`SELECT string_agg(member.relative_path, ',' ORDER BY member.relative_path)
		FROM matching_run_target target JOIN incoming_group_member_location member ON member.group_id=target.group_id
		GROUP BY target.run_id`).Scan(ctx, &matched); err != nil {
		t.Fatal(err)
	}
	if len(matched) != 1 || matched[0] != fixture.track.RelativePath {
		t.Fatalf("matching targets = %v; want only %q", matched, fixture.track.RelativePath)
	}

	original, err := fixture.inventory.GetIncomingMatchingReconciliationEvent(ctx, eventID)
	if err != nil || original.RegisteredJobID == nil {
		t.Fatalf("read completed source event = %+v, %v", original, err)
	}
	// Restart only the handoff for a clean replay. No new work is submitted in
	// this phase; the already-completed event must retain its old delivery.
	select {
	case <-drained:
	default:
	}
	startMatchingHandoffForTest(t, ctx, fixture.databaseURL, NewIncomingGroupingPool(groups.RefreshIfNeeded), drain)
	waitMatchingHandoff(t, ctx, drained, "clean restart handoff")
	readCounts := func() (persistence.IncomingGroupingState, int) {
		t.Helper()
		state, err := grouping.State(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return state, countMatchingHandoffJobs(t, ctx, fixture.database)
	}
	before, beforeJobs := readCounts()
	for range 3 {
		if _, err := fixture.database.NewRaw(`SELECT pg_notify(?, '')`, persistence.IncomingMatchingWakeChannel).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	waitMatchingHandoff(t, ctx, drained, "duplicate signal handoff")
	event, err := fixture.inventory.GetIncomingMatchingReconciliationEvent(ctx, eventID)
	if err != nil || event.State != "done" || event.RegisteredJobID == nil || *event.RegisteredJobID != *original.RegisteredJobID {
		t.Fatalf("replayed source event = %+v, %v; want completed original delivery", event, err)
	}
	if after, afterJobs := readCounts(); before != after || beforeJobs != afterJobs {
		t.Fatalf("duplicate signals changed grouping or deliveries: before=(%+v, %d) after=(%+v, %d)",
			before, beforeJobs, after, afterJobs)
	}
}

// Use the normal SHA commit fence on distinct files in B. Keep their River
// jobs scheduled so only the test can release these four prepared results.
func prepareFolderChanges(t *testing.T, ctx context.Context, f analysisDispatchFixture) func(context.Context) error {
	t.Helper()
	var results []persistence.SourceSHA256Apply
	for i := range 4 {
		path := fmt.Sprintf("still-analyzing/change-%d.flac", i)
		content := "synthetic " + path
		writeScanDispatchFile(t, filepath.Join(f.source, path), content)
		loc := registerAnalysisDispatchLocation(t, ctx, f.database, f.root, path, 1)
		work := persistence.SourceAnalysisWork{
			ID: uuid.New(), LocationID: loc.ID, SourceRootID: loc.SourceRootID,
			ConfiguredPath: f.root.ConfiguredPath, InventoryPath: f.root.ConfiguredPath,
			RelativePath: path, SizeBytes: loc.SizeBytes, Mtime: loc.Mtime, OriginScanOperationID: uuid.New(),
		}
		if err := f.inventory.StoreSourceAnalysisWork(ctx, &work, []persistence.SourceAnalysisStepInput{{Step: persistence.SourceStepSHA256, State: "pending"}}); err != nil {
			t.Fatal(err)
		}
		op := enqueueMatchingHandoffAnalysis(t, ctx, f, work.ID, time.Now().Add(time.Hour))
		delivery := persistence.SourceAnalysisOperationDelivery{Attempt: op.Attempt, JobID: *op.RiverJobID}
		if _, _, _, err := f.inventory.StartNormalizedSourceAnalysisDelivery(ctx, op.ID, delivery, f.platform.Platform.GOOS, f.platform.Platform.GOARCH); err != nil {
			t.Fatal(err)
		}
		attempt, err := f.inventory.ClaimSourceAnalysisStep(ctx, persistence.SourceStepClaim{
			WorkID: work.ID, OperationID: op.ID, OperationAttempt: op.Attempt, JobID: delivery.JobID, Step: persistence.SourceStepSHA256,
		})
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256([]byte(content))
		results = append(results, persistence.SourceSHA256Apply{
			WorkID: work.ID, OperationID: op.ID, OperationAttempt: op.Attempt, JobID: delivery.JobID,
			StepAttempt: attempt, SHA256: digest[:], CalculatedAt: time.Now().UTC(), Algorithm: "sha256",
		})
	}
	return func(ctx context.Context) error {
		if len(results) == 0 {
			return errors.New("unexpected additional source change")
		}
		_, err := f.inventory.ApplySourceSHA256(ctx, results[0])
		results = results[1:]
		return err
	}
}

type changingFolderStore struct {
	*persistence.IncomingGroupingRepository
	change   func(context.Context) error
	attempts int
}

func (s *changingFolderStore) RefreshIfNeeded(ctx context.Context, compute persistence.IncomingGroupingCompute) error {
	return s.IncomingGroupingRepository.RefreshIfNeeded(ctx, func(c []persistence.IncomingGroupingCapture, g []persistence.IncomingGroupingGroup) ([]persistence.IncomingGroupingGroup, error) {
		result, err := compute(c, g)
		s.attempts++
		if err == nil && s.attempts <= 3 {
			err = s.change(ctx)
		}
		return result, err
	})
}

// One controlled tick of the production recovery path with LISTEN offline.
func recoverFolderHandoff(t *testing.T, parent context.Context, pool *IncomingGroupingPool, grouping *persistence.IncomingGroupingRepository, inventory *persistence.SourceInventoryRepository, inserter persistence.RiverInserter, drain func(context.Context) error, logs *bytes.Buffer) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(parent)
	dispatch := make(chan struct{}, 1)
	logger := slog.New(slog.NewJSONHandler(logs, nil))
	recovery := IncomingMatchingHandoffRecovery{
		GroupingDirty: func(ctx context.Context) (bool, error) {
			state, err := grouping.State(ctx)
			return state.NeedsRefresh, err
		},
		RecoverOutbox: func(ctx context.Context) error {
			return inventory.RecoverMatchingReconciliationBatch(ctx, inserter, nil)
		},
	}
	recovery.recoverOnce(ctx, pool, logger)
	var wg sync.WaitGroup
	wg.Go(func() { pool.run(ctx, dispatch, logger) })
	wg.Go(func() { runIncomingMatchingDispatch(ctx, dispatch, drain, logger, pool.setDispatchRunning) })
	stop := func() { cancel(); wg.Wait() }
	t.Cleanup(stop)
	return stop
}

func checkFolderPassLogs(t *testing.T, logs *bytes.Buffer) {
	t.Helper()
	var failed, published int
	for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
		var event map[string]any
		if err := json.Unmarshal(line, &event); err != nil {
			t.Fatal(err)
		}
		if event["msg"] != "refresh incoming grouping" || event["computations"] == float64(0) {
			continue
		}
		if event["diagnostic_ref"] != nil || event["handoff"] != true || event["duration_ms"] == nil {
			t.Fatalf("unexpected background attribution: %v", event)
		}
		if event["success"] == false && event["computations"] == float64(3) && event["cas_attempts"] == float64(3) &&
			event["cas_conflicts"] == float64(3) && event["grouping_comparison"] != nil {
			failed++
		} else if failed == 1 && event["success"] == true && event["computations"] == float64(1) &&
			event["cas_attempts"] == float64(1) && event["cas_conflicts"] == float64(0) && event["grouping_comparison"] == nil {
			published++
		} else {
			t.Fatalf("unexpected grouping pass: %v", event)
		}
	}
	if failed != 1 || published != 1 {
		t.Fatalf("background failed=%d published=%d", failed, published)
	}
}

func TestIncomingMatchingHandoffKeepsNewSignalDuringGroupingPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	grouping := persistence.NewIncomingGroupingRepository(db)
	inventory := persistence.NewSourceInventoryRepository(db)
	inserter := newMatchingHandoffInserter(t, db)

	invalidate := func(ctx context.Context) error {
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return persistence.InvalidateIncomingGroupingForRoot(ctx, tx, uuid.New())
		})
	}
	if err := invalidate(ctx); err != nil {
		t.Fatal(err)
	}
	// A stale automatic result must never be written. Its random member makes
	// the result identifiable if a failed CAS still left it in the projection.
	stale := persistence.IncomingGroupingGroup{
		ID: uuid.New(), Revision: "stale-grouping-pass", Members: []domain.IncomingMemberID{domain.MediaMember(domain.MediaVariantID{1})},
	}
	computing, releaseCompute := make(chan struct{}), make(chan struct{})
	firstDispatch, releaseDispatch := make(chan struct{}), make(chan struct{})
	grouped := make(chan int64, 8)
	passes := make(chan struct{}, 8)
	var refreshes atomic.Int32
	var staleSeenInFreshPass atomic.Bool
	drainedOnce := false
	pool := NewIncomingGroupingPool(func(ctx context.Context) error {
		err := grouping.RefreshIfNeeded(ctx, func(_ []persistence.IncomingGroupingCapture, current []persistence.IncomingGroupingGroup) ([]persistence.IncomingGroupingGroup, error) {
			call := refreshes.Add(1)
			if call == 1 {
				close(computing)
				select {
				case <-releaseCompute:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				// This result is computed from the pre-invalidation snapshot.
				// The invalidating commit lands before the write, so the CAS
				// must discard it and recompute from a fresh snapshot.
				return []persistence.IncomingGroupingGroup{stale}, nil
			}
			for _, group := range current {
				if group.ID == stale.ID {
					staleSeenInFreshPass.Store(true)
				}
			}
			return current, nil
		})
		if err != nil {
			return err
		}
		state, err := grouping.State(ctx)
		if err != nil {
			return err
		}
		if !state.NeedsRefresh {
			select {
			case grouped <- state.Revision:
			default:
			}
		}
		return nil
	})
	stopHandoff := startMatchingHandoffForTest(t, ctx, testpostgres.URL(t, db), pool, func(ctx context.Context) error {
		if !drainedOnce {
			drainedOnce = true
			close(firstDispatch)
			select {
			case <-releaseDispatch:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if err := inventory.DispatchNewMatchingReconciliations(ctx, inserter); err != nil {
			return err
		}
		select {
		case passes <- struct{}{}:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})

	waitMatchingHandoff(t, ctx, computing, "first grouping calculation")
	secondStarted, secondCommitted := make(chan struct{}), make(chan error, 1)
	go func() {
		secondCommitted <- db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			close(secondStarted)
			return persistence.InvalidateIncomingGroupingForRoot(ctx, tx, uuid.New())
		})
	}()
	waitMatchingHandoff(t, ctx, secondStarted, "second invalidation transaction")
	// The grouping calculation is still blocked here. The invalidation must
	// commit without waiting for the compute to finish.
	select {
	case err := <-secondCommitted:
		if err != nil {
			t.Fatalf("commit second invalidation while grouping computes: %v", err)
		}
	case <-ctx.Done():
		t.Fatalf("second invalidation did not commit while grouping was blocked: %v", ctx.Err())
	}
	dirty, err := grouping.State(ctx)
	if err != nil || !dirty.NeedsRefresh || dirty.Revision != 2 {
		t.Fatalf("new invalidation state = %+v, %v; want dirty revision 2", dirty, err)
	}
	if got := refreshes.Load(); got != 1 {
		t.Fatalf("grouping computations before release = %d; want the blocked first pass only", got)
	}

	// Producers already registered these exact deliveries in their commits.
	// They must not queue another grouping pass or snooze while the invalidated
	// pass is blocked. Remove the first wake to also exercise successor repair.
	if _, err := db.NewRaw(`DELETE FROM incoming_matching_reconcile_event WHERE reason='current' AND state='pending'`).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	generationGroup := uuid.New()
	if _, err := db.NewRaw(`INSERT INTO incoming_matching_generation
		(group_id,requested_generation,reconciled_generation) VALUES (?,7,3)`, generationGroup).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	var workerRefreshes atomic.Int32
	groups := service.NewIncomingGroups(grouping).WithScheduledRefresh(func(ctx context.Context) error {
		workerRefreshes.Add(1)
		return pool.RefreshIfNeeded(ctx)
	})
	consumer := service.NewIncomingMatchingReconciliation(groups, grouping, &service.ProviderFetchService{},
		persistence.NewSetupManagerRepository(db), inserter, inventory)
	worker := NewIncomingMatchingReconcileWorker(inventory, consumer)
	const sourceJobs = 8
	deliveries := make([]*river.Job[persistence.IncomingMatchingReconcileJobArgs], 0, sourceJobs)
	newSource := func(index int) *river.Job[persistence.IncomingMatchingReconcileJobArgs] {
		t.Helper()
		args := persistence.IncomingMatchingReconcileJobArgs{EventID: uuid.New()}
		reason := "analysis_success"
		if index%2 == 0 {
			reason = "scan_success"
		}
		var jobID int64
		if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			inserted, err := inserter.InsertTx(ctx, tx.Tx, args, nil)
			if err != nil {
				return err
			}
			jobID = inserted.Job.ID
			_, err = tx.NewRaw(`INSERT INTO incoming_matching_reconcile_event
				(id,source_operation_id,source_attempt,reason,state,registered_job_id,dispatched_at)
				VALUES (?,?,1,?,'dispatched',?,now())`, args.EventID, uuid.New(), reason, jobID).Exec(ctx)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return &river.Job[persistence.IncomingMatchingReconcileJobArgs]{
			JobRow: &rivertype.JobRow{ID: jobID, Attempt: 1}, Args: args,
		}
	}
	for index := range sourceJobs {
		deliveries = append(deliveries, newSource(index))
	}
	staleDelivery := deliveries[0]
	epoch, claimed, err := inventory.ClaimIncomingMatchingReconciliationDelivery(ctx, staleDelivery.Args.EventID, staleDelivery.ID, 1)
	if err != nil || !claimed {
		t.Fatalf("claim synthetic source event: claimed=%v, err=%v", claimed, err)
	}
	if outcome, err := inventory.PrepareIncomingMatchingGrouping(ctx, staleDelivery.Args.EventID, staleDelivery.ID, 1, epoch+1, nil); err != nil ||
		outcome != persistence.IncomingMatchingGroupingStale {
		t.Fatalf("prepare with stale fence: outcome=%q, err=%v", outcome, err)
	}
	if released, err := inventory.ReleaseIncomingMatchingReconciliationClaim(ctx, staleDelivery.Args.EventID, staleDelivery.ID, 1, epoch); err != nil || !released {
		t.Fatalf("release synthetic source event: released=%v, err=%v", released, err)
	}
	assertPendingCurrent := func(want int) {
		t.Helper()
		var count int
		if err := db.NewRaw(`SELECT count(*) FROM incoming_matching_reconcile_event WHERE reason='current' AND state='pending'`).Scan(ctx, &count); err != nil || count != want {
			t.Fatalf("pending current successors = %d, err=%v; want %d", count, err, want)
		}
	}
	assertPendingCurrent(0)
	sourceResults := make(chan error, sourceJobs)
	for _, delivery := range deliveries {
		go func() { sourceResults <- worker.Work(ctx, delivery) }()
	}
	for range deliveries {
		select {
		case err := <-sourceResults:
			if err != nil {
				t.Fatalf("source delivery while grouping is blocked: %v", err)
			}
		case <-ctx.Done():
			t.Fatal("source deliveries waited for grouping")
		}
	}
	if got := workerRefreshes.Load(); got != 0 {
		t.Fatalf("source deliveries scheduled %d grouping refreshes", got)
	}
	for _, delivery := range deliveries {
		event, err := inventory.GetIncomingMatchingReconciliationEvent(ctx, delivery.Args.EventID)
		if err != nil || event.State != "done" || event.DeliveryClaimed || event.RegisteredJobID == nil || *event.RegisteredJobID != delivery.ID {
			t.Fatalf("coalesced source delivery did not fence-complete: event=%+v err=%v", event, err)
		}
	}
	requests, err := inventory.ReadPendingCurrentRequests(ctx)
	if err != nil || len(requests) != 1 || requests[0] != (persistence.IncomingMatchingCurrentRequest{
		GroupID: generationGroup, RequestedGeneration: 7, ReconciledGeneration: 3,
	}) {
		t.Fatalf("coalescence changed current obligations: requests=%+v err=%v", requests, err)
	}
	assertPendingCurrent(1)
	if err := inventory.RecoverMatchingReconciliationBatch(ctx, inserter, nil); err != nil {
		t.Fatal(err)
	}
	assertPendingCurrent(1)
	if jobs := countMatchingHandoffJobs(t, ctx, db); jobs != sourceJobs {
		t.Fatalf("River reconciliation deliveries during invalidation = %d; want only %d source jobs", jobs, sourceJobs)
	}

	close(releaseCompute)
	waitMatchingHandoff(t, ctx, firstDispatch, "first dispatch after grouping commit")
	if got := refreshes.Load(); got < 2 {
		t.Fatalf("grouping computations after revision mismatch = %d; want a fresh recompute", got)
	}
	if staleSeenInFreshPass.Load() {
		t.Fatal("the stale computation was visible to the fresh recompute; the lost CAS was not fully discarded")
	}
	if err := invalidate(ctx); err != nil {
		t.Fatal(err)
	}
	// Dispatch is still blocked. A new commit must wake grouping and publish
	// the next revision without waiting for that earlier dispatch slot.
	wantRevision := dirty.Revision + 3 // first refresh, new invalidation, second refresh
	for revision := int64(0); revision < wantRevision; {
		select {
		case revision = <-grouped:
		case <-ctx.Done():
			t.Fatalf("grouping did not reach revision %d with dispatch blocked: %v", wantRevision, ctx.Err())
		}
	}
	close(releaseDispatch)
	waitMatchingHandoff(t, ctx, passes, "first drain to finish")
	waitMatchingHandoff(t, ctx, passes, "second grouping commit to trigger another drain")
	state, err := grouping.State(ctx)
	if err != nil || state.NeedsRefresh || state.Revision != wantRevision {
		t.Fatalf("new signal state = %+v, %v; want clean revision %d", state, err, wantRevision)
	}
	if groups, err := grouping.List(ctx); err != nil || len(groups) != 0 {
		t.Fatalf("groups after the fresh recompute = %+v, %v; want the stale result discarded", groups, err)
	}
	if jobs := countMatchingHandoffJobs(t, ctx, db); jobs != sourceJobs+1 {
		t.Fatalf("River reconciliation deliveries = %d; want %d source jobs plus one coalesced successor", jobs, sourceJobs)
	}

	readCounts := func() (persistence.IncomingGroupingState, int) {
		t.Helper()
		state, err := grouping.State(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return state, countMatchingHandoffJobs(t, ctx, db)
	}
	before, beforeJobs := readCounts()
	for range 3 {
		if _, err := db.NewRaw(`SELECT pg_notify(?, '')`, persistence.IncomingMatchingWakeChannel).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	waitMatchingHandoff(t, ctx, passes, "duplicate signal handoff")
	if after, afterJobs := readCounts(); before != after || beforeJobs != afterJobs {
		t.Fatalf("duplicate signals changed grouping or deliveries: before=(%+v, %d) after=(%+v, %d)",
			before, beforeJobs, after, afterJobs)
	}

	var current persistence.IncomingMatchingReconcileEvent
	if err := db.NewRaw(`SELECT * FROM incoming_matching_reconcile_event WHERE reason='current'`).Scan(ctx, &current); err != nil || current.RegisteredJobID == nil {
		t.Fatalf("read aggregate successor: event=%+v err=%v", current, err)
	}
	if err := worker.Work(ctx, &river.Job[persistence.IncomingMatchingReconcileJobArgs]{
		JobRow: &rivertype.JobRow{ID: *current.RegisteredJobID, Attempt: 1},
		Args:   persistence.IncomingMatchingReconcileJobArgs{EventID: current.ID},
	}); err != nil {
		t.Fatalf("reconcile aggregate successor after grouping: %v", err)
	}
	if requests, err := inventory.ReadPendingCurrentRequests(ctx); err != nil || len(requests) != 0 {
		t.Fatalf("aggregate successor left pending requests: requests=%+v err=%v", requests, err)
	}
	if workerRefreshes.Load() != 0 {
		t.Fatal("clean current waited for a redundant grouping pass")
	}
	stopHandoff()
	checkReadyMatchingHandoff(t, ctx, db, newSource)
}

type handoffReadFailure struct {
	*persistence.SourceInventoryRepository
	beforeRead func()
}

type handoffLateRequest struct {
	*persistence.SourceInventoryRepository
	afterRead func()
}

func (s handoffLateRequest) ReadPendingCurrentRequests(ctx context.Context) ([]persistence.IncomingMatchingCurrentRequest, error) {
	requests, err := s.SourceInventoryRepository.ReadPendingCurrentRequests(ctx)
	if err == nil {
		s.afterRead()
	}
	return requests, err
}

func (r handoffReadFailure) ReadPendingCurrentRequests(context.Context) ([]persistence.IncomingMatchingCurrentRequest, error) {
	r.beforeRead()
	return nil, sql.ErrConnDone
}

// PostgreSQL owns the event/job locks, the transfer boundary and terminal
// recovery. Drive the existing worker without a live dispatcher racing it.
func checkReadyMatchingHandoff(t *testing.T, ctx context.Context, db *bun.DB, newSource func(int) *river.Job[persistence.IncomingMatchingReconcileJobArgs]) {
	t.Helper()
	store := persistence.NewSourceInventoryRepository(db)
	grouping := persistence.NewIncomingGroupingRepository(db)
	inserter := newMatchingHandoffInserter(t, db)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	event := func(id uuid.UUID, state string) *persistence.IncomingMatchingReconcileEvent {
		t.Helper()
		e, err := store.GetIncomingMatchingReconciliationEvent(ctx, id)
		if err != nil || e.State != state || e.RegisteredJobID == nil {
			t.Fatalf("expected %s event, got %+v err=%v", state, e, err)
		}
		return e
	}
	start := func(job *river.Job[persistence.IncomingMatchingReconcileJobArgs]) {
		t.Helper()
		var at time.Time
		if err := db.NewRaw(`UPDATE river_job SET state='running',attempt=1,attempted_at=now()
			WHERE id=? AND state='available' RETURNING attempted_at`, job.ID).Scan(ctx, &at); err != nil {
			t.Fatal(err)
		}
		job.AttemptedAt = &at
	}
	owner, fresh, snoozed, future, locked := newSource(1), newSource(2), newSource(3), newSource(4), newSource(5)
	competing, failed := newSource(6), newSource(7)
	start(competing)
	if _, ok, err := store.ClaimIncomingMatchingReconciliationDelivery(ctx, competing.Args.EventID, competing.ID, 1); err != nil || !ok {
		t.Fatalf("claim concurrent owner: %v %v", ok, err)
	}
	exec(`UPDATE river_job SET errors=ARRAY['{"attempt":1,"error":"synthetic"}'::jsonb] WHERE id=?`, failed.ID)
	exec(`UPDATE river_job SET attempted_at=now(),metadata='{"snoozes":1}' WHERE id IN (?,?)`, snoozed.ID, future.ID)
	exec(`UPDATE incoming_matching_reconcile_event SET highest_delivery_attempt=1,delivery_epoch=1 WHERE registered_job_id IN (?,?)`, snoozed.ID, future.ID)
	exec(`UPDATE river_job SET scheduled_at=now()+interval '1 minute',state='scheduled' WHERE id=?`, future.ID)
	start(owner)
	epoch, claimed, err := store.ClaimIncomingMatchingReconciliationDelivery(ctx, owner.Args.EventID, owner.ID, 1)
	if err != nil || !claimed {
		t.Fatalf("claim owner: %v %v", claimed, err)
	}
	transfer := func(epoch int64) {
		t.Helper()
		if err := store.CoalesceReadyMatchingWakes(ctx, owner.Args.EventID, owner.ID, 1, epoch, *owner.AttemptedAt); err != nil {
			t.Fatal(err)
		}
	}
	transfer(epoch + 1)
	event(fresh.Args.EventID, "dispatched")
	// Force the transfer statement itself to roll back, not the later read.
	exec(`ALTER TABLE incoming_matching_reconcile_event ADD CONSTRAINT reject_handoff
		CHECK (id<>? OR state<>'done') NOT VALID`, snoozed.Args.EventID)
	err = store.CoalesceReadyMatchingWakes(ctx, owner.Args.EventID, owner.ID, 1, epoch, *owner.AttemptedAt)
	exec(`ALTER TABLE incoming_matching_reconcile_event DROP CONSTRAINT reject_handoff`)
	if deliverydiagnostic.SQLStateOf(err) != "23514" {
		t.Fatalf("expected transfer constraint failure, got %v", err)
	}
	event(fresh.Args.EventID, "dispatched")
	event(snoozed.Args.EventID, "dispatched")
	group := uuid.New()
	exec(`INSERT INTO incoming_group(id,revision) VALUES (?,'ready')`, group)
	exec(`INSERT INTO catalog_search_schedule(group_id,code,delivery_id,retry_after,generation)
		VALUES (?,'local',?,now()+interval '15 minutes',1)`, group, uuid.New())
	transfer(epoch)
	event(fresh.Args.EventID, "dispatched")
	exec(`DELETE FROM catalog_search_schedule WHERE group_id=?`, group)
	exec(`UPDATE catalog_policy SET enabled=true WHERE code='local'`)
	exec(`INSERT INTO incoming_matching_generation(group_id,requested_generation,reconciled_generation,pending_local_editions)
		VALUES (?,1,1,jsonb_build_object(?::text,?::text))`, group, uuid.New(), uuid.New())
	transfer(epoch)
	event(fresh.Args.EventID, "dispatched")
	exec(`DELETE FROM incoming_group WHERE id=?`, group)
	exec(`UPDATE incoming_matching_generation SET requested_generation=2,pending_local_editions='{}' WHERE group_id=?`, group)
	// An edit queued before a manual decision must survive, but the
	// unrelated group's ready wakes below must still transfer together.
	held := uuid.New()
	exec(`INSERT INTO incoming_group(id,revision) VALUES (?,'held')`, held)
	exec(`INSERT INTO incoming_matching_generation(group_id,requested_generation,reconciled_generation,pending_local_editions)
		VALUES (?,1,1,jsonb_build_object(?::text,?::text))`, held, uuid.New(), uuid.New())
	exec(`INSERT INTO incoming_group_matching_authority(group_id,mode,revision) VALUES (?,'manual',1)`, held)
	if released, err := store.ReleaseIncomingMatchingReconciliationClaim(ctx, owner.Args.EventID, owner.ID, 1, epoch); err != nil || !released {
		t.Fatalf("release owner: %v %v", released, err)
	}
	lock, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Rollback() }()
	if _, err := lock.ExecContext(ctx, "SELECT id FROM river_job WHERE id=? FOR UPDATE", locked.ID); err != nil {
		t.Fatal(err)
	}
	var late uuid.UUID
	failure := handoffReadFailure{store, func() {
		event(fresh.Args.EventID, "done")
		event(snoozed.Args.EventID, "done")
		event(future.Args.EventID, "dispatched")
		event(locked.Args.EventID, "dispatched")
		if !event(competing.Args.EventID, "dispatched").DeliveryClaimed {
			t.Fatal("lost competing owner")
		}
		event(failed.Args.EventID, "dispatched")
		if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return persistence.RequestIncomingMatchingReconciliationWith(ctx, tx, []uuid.UUID{group})
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.NewRaw(`SELECT id FROM incoming_matching_reconcile_event WHERE reason='current' AND state='pending'`).Scan(ctx, &late); err != nil {
			t.Fatal(err)
		}
		if err := store.DispatchNewMatchingReconciliations(ctx, inserter); err != nil {
			t.Fatal(err)
		}
	}}
	groups := service.NewIncomingGroups(grouping)
	setup := persistence.NewSetupManagerRepository(db)
	consumer := service.NewIncomingMatchingReconciliation(groups, grouping, &service.ProviderFetchService{}, setup, inserter, failure)
	if err := NewIncomingMatchingReconcileWorker(store, consumer).Work(ctx, owner); !errors.Is(err, sql.ErrConnDone) || late == uuid.Nil {
		t.Fatalf("read failure after transfer: %v", err)
	}
	if err := lock.Rollback(); err != nil {
		t.Fatal(err)
	}
	event(late, "dispatched")
	for _, terminal := range []string{"discarded", "cancelled", "lost"} {
		old := event(owner.Args.EventID, "dispatched")
		switch terminal {
		case "discarded":
			exec(`UPDATE river_job SET attempt=max_attempts,state='discarded',finalized_at=now() WHERE id=?`, owner.ID)
		case "cancelled":
			exec(`UPDATE river_job SET state='cancelled',finalized_at=now() WHERE id=?`, owner.ID)
		case "lost":
			exec(`DELETE FROM river_job WHERE id=?`, owner.ID)
		}
		if terminal != "lost" {
			if err := store.RecoverMatchingReconciliationForTerminalJob(ctx, inserter, owner.ID); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.RecoverMatchingReconciliationBatch(ctx, inserter, nil); err != nil {
			t.Fatal(err)
		}
		next := event(owner.Args.EventID, "dispatched")
		if *next.RegisteredJobID == owner.ID || next.DeliveryEpoch != old.DeliveryEpoch+1 || next.DeliveryClaimed {
			t.Fatalf("replacement after %s: %+v", terminal, next)
		}
		if ok, err := store.MarkIncomingMatchingReconciliationComplete(ctx, old.ID, owner.ID, 1, old.DeliveryEpoch); ok || err != nil {
			t.Fatalf("stale completion after %s: %v %v", terminal, ok, err)
		}
		if pending, err := store.ReadPendingCurrentRequests(ctx); err != nil || len(pending) != 1 || pending[0].GroupID != group || pending[0].RequestedGeneration != 3 {
			t.Fatalf("lost obligation after %s: %+v %v", terminal, pending, err)
		}
		owner.ID = *next.RegisteredJobID
		start(owner)
		if terminal != "lost" {
			if _, claimed, err := store.ClaimIncomingMatchingReconciliationDelivery(ctx, next.ID, owner.ID, 1); err != nil || !claimed {
				t.Fatalf("claim replacement: %v %v", claimed, err)
			}
		}
	}
	consumer = service.NewIncomingMatchingReconciliation(groups, grouping, &service.ProviderFetchService{}, setup, inserter, store)
	worker := NewIncomingMatchingReconcileWorker(store, consumer)
	if err := worker.Work(ctx, owner); err != nil {
		t.Fatal(err)
	}
	event(owner.Args.EventID, "done")
	event(late, "done")
	event(competing.Args.EventID, "dispatched")
	event(failed.Args.EventID, "dispatched")
	event(future.Args.EventID, "dispatched")
	if pending, err := store.ReadPendingCurrentRequests(ctx); err != nil || len(pending) != 0 {
		t.Fatalf("recovered pass did not settle generation: %+v %v", pending, err)
	}
	if err := worker.Work(ctx, fresh); err != nil {
		t.Fatalf("replayed absorbed delivery: %v", err)
	}
	// A corrected composition with explicit automatic authority must
	// still protect the independent Local wake at the dirty boundary.
	exec(`UPDATE incoming_group SET manual=true WHERE id=?`, held)
	exec(`UPDATE incoming_group_matching_authority SET mode='automatic',revision=2 WHERE group_id=?`, held)
	if pending, err := store.ReadPendingCurrentRequests(ctx); err != nil || len(pending) != 1 || pending[0].GroupID != held || !pending[0].LocalOnly {
		t.Fatalf("retained Local edit did not become actionable: %+v %v", pending, err)
	}

	// Use a new generation for a removed group:
	// transferring its wake must not acknowledge even this obsolete target.
	target := uuid.New()
	request := func() uuid.UUID {
		t.Helper()
		if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return persistence.RequestIncomingMatchingReconciliationWith(ctx, tx, []uuid.UUID{target})
		}); err != nil {
			t.Fatal(err)
		}
		var id uuid.UUID
		if err := db.NewRaw(`SELECT id FROM incoming_matching_reconcile_event WHERE reason='current' AND state='pending'`).Scan(ctx, &id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	id := request()
	if err := store.DispatchNewMatchingReconciliations(ctx, inserter); err != nil {
		t.Fatal(err)
	}
	job := &river.Job[persistence.IncomingMatchingReconcileJobArgs]{
		JobRow: &rivertype.JobRow{ID: *event(id, "dispatched").RegisteredJobID, Attempt: 1},
		Args:   persistence.IncomingMatchingReconcileJobArgs{EventID: id},
	}
	start(job)
	token, ok, err := store.ClaimIncomingMatchingReconciliationDelivery(ctx, id, job.ID, 1)
	if err != nil || !ok {
		t.Fatalf("claim current: %t %v", ok, err)
	}
	prepare := func() (persistence.IncomingMatchingGroupingDisposition, error) {
		return store.PrepareIncomingMatchingGrouping(ctx, id, job.ID, 1, token, job.AttemptedAt)
	}
	if outcome, err := prepare(); err != nil || outcome != persistence.IncomingMatchingGroupingReady {
		t.Fatalf("clean preflight: %q %v", outcome, err)
	}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return persistence.InvalidateIncomingGroupingForRoot(ctx, tx, uuid.New())
	}); err != nil {
		t.Fatal(err)
	}
	next := request()
	if err := store.RecoverMatchingReconciliationBatch(ctx, inserter, nil); err != nil {
		t.Fatal(err)
	}
	if e, err := store.GetIncomingMatchingReconciliationEvent(ctx, next); err != nil || e.State != "pending" {
		t.Fatalf("dirty recovery dispatched current: %+v %v", e, err)
	}
	// Keep independent scheduled and addressed Local wakes even when dirty.
	if outcome, err := prepare(); err != nil || outcome != persistence.IncomingMatchingGroupingRefresh {
		t.Fatalf("returned automatic Local edit merged: %q %v", outcome, err)
	}
	exec(`DELETE FROM incoming_group_matching_authority WHERE group_id=?`, held)
	exec(`DELETE FROM incoming_matching_generation WHERE group_id=?`, held)
	exec(`DELETE FROM incoming_group WHERE id=?`, held)
	exec(`INSERT INTO incoming_group(id,revision) VALUES (?,'ready')`, group)
	exec(`INSERT INTO catalog_search_schedule(group_id,code,delivery_id,retry_after,generation)
		VALUES (?,'local',?,now()+interval '15 minutes',3)`, group, uuid.New())
	if outcome, err := prepare(); err != nil || outcome != persistence.IncomingMatchingGroupingRefresh {
		t.Fatalf("scheduled Local merged: %q %v", outcome, err)
	}
	exec(`DELETE FROM catalog_search_schedule WHERE group_id=?`, group)
	exec(`UPDATE incoming_matching_generation SET pending_local_editions=jsonb_build_object(?::text,?::text) WHERE group_id=?`, uuid.New(), uuid.New(), group)
	if outcome, err := prepare(); err != nil || outcome != persistence.IncomingMatchingGroupingRefresh {
		t.Fatalf("addressed Local merged: %q %v", outcome, err)
	}
	exec(`DELETE FROM incoming_group WHERE id=?`, group)
	exec(`UPDATE incoming_matching_generation SET pending_local_editions='{}' WHERE group_id=?`, group)
	checkRefreshBeforeTransferCommit(t, ctx, db, id, prepare)
	event(id, "done")
	if outcome, err := prepare(); err != nil || outcome != persistence.IncomingMatchingGroupingStale {
		t.Fatalf("replayed old claim: %q %v", outcome, err)
	}
	if err := store.RecoverMatchingReconciliationBatch(ctx, inserter, nil); err != nil {
		t.Fatal(err)
	}
	if pending, err := store.ReadPendingCurrentRequests(ctx); err != nil || len(pending) != 1 ||
		pending[0].GroupID != target || pending[0].RequestedGeneration != 2 || pending[0].ReconciledGeneration != 0 {
		t.Fatalf("transfer lost or acknowledged a generation: %+v %v", pending, err)
	}
	// Submit generation 3 after the read of generation 2, before its ACK.
	// Only the next real outbox delivery can consume the newer request.
	var successor uuid.UUID
	clean := groups.WithScheduledRefresh(func(context.Context) error {
		return errors.New("unexpected refresh for clean current")
	})
	for _, generation := range []int64{2, 3} {
		currentID := next
		if generation == 3 {
			if err := store.RecoverMatchingReconciliationBatch(ctx, inserter, nil); err != nil {
				t.Fatal(err)
			}
			currentID = successor
		}
		current := &river.Job[persistence.IncomingMatchingReconcileJobArgs]{
			JobRow: &rivertype.JobRow{ID: *event(currentID, "dispatched").RegisteredJobID, Attempt: 1},
			Args:   persistence.IncomingMatchingReconcileJobArgs{EventID: currentID},
		}
		start(current)
		observed := handoffLateRequest{store, func() {
			if generation == 2 {
				successor = request()
			}
		}}
		reader := service.NewIncomingMatchingReconciliation(clean, grouping, &service.ProviderFetchService{}, setup, inserter, observed)
		if err := NewIncomingMatchingReconcileWorker(store, reader).Work(ctx, current); err != nil {
			t.Fatal(err)
		}
		event(currentID, "done")
		if successor == uuid.Nil || successor == next || countScanDispatchRows(t, ctx, db,
			`SELECT count(*) FROM incoming_matching_generation WHERE group_id=? AND requested_generation=3 AND reconciled_generation=?`,
			target, generation) != 1 {
			t.Fatalf("unexpected ACK for generation %d, successor %v", generation, successor)
		}
	}
	for _, dispatchFirst := range []bool{false, true} {
		checkReturnAutomaticWake(t, ctx, db, store, inserter, request(), dispatchFirst)
	}
}

// Only PostgreSQL can establish the order between a real authority change
// and the outbox dispatcher. The gate holds the first transaction just before
// its receipt or River insert, after it has selected the existing wake.
func checkReturnAutomaticWake(t *testing.T, ctx context.Context, db *bun.DB, store *persistence.SourceInventoryRepository, inserter persistence.RiverInserter, pending uuid.UUID, dispatchFirst bool) {
	t.Helper()
	group, requestID := uuid.New(), uuid.New()
	if _, err := db.ExecContext(ctx, `WITH g AS (
		INSERT INTO incoming_group(id,revision) VALUES (?,'ready') RETURNING id
	), a AS (
		INSERT INTO incoming_group_matching_authority(group_id,mode,revision) SELECT id,'manual',1 FROM g RETURNING group_id
	) INSERT INTO incoming_matching_generation(group_id,requested_generation,reconciled_generation)
		SELECT group_id,1,1 FROM a`, group); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	gate, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gate.Rollback() }()
	barrier := "LOCK TABLE incoming_group_return_automatic_receipt IN SHARE MODE"
	if dispatchFirst {
		barrier = "LOCK TABLE river_job IN SHARE MODE"
	}
	if _, err := gate.ExecContext(ctx, barrier); err != nil {
		t.Fatal(err)
	}
	var pid int
	if err := gate.NewRaw("SELECT pg_backend_pid()").Scan(ctx, &pid); err != nil {
		t.Fatal(err)
	}
	authority := service.NewMatchingAuthorityService(persistence.NewIncomingMatchCandidateRepository(db))
	restore := func() error {
		result, err := authority.ReturnAutomatic(ctx, group, "ready", 1, requestID)
		if err == nil && (result.RequestedGeneration != 2 || result.AuthorityRevision != 2 || result.Mode != "automatic") {
			return fmt.Errorf("unexpected return receipt: %+v", result)
		}
		return err
	}
	dispatch := func() error { return store.DispatchNewMatchingReconciliations(ctx, inserter) }
	first, second := restore, dispatch
	if dispatchFirst {
		first, second = dispatch, restore
	}
	results := make(chan error, 2)
	wg.Go(func() { results <- first() })
	firstPID := waitHandoffBlocker(t, ctx, db, pid, results)
	if !dispatchFirst {
		// SKIP LOCKED recovery must also respect the uncommitted producer.
		if err := store.RecoverMatchingReconciliationBatch(ctx, inserter, nil); err != nil {
			t.Fatal(err)
		}
		if e, err := store.GetIncomingMatchingReconciliationEvent(ctx, pending); err != nil || e.State != "pending" {
			t.Fatalf("recovery took pending before commit: %+v %v", e, err)
		}
	}
	wg.Go(func() { results <- second() })
	waitHandoffBlocker(t, ctx, db, firstPID, results)
	if err := gate.Commit(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if err := restore(); err != nil { // receipt replay must not increment generation
		t.Fatal(err)
	}
	registered := pending
	var successors []uuid.UUID
	if err := db.NewRaw(`SELECT id FROM incoming_matching_reconcile_event WHERE reason='current' AND state='pending'`).Scan(ctx, &successors); err != nil {
		t.Fatal(err)
	}
	if dispatchFirst {
		if len(successors) != 1 || successors[0] == pending {
			t.Fatalf("missing distinct successor: %v", successors)
		}
		registered = successors[0]
		if err := store.RecoverMatchingReconciliationBatch(ctx, inserter, nil); err != nil {
			t.Fatal(err)
		}
	} else if len(successors) != 0 {
		t.Fatalf("duplicated pinned wake: %v", successors)
	}
	if countScanDispatchRows(t, ctx, db, `SELECT count(*) FROM incoming_matching_generation
		WHERE group_id=? AND requested_generation=2 AND reconciled_generation=1`, group) != 1 {
		t.Fatal("automatic generation lost or acknowledged before delivery")
	}
	if e, err := store.GetIncomingMatchingReconciliationEvent(ctx, registered); err != nil || e.State != "dispatched" || e.RegisteredJobID == nil {
		t.Fatalf("automatic wake not registered: %+v %v", e, err)
	}
}

func checkRefreshBeforeTransferCommit(t *testing.T, ctx context.Context, db *bun.DB, id uuid.UUID, prepare func() (persistence.IncomingMatchingGroupingDisposition, error)) {
	t.Helper()
	// Force the transfer statement to see dirty but wait for its owner row
	// until the real refresh publishes. Only the transfer may notify here.
	listener, err := pgx.Connect(ctx, testpostgres.URL(t, db))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close(ctx) }()
	if _, err := listener.Exec(ctx, "LISTEN "+persistence.IncomingMatchingWakeChannel); err != nil {
		t.Fatal(err)
	}
	lock, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Rollback() }()
	var pid int
	if err := lock.NewRaw(`SELECT pg_backend_pid() FROM incoming_matching_reconcile_event WHERE id=? FOR UPDATE`, id).Scan(ctx, &pid); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		outcome, err := prepare()
		if err == nil && outcome != persistence.IncomingMatchingGroupingCoalesced {
			err = errors.New("dirty current not transferred")
		}
		result <- err
	}()
	waitHandoffBlocker(t, ctx, db, pid, result)
	if err := service.NewIncomingGroups(persistence.NewIncomingGroupingRepository(db)).RefreshIfNeeded(ctx); err != nil {
		t.Fatal(err)
	}
	// Dispatch can now select pending. It must serialize with the transfer
	// even though that statement saw dirty before waiting on its owner.
	dispatch, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dispatch.Rollback() }()
	if err := dispatch.NewRaw(`SELECT pg_backend_pid() FROM incoming_matching_reconcile_event
		WHERE reason='current' AND state='pending' FOR UPDATE`).Scan(ctx, &pid); err != nil {
		t.Fatal(err)
	}
	if err := lock.Commit(); err != nil {
		t.Fatal(err)
	}
	waitHandoffBlocker(t, ctx, db, pid, result)
	if err := dispatch.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if _, err := listener.WaitForNotification(ctx); err != nil {
		t.Fatalf("lost wake for existing pending current: %v", err)
	}
}

func waitHandoffBlocker(t *testing.T, ctx context.Context, db *bun.DB, pid int, result <-chan error) int {
	t.Helper()
	for {
		var waiter int
		if err := db.NewRaw(`SELECT COALESCE(min(pid),0) FROM pg_stat_activity WHERE datname=current_database()
			AND ? = ANY(pg_blocking_pids(pid))`, pid).Scan(ctx, &waiter); err != nil {
			t.Fatal(err)
		}
		if waiter != 0 {
			return waiter
		}
		select {
		case err := <-result:
			t.Fatalf("handoff returned before lock barrier: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
}

func newMatchingHandoffInserter(t *testing.T, db *bun.DB) *river.Client[*sql.Tx] {
	t.Helper()
	client, err := river.NewClient(riverdatabasesql.New(db.DB), &river.Config{})
	if err != nil {
		t.Fatalf("create River inserter: %v", err)
	}
	return client
}

func countMatchingHandoffJobs(t *testing.T, ctx context.Context, db *bun.DB) int {
	t.Helper()
	var count int
	if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=?`, persistence.IncomingMatchingReconcileJobKind).Scan(ctx, &count); err != nil {
		t.Fatal(err)
	}
	return count
}

func startMatchingHandoffForTest(t *testing.T, ctx context.Context, databaseURL string, pool *IncomingGroupingPool, drain func(context.Context) error) func() {
	t.Helper()
	config, err := pgx.ParseConfig(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	listenerCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	stop := func() {
		cancel()
		<-done
	}
	t.Cleanup(stop)
	go func() {
		defer close(done)
		RunIncomingMatchingHandoff(listenerCtx, config, pool, drain, IncomingMatchingHandoffRecovery{}, slog.Default())
	}()
	return stop
}

func waitMatchingHandoff(t *testing.T, ctx context.Context, signal <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-signal:
	case <-ctx.Done():
		t.Fatalf("wait for %s: %v", what, ctx.Err())
	}
}

func enqueueMatchingHandoffAnalysis(t *testing.T, ctx context.Context, fixture analysisDispatchFixture, workID uuid.UUID, scheduled time.Time) *persistence.Operation {
	t.Helper()
	rerun := false
	snapshot, err := json.Marshal(persistence.SourceAnalysisOperationSnapshot{
		SchemaVersion: persistence.SourceAnalysisOperationSnapshotVersion,
		Mode:          persistence.SourceAnalysisModeBatch,
		WorkIDs:       []uuid.UUID{workID},
		RerunTarget:   &rerun,
		SelectedSteps: []persistence.SourceAnalysisStepSelection{{WorkID: workID, Step: persistence.SourceStepSHA256}},
	})
	if err != nil {
		t.Fatal(err)
	}
	operation := &persistence.Operation{
		ID: uuid.New(), Kind: service.SourceAnalysisOperationKind, State: "queued", Stage: service.SourceAnalysisStageQueued,
		InputSnapshot: snapshot, Attempt: 1, SourceAnalysisMode: persistence.SourceAnalysisModeBatch,
		TargetSourceRootID: &fixture.root.ID,
	}
	if err := fixture.inventory.CreateNormalizedSourceAnalysisOperationAndEnqueue(
		ctx, operation, fixture.client, service.SourceAnalysisJobArgs{OperationID: operation.ID},
		&river.InsertOpts{Queue: service.SourceAnalysisQueue, ScheduledAt: scheduled},
	); err != nil {
		t.Fatalf("enqueue source analysis: %v", err)
	}
	return operation
}
