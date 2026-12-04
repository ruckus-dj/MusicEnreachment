//go:build integration

package jobs

import (
	"context"
	"database/sql"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type failOnceHandoffInserter struct {
	persistence.RiverInserter
	calls atomic.Int32
}

func (inserter *failOnceHandoffInserter) InsertTx(ctx context.Context, tx *sql.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	if inserter.calls.Add(1) == 1 {
		return nil, errors.New("injected transient handoff failure")
	}
	copy := *opts
	copy.ScheduledAt = time.Now().Add(time.Hour)
	return inserter.RiverInserter.InsertTx(ctx, tx, args, &copy)
}

func TestSourceAnalysisWorkerRetriesFailedMatchingHandoff(t *testing.T) {
	fixture := newAnalysisDispatchFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	inserter := &failOnceHandoffInserter{RiverInserter: newMatchingHandoffInserter(t, fixture.database)}
	fixture.inventory.SetRiverInserter(inserter)
	analysis := fixture.start(t, ctx)
	awaitRiverCompletion(t, ctx, fixture.events, *analysis.RiverJobID)

	operation := fixture.readOperation(t, ctx, analysis.ID)
	if operation.State != "succeeded" {
		t.Fatalf("operation after retry = %s/%s", operation.State, operation.Stage)
	}
	var count int
	if err := fixture.database.NewRaw(`SELECT count(*) FROM incoming_matching_reconcile_event e
		JOIN river_job j ON j.id=e.registered_job_id
		WHERE e.source_operation_id=? AND e.reason='analysis_success' AND e.state='dispatched'
		  AND j.kind=? AND j.args->>'event_id'=e.id::text`, analysis.ID, persistence.IncomingMatchingReconcileJobKind).Scan(ctx, &count); err != nil || count != 1 {
		t.Fatalf("registered handoffs = %d, error %v", count, err)
	}
	if inserter.calls.Load() != 2 {
		t.Fatalf("handoff insert attempts = %d, want 2", inserter.calls.Load())
	}
	if err := fixture.database.NewRaw(`SELECT count(*) FROM source_analysis_step
		WHERE work_id=? AND step IN ('sha256','probe') AND state='succeeded' AND step_attempt=1`,
		fixture.work.ID).Scan(ctx, &count); err != nil || count != 2 {
		t.Fatalf("steps executed once = %d, error %v", count, err)
	}
}

func TestSourceAnalysisCompletionCheckRejectsIncompleteAndForeignDelivery(t *testing.T) {
	fixture := newAnalysisDispatchFixture(t)
	ctx := t.Context()
	analysis := fixture.startScheduled(t, ctx)
	delivery := persistence.SourceAnalysisOperationDelivery{Attempt: analysis.Attempt, JobID: *analysis.RiverJobID}
	if _, err := fixture.database.ExecContext(ctx, `UPDATE operation SET state='running' WHERE id=?`, analysis.ID); err != nil {
		t.Fatal(err)
	}
	complete, err := fixture.inventory.SourceAnalysisDeliveryStepsComplete(ctx, analysis.ID, delivery)
	if err != nil || complete {
		t.Fatalf("queued steps considered complete: %t, %v", complete, err)
	}
	delivery.Attempt++
	_, err = fixture.inventory.SourceAnalysisDeliveryStepsComplete(ctx, analysis.ID, delivery)
	if !errors.Is(err, persistence.ErrSourceAnalysisStale) {
		t.Fatalf("foreign attempt error = %v", err)
	}
}

type delayedHandoffInserter struct {
	persistence.RiverInserter
}

func (inserter delayedHandoffInserter) InsertTx(ctx context.Context, tx *sql.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	copy := *opts
	copy.ScheduledAt = time.Now().Add(time.Hour)
	return inserter.RiverInserter.InsertTx(ctx, tx, args, &copy)
}

func TestSourceMatchingHandoffSurvivesRestartWithoutDispatcher(t *testing.T) {
	fixture := newAnalysisDispatchFixtureWithMetadata(t)
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	inserter := newMatchingHandoffInserter(t, fixture.database)
	// Prevent the analysis-only first process from consuming the successor.
	fixture.inventory.SetRiverInserter(delayedHandoffInserter{inserter})
	analysis := fixture.startWithMetadata(t, ctx)
	awaitRiverCompletion(t, ctx, fixture.events, *analysis.RiverJobID)
	stopRiverClient(t, fixture.client)

	var eventID uuid.UUID
	if err := fixture.database.NewRaw(`SELECT id FROM incoming_matching_reconcile_event
		WHERE source_operation_id=? AND reason='analysis_success' AND state='dispatched'`, analysis.ID).Scan(ctx, &eventID); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.database.ExecContext(ctx, `UPDATE river_job SET state='available', scheduled_at=now()
		WHERE id=(SELECT registered_job_id FROM incoming_matching_reconcile_event WHERE id=?)`, eventID); err != nil {
		t.Fatal(err)
	}
	if err := fixture.registry.SetMusicBrainzConfig(ctx, "self-hosted", "http://127.0.0.1:9"); err != nil {
		t.Fatal(err)
	}
	grouping := persistence.NewIncomingGroupingRepository(fixture.database)
	groups := service.NewIncomingGroups(grouping)
	factory := service.NewProviderFactory(fixture.registry, nil, nil, nil, nil)
	provider := service.NewProviderFetchService(fixture.registry, factory, persistence.NewProviderCacheRepository(fixture.database))
	reconcile := service.NewIncomingMatchingReconciliation(groups, grouping, provider, fixture.setup, inserter, fixture.inventory)
	matchingStarted := make(chan struct{}, 1)
	client, dbPool, err := StartWithWorkers(t.Context(), fixture.databaseURL, fixture.database.DB, func(workers *river.Workers) {
		river.AddWorker(workers, NewIncomingMatchingReconcileWorker(fixture.inventory, reconcile))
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
		dbPool.Close()
	})
	awaitIncomingMatchingReconcileEventDone(t, ctx, fixture.inventory, eventID)
	waitMatchingHandoff(t, ctx, matchingStarted, "matching after restart without dispatcher")
}
