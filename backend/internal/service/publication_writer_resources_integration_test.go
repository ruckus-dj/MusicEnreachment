//go:build integration

package service

import (
	"context"
	"errors"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

type concurrentPreparedInstallRepository struct {
	*persistence.SetupManagerRepository
	entered chan uuid.UUID
	resume  chan struct{}
	stopErr error
}

func (repo *concurrentPreparedInstallRepository) InstallPreparedPublicationCandidate(ctx context.Context, guard persistence.PublicationDeliveryGuard, result persistence.PublicationResult, install func(context.Context) error) (bool, error) {
	return repo.SetupManagerRepository.InstallPreparedPublicationCandidate(ctx, guard, result, func(ctx context.Context) error {
		repo.entered <- guard.OperationID
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-repo.resume:
			if repo.stopErr != nil {
				return repo.stopErr
			}
			return install(ctx)
		}
	})
}

func TestExplicitFirstPreparationSharesEpochWithOtherReaders(t *testing.T) {
	t.Parallel()
	runT11FirstPublication(t, func(fixture *t11FirstPublication) {
		runner := &t11TestRunner{delegate: audioDeliveryTestCommands{}}
		executor := fixture.newExecutor(publication.NewCoordinator(), runner, uuid.New())
		fixture.startPreparation(t)
		ctx, cancel := context.WithTimeout(fixture.ctx, 10*time.Second)
		defer cancel()
		other, err := fixture.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = other.Rollback() }()
		if _, err := other.ExecContext(ctx, `SELECT output_epoch FROM publication_namespace_state WHERE singleton FOR SHARE`); err != nil {
			t.Fatal(err)
		}
		if err := executor.ExecutePublicationPreparationDelivery(ctx, fixture.operationID, fixture.riverJobID, 1); err != nil {
			t.Fatalf("preparation with an unrelated epoch reader: %v", err)
		}
		if attempt := fixture.readAttempt(t); attempt == nil || attempt.PreparedCandidate == nil {
			t.Fatalf("handoff did not save its candidate: %+v", attempt)
		}
	})
}

