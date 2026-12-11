//go:build integration

package service

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

type concurrentPreparedInstallRepository struct {
	*persistence.SetupManagerRepository
	entered chan uuid.UUID
	resume  chan struct{}
}

func (repo *concurrentPreparedInstallRepository) InstallPreparedPublicationCandidate(ctx context.Context, guard persistence.PublicationDeliveryGuard, result persistence.PublicationResult, install func(context.Context) error) (bool, error) {
	return repo.SetupManagerRepository.InstallPreparedPublicationCandidate(ctx, guard, result, func(ctx context.Context) error {
		repo.entered <- guard.OperationID
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-repo.resume:
			return install(ctx)
		}
	})
}

func TestDistinctCurrentFirstInstallRecoveriesOverlapPostgreSQL(t *testing.T) {
	runT11FirstPublication(t, func(first *t11FirstPublication) {
		executor := first.newExecutor(publication.NewCoordinator(), &t11TestRunner{delegate: audioDeliveryTestCommands{}}, uuid.New())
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
			target := filepath.Join(fixture.output, filepath.FromSlash(fixture.target))
			if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
				t.Fatal(err)
			}
			// Simulate a crash after the rename. Both deliveries use the real
			// guarded native readback and transaction to settle their files.
			if err := os.Rename(fixture.candidatePath(t, attempt), target); err != nil {
				t.Fatal(err)
			}
			pending = append(pending, pendingInstall{fixture, attempt, fixture.startInstall(t, 1)})
		}
		prepareRecovery(first)
		prepareRecovery(first.addSecond(t, "Second publication", "Second/{TRACK_NAME}.{EXT}"))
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
				results <- executor.ExecutePublicationDelivery(ctx, item.operationID, item.jobID, 1)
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
	})
}
