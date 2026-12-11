//go:build integration

package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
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
		SHA256Enabled: true, OriginScanOperationID: uuid.New(),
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
	groupingPool := NewIncomingGroupingPool(groups.RefreshIfNeeded)
	factory := service.NewProviderFactory(fixture.registry, nil, nil, nil, nil)
	cache := persistence.NewProviderCacheRepository(fixture.database)
	provider := service.NewProviderFetchService(fixture.registry, factory, cache)
	reconcile := service.NewIncomingMatchingReconciliation(
		groupingPool,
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
	second := enqueueMatchingHandoffAnalysis(t, ctx, fixture, work.ID)
	waitMatchingHandoff(t, ctx, analysisStarted, "second folder to start analysis")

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
	stopHandoff := startMatchingHandoffForTest(t, ctx, fixture.databaseURL, groupingPool, drain)
	waitMatchingHandoff(t, ctx, drained, "initial handoff")
	awaitIncomingMatchingReconcileEventDone(t, ctx, fixture.inventory, eventID)
	waitMatchingHandoff(t, ctx, matchingStarted, "first folder to start matching")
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
	stopHandoff()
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
			return persistence.InvalidateIncomingGrouping(ctx, tx)
		})
	}
	if err := invalidate(ctx); err != nil {
		t.Fatal(err)
	}
	// A stale automatic result must never be written. Its random member makes
	// the result identifiable if a failed CAS still left it in the projection.
	stale := persistence.IncomingGroupingGroup{
		ID: uuid.New(), Revision: "stale-grouping-pass", Members: []uuid.UUID{uuid.New()},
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
	startMatchingHandoffForTest(t, ctx, testpostgres.URL(t, db), pool, func(ctx context.Context) error {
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
			return persistence.InvalidateIncomingGrouping(ctx, tx)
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
	if jobs := countMatchingHandoffJobs(t, ctx, db); jobs != 1 {
		t.Fatalf("River reconciliation deliveries = %d; want one for coalesced invalidations", jobs)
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

func enqueueMatchingHandoffAnalysis(t *testing.T, ctx context.Context, fixture analysisDispatchFixture, workID uuid.UUID) *persistence.Operation {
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
		&river.InsertOpts{Queue: service.SourceAnalysisQueue},
	); err != nil {
		t.Fatalf("enqueue source analysis: %v", err)
	}
	return operation
}