func TestPreparedNativeInstallDoesNotHoldDatabaseRows(t *testing.T) {
	t.Parallel()
	runT11FirstPublication(t, func(fixture *t11FirstPublication) {
		ctx, cancel := context.WithTimeout(fixture.ctx, 10*time.Second)
		defer cancel()
		executor := fixture.newExecutor(publication.NewCoordinator(), audioDeliveryTestCommands{}, uuid.New())
		fixture.startPreparation(t)
		if err := executor.ExecutePublicationPreparationDelivery(ctx, fixture.operationID, fixture.riverJobID, 1); err != nil {
			t.Fatal(err)
		}
		attempt := fixture.readAttempt(t)
		jobID := fixture.startInstall(t, 1)
		gated := &concurrentPreparedInstallRepository{
			SetupManagerRepository: fixture.manager, entered: make(chan uuid.UUID, 1), resume: make(chan struct{}),
		}
		executor.repository = gated
		var worker sync.WaitGroup
		defer func() {
			cancel()
			worker.Wait()
		}()
		done := make(chan error, 1)
		worker.Go(func() { done <- executor.ExecutePublicationDelivery(ctx, fixture.operationID, jobID, 1) })
		select {
		case <-gated.entered:
		case err := <-done:
			t.Fatalf("delivery returned before entering native install: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if _, err := fixture.db.NewRaw(`SELECT id FROM release_track WHERE id=? FOR UPDATE NOWAIT`,
			fixture.positionID).Exec(ctx); err != nil {
			t.Fatalf("native install keeps the library position locked: %v", err)
		}
		if _, err := fixture.db.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton FOR UPDATE NOWAIT`).Exec(ctx); err != nil {
			t.Fatalf("native install keeps the output epoch locked: %v", err)
		}
		fixture.assertNoCurrent(t)

		runtime, err := fixture.registry.ReadRuntimeSettings(ctx)
		if err != nil {
			t.Fatal(err)
		}
		admin := persistence.NewSetupManagerRepository(fixture.db)
		err = admin.RunOutputSemanticsRefresh(ctx, persistence.OutputSemanticsRefreshRequest{
			ExpectedToolsRoot: runtime.ToolsDirectory, ExpectedOutputRoot: fixture.output,
			Refresh: func(context.Context) (map[string]string, error) {
				t.Error("output semantics probe ran during a pending native install")
				return nil, nil
			},
		})
		if !errors.Is(err, persistence.ErrPreparedPublicationInstallPending) {
			t.Fatalf("output semantics change did not defer to install permit: %v", err)
		}

		// Different process identity and independent in-process coordinator.
		// Replaying the same delivery must not take over a live native writer.
		contender := fixture.newExecutor(publication.NewCoordinator(), audioDeliveryTestCommands{}, uuid.New())
		contenderCtx, stopContender := context.WithTimeout(ctx, 2*time.Second)
		err = contender.ExecutePublicationDelivery(contenderCtx, fixture.operationID, jobID, 1)
		stopContender()
		if contenderCtx.Err() == context.DeadlineExceeded {
			t.Fatalf("competing process did not promptly defer to the current native installer: %v", err)
		}
		fixture.assertNoCurrent(t)
		close(gated.resume)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		fixture.assertCurrent(t, attempt)
	})
}

func TestPreparedNativeInstallTerminalDeliverySchedulesRecovery(t *testing.T) {
	t.Parallel()
	runT11FirstPublication(t, func(fixture *t11FirstPublication) {
		ctx := fixture.ctx
		client, err := river.NewClient(riverdatabasesql.New(fixture.db.DB), &river.Config{})
		if err != nil {
			t.Fatal(err)
		}
		fixture.manager.SetRiverInserter(client)
		executor := fixture.newExecutor(publication.NewCoordinator(), audioDeliveryTestCommands{}, uuid.New())
		fixture.startPreparation(t)
		if err := executor.ExecutePublicationPreparationDelivery(ctx, fixture.operationID, fixture.riverJobID, 1); err != nil {
			t.Fatal(err)
		}
		attempt := fixture.readAttempt(t)
		jobID := fixture.startInstall(t, 1)
		stop := make(chan struct{})
		close(stop)
		executor.repository = &concurrentPreparedInstallRepository{
			SetupManagerRepository: fixture.manager, entered: make(chan uuid.UUID, 1), resume: stop, stopErr: context.Canceled,
		}
		if err := executor.ExecutePublicationDelivery(ctx, fixture.operationID, jobID, 1); !errors.Is(err, context.Canceled) {
			t.Fatalf("interrupted install = %v, want cancellation", err)
		}
		if _, err := fixture.db.NewRaw(`UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, jobID).Exec(ctx); err != nil {
			t.Fatal(err)
		}
		if err := fixture.manager.RecoverTerminalPublicationJob(ctx, jobID); err != nil {
			t.Fatal(err)
		}
		var state string
		if err := fixture.db.NewRaw(`SELECT state FROM river_job WHERE id=?`, jobID).Scan(ctx, &state); err != nil || state != "available" {
			t.Fatalf("recovery delivery = %q, %v; want available", state, err)
		}
		fixture.assertNoCurrent(t)

		restarted := fixture.newExecutor(publication.NewCoordinator(), audioDeliveryTestCommands{}, uuid.New())
		jobID = fixture.startInstall(t, 2)
		if err := restarted.ExecutePublicationDelivery(ctx, fixture.operationID, jobID, 2); err != nil {
			t.Fatalf("recover terminal install: %v", err)
		}
		fixture.assertCurrent(t, attempt)
	})
}

func TestDistinctCurrentFirstInstallRecoveriesOverlapPostgreSQL(t *testing.T) {
	t.Parallel()
	t.Run("different parents", func(t *testing.T) {
		testDistinctCurrentFirstInstallRecoveriesOverlap(t, false)
	})
	t.Run("same parent", func(t *testing.T) {
		testDistinctCurrentFirstInstallRecoveriesOverlap(t, true)
	})
}

func testDistinctCurrentFirstInstallRecoveriesOverlap(t *testing.T, sameParent bool) {
	t.Helper()
	const firstTemplate = "Album/{TRACK_NAME}.{EXT}"
	secondTemplate := "Second/{TRACK_NAME}.{EXT}"
	if sameParent {
		secondTemplate = firstTemplate
	}
	runT11FirstPublication(t, func(first *t11FirstPublication) {
		executor := first.newExecutor(publication.NewCoordinator(), &t11TestRunner{delegate: audioDeliveryTestCommands{}}, uuid.New())
		if _, err := first.db.ExecContext(first.ctx, `
			CREATE FUNCTION reject_concurrent_recovery_settlement() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN RAISE EXCEPTION 'injected concurrent recovery settlement failure'; END $$;
			CREATE TRIGGER reject_concurrent_recovery_settlement BEFORE INSERT ON track_publication
			FOR EACH ROW EXECUTE FUNCTION reject_concurrent_recovery_settlement()
		`); err != nil {
			t.Fatal(err)
		}
		type pendingInstall struct {
			*t11FirstPublication
			attempt *persistence.TrackPublicationAttempt
			jobID   int64
		}
		pending := make([]pendingInstall, 0, 2)
		prepareRecovery := func(fixture *t11FirstPublication) {
			fixture.enableCurrentFirstExecution(t)
			fixture.replaceCurrentSourceLyrics(t, "[00:01.00]Ready lyrics")
			fixture.startPreparation(t)
			if err := executor.ExecutePublicationPreparationDelivery(fixture.ctx, fixture.operationID, fixture.riverJobID, 1); err != nil {
				t.Fatal(err)
			}
			attempt := fixture.readAttempt(t)
			if attempt == nil || attempt.PreparedCandidate == nil {
				op, err := fixture.manager.GetOperation(fixture.ctx, fixture.operationID)
				t.Fatalf("no prepared candidate for %s: operation=%+v err=%v", fixture.positionID, op, err)
			}
			installJob := fixture.startInstall(t, 1)
			installErr := executor.ExecutePublicationDelivery(fixture.ctx, fixture.operationID, installJob, 1)
			if installErr == nil || !strings.Contains(installErr.Error(), "injected concurrent recovery settlement failure") {
				t.Fatalf("interrupted install = %v, want an admitted rename followed by failed settlement", installErr)
			}
			pending = append(pending, pendingInstall{fixture, attempt, installJob})
		}
		prepareRecovery(first)
		second := first.addSecond(t, "Second publication", secondTemplate)
		if gotSameParent := path.Dir(first.target) == path.Dir(second.target); gotSameParent != sameParent {
			t.Fatalf("unexpected native test paths: %q, %q", first.target, second.target)
		}
		prepareRecovery(second)
		if _, err := first.db.ExecContext(first.ctx, `
			DROP TRIGGER reject_concurrent_recovery_settlement ON track_publication;
			DROP FUNCTION reject_concurrent_recovery_settlement()
		`); err != nil {
			t.Fatal(err)
		}
		for i := range pending {
			pending[i].jobID = pending[i].startInstall(t, 2)
		}
		gated := &concurrentPreparedInstallRepository{
			SetupManagerRepository: first.manager, entered: make(chan uuid.UUID, 2), resume: make(chan struct{}),
		}
		executor.repository = gated
		ctx, cancel := context.WithTimeout(first.ctx, 10*time.Second)
		var workers sync.WaitGroup
		defer func() {
			cancel()
			workers.Wait()
		}()
		results := make(chan error, 2)
		for _, item := range pending {
			workers.Go(func() {
				results <- executor.ExecutePublicationDelivery(ctx, item.operationID, item.jobID, 2)
			})
		}
		for range pending {
			select {
			case <-gated.entered:
			case err := <-results:
				t.Fatalf("delivery returned before both callbacks entered: %v", err)
			case <-ctx.Done():
				t.Fatal("independent native recovery callbacks did not overlap")
			}
		}
		close(gated.resume)
		for range pending {
			if err := <-results; err != nil {
				t.Fatal(err)
			}
		}
		for _, item := range pending {
			item.assertCurrent(t, item.attempt)
		}
	}, firstTemplate)
}
