//go:build integration

package service

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/filedecision"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

// t11FirstPublication is one admitted first-publication attempt with its real
// source graph, verified tool installation, and output settings. Asset
// preparation is driven through the same durable handoff as production before
// the candidate stage is exercised.
type t11FirstPublication struct {
	t            *testing.T
	ctx          context.Context
	db           *bun.DB
	manager      *persistence.SetupManagerRepository
	registry     *settings.Registry
	publications *LibraryPublications
	deliveries   *sync.Map // fixture pickup stamps keyed by job and attempt

	releaseID, positionID, trackID, artistID, epoch uuid.UUID
	variantID                                       domain.MediaVariantID
	output, sourceFile, target                      string
	operationID                                     uuid.UUID
	riverJobID                                      int64
}

// t11TestRunner counts ffmpeg encode launches and can gate them so a test can
// observe both preparation deliveries in flight before either finishes.
type t11TestRunner struct {
	delegate PublicationCommandRunner
	calls    atomic.Int64
	started  chan struct{}
	release  chan struct{}
}

func (runner *t11TestRunner) Run(ctx context.Context, executable string, args ...string) (PublicationCommandResult, error) {
	runner.calls.Add(1)
	if runner.started != nil {
		runner.started <- struct{}{}
	}
	if runner.release != nil {
		select {
		case <-runner.release:
		case <-ctx.Done():
			return PublicationCommandResult{QuiescenceEstablished: true}, ctx.Err()
		}
	}
	return runner.delegate.Run(ctx, executable, args...)
}

func (runner *t11TestRunner) RunFile(ctx context.Context, request tools.FileCommandRequest) (PublicationCommandResult, error) {
	fileRunner, ok := runner.delegate.(PublicationFileCommandRunner)
	if !ok {
		return PublicationCommandResult{}, errors.New("test command runner has no file backend")
	}
	return fileRunner.RunFile(ctx, request)
}

func (runner *t11TestRunner) encodeCalls() int64 { return runner.calls.Load() }

func runT11FirstPublication(t *testing.T, run func(*t11FirstPublication), templates ...string) {
	t.Helper()
	var fixture *t11FirstPublication
	testPublicationSourceExecution(t, func(db *bun.DB, releaseID, positionID, trackID, epoch uuid.UUID, publications *LibraryPublications) {
		ctx := context.Background()
		manager := persistence.NewSetupManagerRepository(testpostgres.CheckOptimisticSQL(t, db))
		publications.repository = manager
		store := persistence.NewSettingsRepository(db)
		if len(templates) > 0 {
			if err := store.Set(ctx, settings.PublicationPathTemplateKey, templates[0]); err != nil {
				t.Fatal(err)
			}
		}
		registry := settings.New(store, nil)
		output, configured, err := registry.GetOutputDirectory(ctx)
		if err != nil || !configured {
			t.Fatalf("read fixture output directory = %q, %v", output, err)
		}
		var artistID uuid.UUID
		var variantID domain.MediaVariantID
		if err := db.NewRaw(`SELECT artist_id FROM release_artist WHERE release_id=? ORDER BY position LIMIT 1`, releaseID).Scan(ctx, &artistID); err != nil {
			t.Fatalf("read fixture artist: %v", err)
		}
		if err := db.NewRaw(`SELECT media_variant_id FROM track_source WHERE track_id=? AND selected=true`, trackID).Scan(ctx, &variantID); err != nil {
			t.Fatalf("read fixture media variant: %v", err)
		}
		preview, err := publications.PreviewFirst(ctx, releaseID, positionID)
		if err != nil || len(preview.Blockers) != 0 || preview.SelectedSource == nil {
			t.Fatalf("preview first publication = %+v, %v", preview, err)
		}
		operationID, err := publications.AdmitFirst(ctx, releaseID, positionID, FirstPublicationConfirmation{
			PreviewDigest: preview.ContextDigest, ExpectedEpoch: epoch,
		})
		if err != nil {
			t.Fatalf("admit first publication: %v", err)
		}
		fixture = &t11FirstPublication{
			t: t, ctx: ctx, db: db, manager: manager, registry: registry, publications: publications,
			deliveries: &sync.Map{},
			releaseID:  releaseID, positionID: positionID, trackID: trackID, artistID: artistID, variantID: variantID, epoch: epoch,
			output: output, operationID: operationID,
		}
		fixture.prepareAssets(t)
		fixture.reload(t)
		run(fixture)
	})
	if fixture == nil {
		t.Fatal("first-publication fixture was not admitted")
	}
}

func (fixture *t11FirstPublication) reload(t *testing.T) {
	t.Helper()
	attempt, err := fixture.manager.ReadPublicationAttempt(fixture.ctx, fixture.operationID)
	if err != nil || attempt == nil {
		t.Fatalf("read fixture publication attempt = %+v, %v", attempt, err)
	}
	operation, err := fixture.manager.GetOperation(fixture.ctx, fixture.operationID)
	if err != nil || operation == nil || operation.RiverJobID == nil {
		t.Fatalf("read fixture publication operation = %+v, %v", operation, err)
	}
	manifest, _, err := publicationTarget(attempt.NamespaceManifest)
	if err != nil {
		t.Fatalf("read fixture publication target: %v", err)
	}
	var configuredPath, relativePath string
	if err := fixture.db.NewRaw(`SELECT configured_path,relative_path FROM publication_source_hold WHERE operation_id=?`, fixture.operationID).
		Scan(fixture.ctx, &configuredPath, &relativePath); err != nil {
		t.Fatalf("read fixture source hold: %v", err)
	}
	fixture.riverJobID = *operation.RiverJobID
	fixture.target = manifest.RelativePath
	fixture.sourceFile = filepath.Join(configuredPath, filepath.FromSlash(relativePath))
}

// prepareAssets completes the durable lyrics preflight exactly as the River
// asset worker does, so the following delivery is a real first-audio
// preparation job rather than a synthetic one.
func (fixture *t11FirstPublication) prepareAssets(t *testing.T) {
	t.Helper()
	var operationID uuid.UUID
	var positionID uuid.UUID
	if err := fixture.db.NewRaw(`SELECT operation_id,position_id FROM track_publication_attempt WHERE position_id=?`, fixture.positionID).
		Scan(fixture.ctx, &operationID, &positionID); err != nil {
		t.Fatalf("read fixture attempt for asset preparation: %v", err)
	}
	if operationID == uuid.Nil {
		if fixture.operationID == uuid.Nil {
			t.Fatal("fixture publication operation is unknown")
		}
		operationID = fixture.operationID
	}
	operation, err := fixture.manager.GetOperation(fixture.ctx, operationID)
	if err != nil || operation == nil || operation.RiverJobID == nil {
		t.Fatalf("read fixture asset operation = %+v, %v", operation, err)
	}
	var kind, queue string
	if err := fixture.db.NewRaw(`SELECT kind,queue FROM river_job WHERE id=?`, *operation.RiverJobID).Scan(fixture.ctx, &kind, &queue); err != nil {
		t.Fatalf("read fixture River queue: %v", err)
	}
	switch {
	case kind == (publication.AssetsArgs{}).Kind():
		stamp := fixture.startStampedRiverJob(t, *operation.RiverJobID, 1, queue)
		preparer := NewPublicationAssetPreparer(
			fixture.manager, libraryPublicationTestInserter{},
			NewPublicationLyricsResolver(fixture.registry, nil), fixture.registry, tools.Platform{}, nil,
		)
		if err := preparer.PreparePublicationAssets(deliverydiagnostic.WithExecutionStamp(fixture.ctx, stamp),
			operationID, *operation.RiverJobID, 1); err != nil {
			t.Fatalf("prepare fixture publication assets: %v", err)
		}
		if _, err := fixture.db.ExecContext(fixture.ctx, `UPDATE river_job SET state='completed',finalized_at=now() WHERE id=?`, *operation.RiverJobID); err != nil {
			t.Fatalf("complete fixture asset job: %v", err)
		}
	case kind == (publication.TrackArgs{}).Kind() && queue == publication.PreparationQueue:
	default:
		t.Fatalf("fixture publication job = kind %q queue %q; want assets or preparation", kind, queue)
	}
	fixture.operationID = operationID
	fixture.reload(t)
}

func (fixture *t11FirstPublication) addSecond(t *testing.T, title, template string) *t11FirstPublication {
	t.Helper()
	if template != "" {
		if err := persistence.NewSettingsRepository(fixture.db).Set(fixture.ctx, settings.PublicationPathTemplateKey, template); err != nil {
			t.Fatalf("set second publication template: %v", err)
		}
	}
	trackID, positionID, recordingID := uuid.New(), uuid.New(), uuid.New()
	if err := fixture.db.RunInTx(fixture.ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO local_track(id,title,metadata) VALUES (?,?, '{"artist_credit_origin":{"version":1,"kind":"provider_position"}}'::jsonb)`, trackID, title); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO local_recording(id,title) VALUES (?,?)`, recordingID, title); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `WITH fixture_position AS (
			INSERT INTO release_track(id,release_id,track_id,recording_id,position) VALUES (?,?,?,?,1) RETURNING release_id, medium
		), fixture_medium AS (
			INSERT INTO release_medium(release_id,medium)
			SELECT DISTINCT release_id, medium FROM fixture_position
			ON CONFLICT (release_id,medium) DO NOTHING
		) SELECT 1 FROM fixture_position`, positionID, fixture.releaseID, trackID, recordingID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO track_artist(track_id,artist_id,position,name,name_join_phrase) VALUES (?,?,0,'Artist','')`, trackID, fixture.artistID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method,metadata) VALUES (?,?,?,true,true,'manual','{}'::jsonb)`, uuid.New(), trackID, fixture.variantID); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed second first-publication position: %v", err)
	}
	preview, err := fixture.publications.PreviewFirst(fixture.ctx, fixture.releaseID, positionID)
	if err != nil || len(preview.Blockers) != 0 || preview.SelectedSource == nil {
		t.Fatalf("preview second first publication = %+v, %v", preview, err)
	}
	operationID, err := fixture.publications.AdmitFirst(fixture.ctx, fixture.releaseID, positionID, FirstPublicationConfirmation{
		PreviewDigest: preview.ContextDigest, ExpectedEpoch: fixture.epoch,
	})
	if err != nil {
		t.Fatalf("admit second first publication: %v", err)
	}
	second := &t11FirstPublication{
		t: fixture.t, ctx: fixture.ctx, db: fixture.db, manager: fixture.manager, registry: fixture.registry, publications: fixture.publications,
		deliveries: fixture.deliveries,
		releaseID:  fixture.releaseID, positionID: positionID, trackID: trackID, artistID: fixture.artistID, variantID: fixture.variantID,
		epoch: fixture.epoch, output: fixture.output, operationID: operationID,
	}
	second.prepareAssets(t)
	second.reload(t)
	return second
}

func (fixture *t11FirstPublication) startStampedRiverJob(t *testing.T, jobID int64, attempt int, queue string) deliverydiagnostic.ExecutionStamp {
	t.Helper()
	stamp := deliverydiagnostic.ExecutionStamp{JobID: jobID, Attempt: attempt}
	if err := fixture.db.NewRaw(`UPDATE river_job SET state='running',attempt=?,attempted_at=now() WHERE id=? AND queue=? RETURNING attempted_at`,
		attempt, jobID, queue).Scan(fixture.ctx, &stamp.AttemptedAt); err != nil {
		t.Fatalf("start fixture River job %d in queue %q: %v", jobID, queue, err)
	}
	fixture.deliveries.Store(publicationTestDeliveryKey{jobID, attempt}, stamp)
	return stamp
}

func (fixture *t11FirstPublication) startRiverJob(t *testing.T, jobID int64, attempt int, queue string) {
	t.Helper()
	fixture.startStampedRiverJob(t, jobID, attempt, queue)
}

func (fixture *t11FirstPublication) startPreparation(t *testing.T) {
	t.Helper()
	fixture.startRiverJob(t, fixture.riverJobID, 1, publication.PreparationQueue)
}

func (fixture *t11FirstPublication) startInstall(t *testing.T, attempt int) int64 {
	t.Helper()
	operation, err := fixture.manager.GetOperation(fixture.ctx, fixture.operationID)
	if err != nil || operation == nil || operation.RiverJobID == nil {
		t.Fatalf("read fixture install operation = %+v, %v", operation, err)
	}
	fixture.startRiverJob(t, *operation.RiverJobID, attempt, publication.Queue)
	return *operation.RiverJobID
}

func (fixture *t11FirstPublication) readAttempt(t *testing.T) *persistence.TrackPublicationAttempt {
	t.Helper()
	attempt, err := fixture.manager.ReadPublicationAttempt(fixture.ctx, fixture.operationID)
	if err != nil {
		t.Fatalf("read fixture publication attempt: %v", err)
	}
	return attempt
}

func (fixture *t11FirstPublication) candidatePath(t *testing.T, attempt *persistence.TrackPublicationAttempt) string {
	t.Helper()
	if attempt == nil || attempt.PreparedCandidate == nil {
		t.Fatal("fixture has no prepared candidate receipt")
	}
	return filepath.Join(fixture.output, publicationStagingTechnicalDir, publicationStagingDir, attempt.PreparedCandidate.DirectoryName, attempt.PreparedCandidate.FileName)
}

func (fixture *t11FirstPublication) stagingDirectory(t *testing.T, attempt *persistence.TrackPublicationAttempt) string {
	t.Helper()
	if attempt == nil || attempt.PreparedCandidate == nil {
		t.Fatal("fixture has no prepared candidate receipt")
	}
	return filepath.Join(fixture.output, publicationStagingTechnicalDir, publicationStagingDir, attempt.PreparedCandidate.DirectoryName)
}

type publicationTestDeliveryKey struct {
	jobID   int64
	attempt int
}

type stampedPublicationTestExecutor struct {
	*PublicationExecutor
	deliveries *sync.Map
}

func (executor *stampedPublicationTestExecutor) deliveryContext(ctx context.Context, jobID int64, attempt int) context.Context {
	// Explicit stamps let tests simulate a stale worker. Otherwise use the
	// stamp captured when the fixture picked up this delivery, never the DB row.
	if _, explicit := deliverydiagnostic.ExecutionStampFromContext(ctx); !explicit {
		if stamp, ok := executor.deliveries.Load(publicationTestDeliveryKey{jobID, attempt}); ok {
			return deliverydiagnostic.WithExecutionStamp(ctx, stamp.(deliverydiagnostic.ExecutionStamp))
		}
	}
	return ctx
}

func (executor *stampedPublicationTestExecutor) ExecutePublicationDelivery(ctx context.Context, operationID uuid.UUID, jobID int64, attempt int) error {
	return executor.PublicationExecutor.ExecutePublicationDelivery(executor.deliveryContext(ctx, jobID, attempt), operationID, jobID, attempt)
}

func (executor *stampedPublicationTestExecutor) ExecutePublicationPreparationDelivery(ctx context.Context, operationID uuid.UUID, jobID int64, attempt int) error {
	return executor.PublicationExecutor.ExecutePublicationPreparationDelivery(executor.deliveryContext(ctx, jobID, attempt), operationID, jobID, attempt)
}

func (fixture *t11FirstPublication) newExecutor(coordinator *publication.Coordinator, runner PublicationCommandRunner, boot uuid.UUID) *stampedPublicationTestExecutor {
	executor := NewPublicationExecutor(
		fixture.manager, fixture.registry,
		tools.Platform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH},
		coordinator, boot, runner,
	).WithPreparedCandidateInserter(libraryPublicationTestInserter{})
	return &stampedPublicationTestExecutor{PublicationExecutor: executor, deliveries: fixture.deliveries}
}

func (fixture *t11FirstPublication) assertNoCurrent(t *testing.T) {
	t.Helper()
	var count int
	if err := fixture.db.NewRaw(`SELECT count(*) FROM track_publication WHERE position_id=?`, fixture.positionID).Scan(fixture.ctx, &count); err != nil {
		t.Fatalf("read CURRENT publication count: %v", err)
	}
	if count != 0 {
		t.Fatalf("CURRENT publication rows = %d, want none", count)
	}
}

func (fixture *t11FirstPublication) assertCurrent(t *testing.T, attempt *persistence.TrackPublicationAttempt) {
	t.Helper()
	var current persistence.TrackPublication
	if err := fixture.db.NewSelect().Model(&current).Where("position_id=?", fixture.positionID).Scan(fixture.ctx); err != nil {
		t.Fatalf("read CURRENT publication: %v", err)
	}
	if current.Generation != attempt.CandidateGeneration {
		t.Fatalf("CURRENT generation = %s, want %s", current.Generation, attempt.CandidateGeneration)
	}
}

func TestPublicationPreparationRunsInParallelAndInstallsOnSingleSlotPostgreSQL(t *testing.T) {
	t.Parallel()
	runT11FirstPublication(t, func(first *t11FirstPublication) {
		second := first.addSecond(t, "Published track", "Second/{TRACK_NAME}.{EXT}")
		runner := &t11TestRunner{delegate: audioDeliveryTestCommands{}, started: make(chan struct{}, 4), release: make(chan struct{})}
		coordinator := publication.NewCoordinator()
		executor := first.newExecutor(coordinator, runner, uuid.New())

		first.startPreparation(t)
		second.startPreparation(t)
		ctx, cancel := context.WithTimeout(first.ctx, 30*time.Second)
		var wait sync.WaitGroup
		defer func() {
			cancel()
			wait.Wait()
		}()
		errorsByPosition := make(chan error, 2)
		for i, fixture := range []*t11FirstPublication{first, second} {
			fixture := fixture
			wait.Add(1)
			go func() {
				defer wait.Done()
				errorsByPosition <- executor.ExecutePublicationPreparationDelivery(ctx, fixture.operationID, fixture.riverJobID, 1)
			}()
			// The command stage is reached after releasing the staging quota lease.
			// Keep the first command blocked while the second delivery starts.
			select {
			case <-runner.started:
			case err := <-errorsByPosition:
				t.Fatalf("preparation returned before both candidates reached the command stage: %v", err)
			case <-ctx.Done():
				t.Fatalf("both preparations did not reach the command stage (started %d): %v", i, ctx.Err())
			}
		}
		// Preparation claims do not hold the native writer or reset resource
		// while a subprocess is running.
		releaseOutput, err := coordinator.Acquire(ctx, []publication.ResourceLock{
			{Key: OutputResetResource, Mode: publication.Exclusive},
			{Key: publicationPositionResource(first.positionID), Mode: publication.Exclusive},
		})
		if err != nil {
			t.Fatalf("acquire writer resources during preparation: %v", err)
		}
		releaseOutput()
		close(runner.release)
		wait.Wait()
		close(errorsByPosition)
		for err := range errorsByPosition {
			if err != nil {
				t.Fatalf("parallel preparation delivery: %v", err)
			}
		}
		if calls := runner.encodeCalls(); calls != 2 {
			t.Fatalf("parallel preparation encode calls = %d, want one per candidate (2)", calls)
		}
		for _, fixture := range []*t11FirstPublication{first, second} {
			attempt := fixture.readAttempt(t)
			if attempt == nil || attempt.PreparedCandidate == nil {
				t.Fatalf("position %s has no prepared candidate", fixture.positionID)
			}
			if _, err := uuid.Parse(attempt.PreparedCandidate.DirectoryName); err != nil {
				t.Fatalf("candidate directory name %q is not a UUID: %v", attempt.PreparedCandidate.DirectoryName, err)
			}
			if _, err := os.Stat(fixture.candidatePath(t, attempt)); err != nil {
				t.Fatalf("staged candidate for position %s: %v", fixture.positionID, err)
			}
			if attempt.PreparedCandidate.Result.Observation.RelativePath != fixture.target {
				t.Fatalf("candidate observation target = %q, want %q", attempt.PreparedCandidate.Result.Observation.RelativePath, fixture.target)
			}
		}

		for _, fixture := range []*t11FirstPublication{first, second} {
			attempt := fixture.readAttempt(t)
			jobID := fixture.startInstall(t, 1)
			if err := executor.ExecutePublicationDelivery(fixture.ctx, fixture.operationID, jobID, 1); err != nil {
				t.Fatalf("install position %s: %v", fixture.positionID, err)
			}
			fixture.assertCurrent(t, attempt)
			if remaining := fixture.readAttempt(t); remaining != nil {
				t.Fatalf("position %s retained attempt after install: %+v", fixture.positionID, remaining)
			}
		}
		if calls := runner.encodeCalls(); calls != 2 {
			t.Fatalf("install repeated an encode: calls=%d, want 2", calls)
		}
	})
}

func TestPublicationReconciliationCoalescesAcrossQueuedAndRunningFLACPreparation(t *testing.T) {
	t.Parallel()
	runT11FirstPublication(t, func(fixture *t11FirstPublication) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		request := func() int64 {
			t.Helper()
			if err := fixture.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				return fixture.manager.RequestPublicationReconciliationWith(ctx, tx, fixture.epoch,
					[]uuid.UUID{fixture.positionID}, []string{"source_selection"})
			}); err != nil {
				t.Fatal(err)
			}
			if err := fixture.publications.ApplyPendingPublicationChanges(ctx, fixture.epoch, fixture.positionID); err != nil {
				t.Fatal(err)
			}
			if pending, err := fixture.manager.ReadPendingPublicationUpdate(ctx, fixture.epoch, fixture.positionID); err != nil || pending != nil {
				t.Fatalf("reconciliation must not bypass the retained delivery: %+v, %v", pending, err)
			}
			var generation int64
			if err := fixture.db.NewRaw(`SELECT requested_generation FROM publication_reconciliation_request
				WHERE output_epoch=? AND position_id=?`, fixture.epoch, fixture.positionID).Scan(ctx, &generation); err != nil {
				t.Fatal(err)
			}
			return generation
		}
		countJobs := func() int {
			t.Helper()
			var count int
			if err := fixture.db.NewRaw(`SELECT count(*) FROM river_job WHERE kind='publish_track_v1'`).Scan(ctx, &count); err != nil {
				t.Fatal(err)
			}
			return count
		}
		queued := countJobs()
		request()
		queuedGeneration := request()
		if got := countJobs(); got != queued {
			t.Fatalf("queued duplicate created another publication delivery: %d → %d", queued, got)
		}

		runner := &t11TestRunner{delegate: audioDeliveryTestCommands{}, started: make(chan struct{}, 4), release: make(chan struct{})}
		coordinator := publication.NewCoordinator()
		fixture.publications.coordinator = coordinator
		executor := fixture.newExecutor(coordinator, runner, uuid.New())
		fixture.startPreparation(t)
		var wait sync.WaitGroup
		done := make(chan error, 1)
		wait.Go(func() {
			done <- executor.ExecutePublicationPreparationDelivery(ctx, fixture.operationID, fixture.riverJobID, 1)
		})
		defer func() {
			cancel()
			wait.Wait()
		}()
		select {
		case <-runner.started:
		case err := <-done:
			t.Fatalf("preparation returned before the command stage: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		runningGeneration := request()
		if runningGeneration <= queuedGeneration {
			t.Fatalf("running demand did not advance queued generation: %d → %d", queuedGeneration, runningGeneration)
		}
		fixture.assertNoCurrent(t)
		close(runner.release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		attempt := fixture.readAttempt(t)
		if attempt == nil || attempt.PreparedCandidate == nil {
			t.Fatal("expected prepared FLAC candidate")
		}
		if err := executor.ExecutePublicationDelivery(ctx, fixture.operationID, fixture.startInstall(t, 1), 1); err != nil {
			t.Fatal(err)
		}
		if pending, err := fixture.manager.ReadPendingPublicationUpdate(ctx, fixture.epoch, fixture.positionID); err != nil || pending == nil || pending.ObservedGeneration < runningGeneration {
			t.Fatalf("running demand was lost at installation: %+v, %v", pending, err)
		}
		installedJobs, installedCalls := countJobs(), runner.encodeCalls()
		filename := filepath.Join(fixture.output, filepath.FromSlash(fixture.target))
		installed, err := os.ReadFile(filename)
		if err != nil {
			t.Fatal(err)
		}
		if err := fixture.publications.ApplyPendingPublicationChanges(ctx, fixture.epoch, fixture.positionID); err != nil {
			t.Fatal(err)
		}
		if pending, err := fixture.manager.ReadPendingPublicationUpdate(ctx, fixture.epoch, fixture.positionID); err != nil || pending != nil {
			t.Fatalf("matching installed output should settle pending demand: %+v, %v", pending, err)
		}
		fixture.assertCurrent(t, attempt)
		if jobs, calls := countJobs(), runner.encodeCalls(); jobs != installedJobs || calls != installedCalls {
			t.Fatalf("no-op reconciliation queued or prepared again: jobs %d → %d, calls %d → %d", installedJobs, jobs, installedCalls, calls)
		}
		if after, err := os.ReadFile(filename); err != nil || !bytes.Equal(installed, after) {
			t.Fatalf("no-op reconciliation changed the installed FLAC: %v", err)
		}
	})
}

func TestPublicationPreparedCandidateRestartAfterHandoffDoesNotReencodePostgreSQL(t *testing.T) {
	t.Parallel()
	runT11FirstPublication(t, func(fixture *t11FirstPublication) {
		runner := &t11TestRunner{delegate: audioDeliveryTestCommands{}}
		preparationExecutor := fixture.newExecutor(publication.NewCoordinator(), runner, uuid.New())
		fixture.startPreparation(t)
		if err := preparationExecutor.ExecutePublicationPreparationDelivery(fixture.ctx, fixture.operationID, fixture.riverJobID, 1); err != nil {
			t.Fatalf("prepare first publication candidate: %v", err)
		}
		encoded := runner.encodeCalls()
		if encoded == 0 {
			t.Fatal("preparation did not invoke the encoder")
		}
		attempt := fixture.readAttempt(t)
		receipt := attempt.PreparedCandidate
		if receipt == nil {
			t.Fatal("preparation did not commit a candidate receipt")
		}
		if receipt.OutputPath != fixture.output {
			t.Fatalf("first publication output path = %q, want %q", receipt.OutputPath, fixture.output)
		}
		candidatePath := fixture.candidatePath(t, attempt)
		leaves, err := os.ReadDir(filepath.Dir(candidatePath))
		if err != nil || len(leaves) != 2 || leaves[0].Name() != publicationStagingWriterLock || leaves[1].Name() != receipt.FileName {
			t.Fatalf("prepared staging should contain only the candidate and writer lease: %v, %v", leaves, err)
		}
		candidateBytes, err := os.ReadFile(candidatePath)
		if err != nil {
			t.Fatalf("read prepared candidate: %v", err)
		}
		// A redelivery of the already-handed-off preparation job must be a no-op.
		if err := preparationExecutor.ExecutePublicationPreparationDelivery(fixture.ctx, fixture.operationID, fixture.riverJobID, 1); err != nil {
			t.Fatalf("preparation redelivery after handoff: %v", err)
		}
		if runner.encodeCalls() != encoded {
			t.Fatalf("preparation redelivery re-encoded: calls=%d, want %d", runner.encodeCalls(), encoded)
		}

		// Model a remount by replacing the tree while preserving the configured
		// path, staged bytes, size and observed modification time. The new
		// writer marker does not inherit cleanup authority from the receipt.
		original, err := os.Stat(candidatePath)
		if err != nil {
			t.Fatal(err)
		}
		markerPath := filepath.Join(filepath.Dir(candidatePath), publicationStagingWriterLock)
		originalMarker, err := os.Stat(markerPath)
		if err != nil {
			t.Fatal(err)
		}
		oldRoot := filepath.Join(t.TempDir(), "old-output")
		if err := os.Rename(fixture.output, oldRoot); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(candidatePath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(markerPath, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		replacementTime := originalMarker.ModTime().Add(-time.Hour)
		if err := os.Chtimes(markerPath, replacementTime, replacementTime); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(filepath.Dir(filepath.Dir(candidatePath)), publicationStagingQuotaLock), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(candidatePath, candidateBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(candidatePath, original.ModTime(), original.ModTime()); err != nil {
			t.Fatal(err)
		}
		remounted, err := os.Stat(candidatePath)
		if err != nil || !samePublicationCandidateMeasurement(original, remounted) {
			t.Fatalf("replacement candidate does not match the recorded version: %v", err)
		}

		if _, err := fixture.db.ExecContext(fixture.ctx,
			`UPDATE river_job SET state='completed',finalized_at=now() WHERE id=?`, fixture.riverJobID); err != nil {
			t.Fatal(err)
		}
		installJobID := fixture.startInstall(t, 1)
		restarted := fixture.newExecutor(publication.NewCoordinator(), runner, uuid.New())
		if err := restarted.ExecutePublicationDelivery(fixture.ctx, fixture.operationID, installJobID, 1); err != nil {
			t.Fatalf("install after restart: %v", err)
		}
		if runner.encodeCalls() != encoded {
			t.Fatalf("install after restart re-encoded: calls=%d, want %d", runner.encodeCalls(), encoded)
		}
		if remaining := fixture.readAttempt(t); remaining != nil {
			t.Fatalf("attempt after install = %+v, want consumed", remaining)
		}
		fixture.assertCurrent(t, attempt)
		installed, err := os.ReadFile(filepath.Join(fixture.output, filepath.FromSlash(fixture.target)))
		if err != nil || !bytes.Equal(installed, candidateBytes) {
			t.Fatalf("installed bytes after restart = %d, %v; want %d", len(installed), err, len(candidateBytes))
		}
		if _, err := os.Stat(markerPath); err != nil {
			t.Fatalf("installed candidate is not authority to delete the replacement marker: %v", err)
		}
		sweeper := NewPublicationWorkspaceSweeper(fixture.manager, nil)
		if err := sweeper.Sweep(fixture.ctx); publicationWorkspaceCleanupReason(err) != "unknown_contents" {
			t.Fatalf("sweep remounted workspace = %v, want a mismatched-marker refusal", err)
		}
		if _, err := os.Stat(markerPath); err != nil {
			t.Fatalf("sweep removed the replacement marker: %v", err)
		}
		var phase string
		if err := fixture.db.NewRaw(`SELECT cleanup_phase FROM publication_workspace WHERE id=?`, receipt.DirectoryName).
			Scan(fixture.ctx, &phase); err != nil || phase != "pending" {
			t.Fatalf("remounted workspace cleanup phase = %q, %v; want pending", phase, err)
		}
	})
}

func TestCommittedPreparedPublicationDefersCleanupUntilPreparationJobCompletes(t *testing.T) {
	t.Parallel()
	runT11FirstPublication(t, func(fixture *t11FirstPublication) {
		executor := fixture.newExecutor(publication.NewCoordinator(), audioDeliveryTestCommands{}, uuid.New())
		fixture.startPreparation(t)
		if err := executor.ExecutePublicationPreparationDelivery(fixture.ctx, fixture.operationID, fixture.riverJobID, 1); err != nil {
			t.Fatal(err)
		}
		attempt := fixture.readAttempt(t)
		installJobID := fixture.startInstall(t, 1)
		if err := executor.ExecutePublicationDelivery(fixture.ctx, fixture.operationID, installJobID, 1); err != nil {
			t.Fatal(err)
		}
		fixture.assertCurrent(t, attempt)
		staged := fixture.stagingDirectory(t, attempt)
		if _, err := os.Stat(filepath.Join(staged, publicationStagingWriterLock)); err != nil {
			t.Fatalf("install removed the writer marker before the allocating job was terminal: %v", err)
		}
		if _, err := fixture.db.ExecContext(fixture.ctx,
			`UPDATE river_job SET state='completed',finalized_at=now() WHERE id=?`, fixture.riverJobID); err != nil {
			t.Fatal(err)
		}
		if err := NewPublicationWorkspaceSweeper(fixture.manager, nil).Sweep(fixture.ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(staged); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("settled workspace after fenced sweep = %v; want absent", err)
		}
		var retained bool
		if err := fixture.db.NewRaw(`SELECT EXISTS (SELECT 1 FROM publication_workspace WHERE id=?)`, attempt.PreparedCandidate.DirectoryName).
			Scan(fixture.ctx, &retained); err != nil || retained {
			t.Fatalf("settled workspace registration retained = %t, %v; want retired", retained, err)
		}
		fixture.assertCurrent(t, attempt)
	})
}

func TestFirstPublicationRejectsDifferentOutputPathPostgreSQL(t *testing.T) {
	t.Parallel()
	runT11FirstPublication(t, func(fixture *t11FirstPublication) {
		executor := fixture.newExecutor(publication.NewCoordinator(), audioDeliveryTestCommands{}, uuid.New())
		fixture.startPreparation(t)
		if err := executor.ExecutePublicationPreparationDelivery(fixture.ctx, fixture.operationID, fixture.riverJobID, 1); err != nil {
			t.Fatalf("prepare candidate: %v", err)
		}
		attempt := fixture.readAttempt(t)
		if _, err := fixture.db.NewRaw(`UPDATE track_publication_attempt
			SET prepared_candidate=jsonb_set(prepared_candidate,'{output_path}',to_jsonb(?::text)) WHERE operation_id=?`,
			filepath.Join(fixture.output, "different"), fixture.operationID).Exec(fixture.ctx); err != nil {
			t.Fatal(err)
		}
		installJobID := fixture.startInstall(t, 1)
		err := executor.ExecutePublicationDelivery(fixture.ctx, fixture.operationID, installJobID, 1)
		if err == nil || !strings.Contains(err.Error(), "output path changed") {
			t.Fatalf("install with different receipt root = %v; want path mismatch", err)
		}
		if _, err := os.Stat(fixture.candidatePath(t, attempt)); err != nil {
			t.Fatalf("refusal changed the private candidate: %v", err)
		}
		fixture.assertNoCurrent(t)
	})
}

func TestPublicationPreparationRestartBeforeHandoffRebuildsUncommittedFile(t *testing.T) {
	t.Parallel()
	runT11FirstPublication(t, func(fixture *t11FirstPublication) {
		runner := &t11TestRunner{delegate: audioDeliveryTestCommands{}}
		first := fixture.newExecutor(publication.NewCoordinator(), runner, uuid.New())
		_, err := fixture.db.ExecContext(fixture.ctx, `
			CREATE FUNCTION reject_candidate_handoff() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				IF NEW.kind='publish_track_v1' AND NEW.queue='publication' THEN
					RAISE EXCEPTION 'injected handoff failure';
				END IF;
				RETURN NEW;
			END $$;
			CREATE TRIGGER reject_candidate_handoff BEFORE INSERT ON river_job
				FOR EACH ROW EXECUTE FUNCTION reject_candidate_handoff()
		`)
		if err != nil {
			t.Fatal(err)
		}
		fixture.startPreparation(t)
		if err := first.ExecutePublicationPreparationDelivery(fixture.ctx, fixture.operationID, fixture.riverJobID, 1); err == nil {
			t.Fatal("preparation unexpectedly committed the handoff")
		}
		if receipt := fixture.readAttempt(t).PreparedCandidate; receipt != nil {
			t.Fatalf("failed transaction left readiness evidence: %+v", receipt)
		}
		stagingRoot := filepath.Join(fixture.output, publicationStagingTechnicalDir, publicationStagingDir)
		entries, err := os.ReadDir(stagingRoot)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if entry.IsDir() {
				t.Fatalf("rolled-back handoff retained %q", entry.Name())
			}
		}
		// A crash can also leave an unrelated directory with no cleanup proof.
		orphan := filepath.Join(stagingRoot, uuid.NewString())
		if err := os.Mkdir(orphan, 0o700); err != nil {
			t.Fatal(err)
		}
		_, err = fixture.db.ExecContext(fixture.ctx, `
			DROP TRIGGER reject_candidate_handoff ON river_job;
			UPDATE publication_execution_claim SET state='executing'
		`)
		if err != nil {
			t.Fatal(err)
		}
		fixture.startRiverJob(t, fixture.riverJobID, 2, publication.PreparationQueue)
		restarted := fixture.newExecutor(publication.NewCoordinator(), runner, uuid.New())
		if err := restarted.ExecutePublicationPreparationDelivery(fixture.ctx, fixture.operationID, fixture.riverJobID, 2); err != nil {
			t.Fatal(err)
		}
		if runner.encodeCalls() != 2 || fixture.readAttempt(t).PreparedCandidate == nil {
			t.Fatalf("restart must rebuild only the uncommitted candidate; encode calls = %d", runner.encodeCalls())
		}
		if _, err := os.Stat(orphan); err != nil {
			t.Fatalf("abandoned directory without cleanup authority was not preserved: %v", err)
		}
	})
}

func TestPublicationPreparedCandidateRenameBeforeCommitSettlesMatchingTuplePostgreSQL(t *testing.T) {
	t.Parallel()
	runT11FirstPublication(t, func(fixture *t11FirstPublication) {
		runner := &t11TestRunner{delegate: audioDeliveryTestCommands{}}
		executor := fixture.newExecutor(publication.NewCoordinator(), runner, uuid.New())
		fixture.startPreparation(t)
		if err := executor.ExecutePublicationPreparationDelivery(fixture.ctx, fixture.operationID, fixture.riverJobID, 1); err != nil {
			t.Fatalf("prepare first publication candidate: %v", err)
		}
		encoded := runner.encodeCalls()
		attempt := fixture.readAttempt(t)
		candidateBytes, err := os.ReadFile(fixture.candidatePath(t, attempt))
		if err != nil {
			t.Fatalf("read prepared candidate: %v", err)
		}
		installJobID := fixture.startInstall(t, 1)
		const trigger = "reject_test_t11_publication_insert"
		if _, err := fixture.db.ExecContext(fixture.ctx, `CREATE FUNCTION `+trigger+`() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected t11 settlement failure'; END $$`); err != nil {
			t.Fatalf("create settlement trigger: %v", err)
		}
		if _, err := fixture.db.ExecContext(fixture.ctx, `CREATE TRIGGER `+trigger+` BEFORE INSERT ON track_publication FOR EACH ROW EXECUTE FUNCTION `+trigger+`()`); err != nil {
			t.Fatalf("create settlement trigger: %v", err)
		}
		installErr := executor.ExecutePublicationDelivery(fixture.ctx, fixture.operationID, installJobID, 1)
		if _, err := fixture.db.ExecContext(fixture.ctx, `DROP TRIGGER IF EXISTS `+trigger+` ON track_publication`); err != nil {
			t.Fatalf("drop settlement trigger: %v", err)
		}
		if _, err := fixture.db.ExecContext(fixture.ctx, `DROP FUNCTION IF EXISTS `+trigger+`()`); err != nil {
			t.Fatalf("drop settlement function: %v", err)
		}
		if installErr == nil || !strings.Contains(installErr.Error(), "injected t11 settlement failure") {
			t.Fatalf("interrupted install error = %v, want injected settlement failure", installErr)
		}
		installedPath := filepath.Join(fixture.output, filepath.FromSlash(fixture.target))
		installed, err := os.ReadFile(installedPath)
		if err != nil || !bytes.Equal(installed, candidateBytes) {
			t.Fatalf("installed target after aborted settlement = %d bytes, %v", len(installed), err)
		}
		installedInfo, err := os.Stat(installedPath)
		if err != nil {
			t.Fatal(err)
		}
		fixture.assertNoCurrent(t)
		attempt = fixture.readAttempt(t)
		if attempt == nil || attempt.PreparedCandidate == nil {
			t.Fatal("aborted settlement consumed the durable candidate receipt")
		}
		if runner.encodeCalls() != encoded {
			t.Fatalf("aborted settlement re-encoded: calls=%d, want %d", runner.encodeCalls(), encoded)
		}
		// Model a process that died while still owning the claim. On the next
		// boot settle the exact reserved file version without rewriting it.
		oldBoot := uuid.New()
		result, err := fixture.db.ExecContext(fixture.ctx, `UPDATE publication_execution_claim SET state='executing',boot_uuid=? WHERE operation_id=?`,
			oldBoot, fixture.operationID)
		if err != nil {
			t.Fatalf("restore interrupted claim: %v", err)
		}
		if affected, err := result.RowsAffected(); err != nil || affected != 1 {
			t.Fatalf("restore interrupted claim rows=%d err=%v", affected, err)
		}
		if err := os.Remove(fixture.sourceFile); err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.db.NewRaw(`UPDATE source_root SET status='unavailable',safe_error='source is offline'
			WHERE id IN (SELECT source_root_id FROM publication_source_hold WHERE operation_id=?)`, fixture.operationID).Exec(fixture.ctx); err != nil {
			t.Fatal(err)
		}
		installJobID = fixture.startInstall(t, 2)
		restarted := fixture.newExecutor(publication.NewCoordinator(), runner, uuid.New())
		if _, err := fixture.db.NewRaw(`UPDATE track_source SET selected=false WHERE track_id=? AND media_variant_id=?`, fixture.trackID, fixture.variantID).Exec(fixture.ctx); err != nil {
			t.Fatal(err)
		}
		err = restarted.ExecutePublicationDelivery(fixture.ctx, fixture.operationID, installJobID, 2)
		var canceled *river.JobCancelError
		if !errors.As(err, &canceled) || !strings.Contains(err.Error(), "recovery authority changed") {
			t.Fatalf("settlement ignored a changed source selection: %v", err)
		}
		fixture.assertNoCurrent(t)
		if _, err := fixture.db.NewRaw(`UPDATE track_source SET selected=true WHERE track_id=? AND media_variant_id=?`, fixture.trackID, fixture.variantID).Exec(fixture.ctx); err != nil {
			t.Fatal(err)
		}
		// The allocating preparation job is terminal before inline cleanup
		// can take over, even though installation itself is still running.
		if _, err := fixture.db.ExecContext(fixture.ctx,
			`UPDATE river_job SET state='completed',finalized_at=now() WHERE id=?`, fixture.riverJobID); err != nil {
			t.Fatal(err)
		}
		installJobID = fixture.startInstall(t, 3)
		if err := restarted.ExecutePublicationDelivery(fixture.ctx, fixture.operationID, installJobID, 3); err != nil {
			t.Fatalf("recover rename-before-commit install: %v", err)
		}
		if runner.encodeCalls() != encoded {
			t.Fatalf("rename-before-commit recovery re-encoded: calls=%d, want %d", runner.encodeCalls(), encoded)
		}
		if remaining := fixture.readAttempt(t); remaining != nil {
			t.Fatalf("attempt after recovery = %+v, want consumed", remaining)
		}
		fixture.assertCurrent(t, attempt)
		if _, err := os.Stat(fixture.stagingDirectory(t, attempt)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("settled recovery left its authorized private staging behind: %v", err)
		}
		var retained bool
		if err := fixture.db.NewRaw(`SELECT EXISTS (SELECT 1 FROM publication_workspace WHERE id=?)`, attempt.PreparedCandidate.DirectoryName).
			Scan(fixture.ctx, &retained); err != nil || retained {
			t.Fatalf("settled recovery registration retained = %t, %v; want retired", retained, err)
		}
		recovered, err := os.ReadFile(installedPath)
		if err != nil || !bytes.Equal(recovered, candidateBytes) {
			t.Fatalf("recovered installed bytes = %d, %v; want %d", len(recovered), err, len(candidateBytes))
		}
		recoveredInfo, err := os.Stat(installedPath)
		if err != nil || !os.SameFile(installedInfo, recoveredInfo) {
			t.Fatalf("prepared recovery replaced the already-installed file: %v", err)
		}
	})
}

func TestPublicationPreparedCandidatePreservesMovedTargetWithoutPermitPostgreSQL(t *testing.T) {
	t.Parallel()
	runT11FirstPublication(t, func(fixture *t11FirstPublication) {
		runner := &t11TestRunner{delegate: audioDeliveryTestCommands{}}
		executor := fixture.newExecutor(publication.NewCoordinator(), runner, uuid.New())
		fixture.startPreparation(t)
		if err := executor.ExecutePublicationPreparationDelivery(fixture.ctx, fixture.operationID, fixture.riverJobID, 1); err != nil {
			t.Fatal(err)
		}
		encoded := runner.encodeCalls()
		attempt := fixture.readAttempt(t)
		candidate := fixture.candidatePath(t, attempt)
		before, err := os.Stat(candidate)
		if err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(fixture.output, filepath.FromSlash(fixture.target))
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(candidate, target); err != nil {
			t.Fatal(err)
		}
		job := fixture.startInstall(t, 1)
		if err := executor.ExecutePublicationDelivery(fixture.ctx, fixture.operationID, job, 1); !errors.Is(err, persistence.ErrPreparedPublicationInstallPending) {
			t.Fatalf("unpermitted moved target = %v; want unresolved installation", err)
		}
		fixture.assertNoCurrent(t)
		after, err := os.Stat(target)
		if err != nil || !samePublicationCandidateMeasurement(before, after) {
			t.Fatalf("unpermitted target was replaced: %v", err)
		}
		if live := fixture.readAttempt(t); live == nil || live.PreparedCandidate == nil || runner.encodeCalls() != encoded {
			t.Fatal("unpermitted recovery consumed the receipt or re-encoded")
		}
	})
}

func TestPublicationPreparedCandidateMissingStagingStopsRetryPostgreSQL(t *testing.T) {
	t.Parallel()
	for _, missing := range []string{"tree", "directory"} {
		t.Run(missing, func(t *testing.T) {
			runT11FirstPublication(t, func(fixture *t11FirstPublication) {
				executor := fixture.newExecutor(publication.NewCoordinator(), audioDeliveryTestCommands{}, uuid.New())
				fixture.startPreparation(t)
				if err := executor.ExecutePublicationPreparationDelivery(fixture.ctx, fixture.operationID, fixture.riverJobID, 1); err != nil {
					t.Fatal(err)
				}
				staging := fixture.stagingDirectory(t, fixture.readAttempt(t))
				if missing == "tree" {
					staging = filepath.Dir(staging)
				}
				if err := os.RemoveAll(staging); err != nil {
					t.Fatal(err)
				}
				installJobID := fixture.startInstall(t, 1)
				err := executor.ExecutePublicationDelivery(fixture.ctx, fixture.operationID, installJobID, 1)
				var canceled *river.JobCancelError
				if !errors.As(err, &canceled) || !strings.Contains(err.Error(), "staging "+missing+" is missing") {
					t.Fatalf("missing staging %s = %v; want terminal staging diagnostic", missing, err)
				}
				fixture.assertNoCurrent(t)
			})
		})
	}
}

func TestPublicationPreparedCandidateRejectsForeignTargetAndTamperPostgreSQL(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name                string
		afterRename         bool
		changeSize          bool
		changeBytesNotStamp bool
	}{
		{name: "exact-byte foreign destination"},
		{name: "exact-byte destination with changed mtime after rename", afterRename: true},
		{name: "different bytes with matching stamp after rename", afterRename: true, changeBytesNotStamp: true},
		{name: "different size with matching mtime after rename", afterRename: true, changeSize: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			runT11FirstPublication(t, func(fixture *t11FirstPublication) {
				runner := &t11TestRunner{delegate: audioDeliveryTestCommands{}}
				executor := fixture.newExecutor(publication.NewCoordinator(), runner, uuid.New())
				fixture.startPreparation(t)
				if err := executor.ExecutePublicationPreparationDelivery(fixture.ctx, fixture.operationID, fixture.riverJobID, 1); err != nil {
					t.Fatalf("prepare first publication candidate: %v", err)
				}
				encoded := runner.encodeCalls()
				attempt := fixture.readAttempt(t)
				candidateBytes, err := os.ReadFile(fixture.candidatePath(t, attempt))
				if err != nil {
					t.Fatalf("read prepared candidate: %v", err)
				}
				targetPath := filepath.Join(fixture.output, filepath.FromSlash(fixture.target))
				if err := os.MkdirAll(filepath.Dir(targetPath), 0o700); err != nil {
					t.Fatalf("create foreign target parent: %v", err)
				}
				candidatePath := fixture.candidatePath(t, attempt)
				original, err := os.Stat(candidatePath)
				if err != nil {
					t.Fatal(err)
				}
				if test.afterRename {
					if err := os.Rename(candidatePath, targetPath); err != nil {
						t.Fatal(err)
					}
					if err := os.Remove(targetPath); err != nil {
						t.Fatal(err)
					}
				}
				if test.changeBytesNotStamp {
					candidateBytes[0] ^= 0xff
				}
				if test.changeSize {
					candidateBytes = append(candidateBytes, 0)
				}
				if err := os.WriteFile(targetPath, candidateBytes, 0o600); err != nil {
					t.Fatalf("write foreign target: %v", err)
				}
				mtime := original.ModTime()
				if test.afterRename && !test.changeBytesNotStamp && !test.changeSize {
					mtime = mtime.Add(2 * time.Second)
				}
				if err := os.Chtimes(targetPath, mtime, mtime); err != nil {
					t.Fatalf("stamp foreign target: %v", err)
				}
				before, err := os.Stat(targetPath)
				if err != nil {
					t.Fatalf("inspect foreign target: %v", err)
				}
				if test.changeBytesNotStamp && !fileversion.Same(
					original.Size(),
					original.ModTime(),
					before.Size(),
					before.ModTime(),
				) {
					t.Fatal("tampered target fixture does not match the recorded file version")
				}
				installJobID := fixture.startInstall(t, 1)
				err = executor.ExecutePublicationDelivery(fixture.ctx, fixture.operationID, installJobID, 1)
				if err == nil {
					t.Fatal("install replaced a foreign target")
				}
				if !test.afterRename {
					if !errors.Is(err, os.ErrExist) || filedecision.KindOf(err) != filedecision.RefusedBeforeMutation ||
						errors.Is(err, persistence.ErrPreparedPublicationInstallPending) {
						t.Fatalf("no-replace collision should be a settled refusal: %v", err)
					}
					var pending bool
					if err := fixture.db.NewRaw(`SELECT EXISTS (
						SELECT 1 FROM publication_prepared_install_permit WHERE operation_id=?)`, fixture.operationID).
						Scan(fixture.ctx, &pending); err != nil || pending {
						t.Fatalf("no-replace collision retained a permit: %v, %v", pending, err)
					}
					stagedBytes, err := os.ReadFile(candidatePath)
					if err != nil || !bytes.Equal(stagedBytes, candidateBytes) {
						t.Fatalf("no-replace collision changed the staged candidate: %v", err)
					}
				}
				after, statErr := os.Stat(targetPath)
				if statErr != nil || !samePublicationCandidateMeasurement(before, after) {
					t.Fatalf("foreign target changed after rejected install: %v", statErr)
				}
				actual, readErr := os.ReadFile(targetPath)
				if readErr != nil || !bytes.Equal(actual, candidateBytes) {
					t.Fatalf("foreign target bytes changed: %v", readErr)
				}
				fixture.assertNoCurrent(t)
				if runner.encodeCalls() != encoded {
					t.Fatalf("foreign-target rejection re-encoded: calls=%d, want %d", runner.encodeCalls(), encoded)
				}
				if attempt = fixture.readAttempt(t); attempt == nil || attempt.PreparedCandidate == nil {
					t.Fatal("foreign-target rejection consumed the durable candidate receipt")
				}
			})
		})
	}

	for _, field := range []string{"size", "mtime"} {
		t.Run("changed candidate "+field, func(t *testing.T) {
			runT11FirstPublication(t, func(fixture *t11FirstPublication) {
				runner := &t11TestRunner{delegate: audioDeliveryTestCommands{}}
				executor := fixture.newExecutor(publication.NewCoordinator(), runner, uuid.New())
				fixture.startPreparation(t)
				if err := executor.ExecutePublicationPreparationDelivery(fixture.ctx, fixture.operationID, fixture.riverJobID, 1); err != nil {
					t.Fatalf("prepare first publication candidate: %v", err)
				}
				encoded := runner.encodeCalls()
				attempt := fixture.readAttempt(t)
				candidatePath := fixture.candidatePath(t, attempt)
				original, err := os.Stat(candidatePath)
				if err != nil {
					t.Fatal(err)
				}
				mtime := original.ModTime()
				if field == "size" {
					if err := os.Truncate(candidatePath, original.Size()+1); err != nil {
						t.Fatal(err)
					}
				} else {
					mtime = mtime.Add(2 * time.Second)
				}
				if err := os.Chtimes(candidatePath, mtime, mtime); err != nil {
					t.Fatal(err)
				}
				installJobID := fixture.startInstall(t, 1)
				err = executor.ExecutePublicationDelivery(fixture.ctx, fixture.operationID, installJobID, 1)
				if err == nil || !strings.Contains(err.Error(), "does not match the prepared file") {
					t.Fatalf("tampered candidate install error = %v, want prepared-file mismatch", err)
				}
				if _, statErr := os.Stat(filepath.Join(fixture.output, filepath.FromSlash(fixture.target))); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("tampered candidate installed a target: %v", statErr)
				}
				fixture.assertNoCurrent(t)
				if runner.encodeCalls() != encoded {
					t.Fatalf("tamper rejection re-encoded: calls=%d, want %d", runner.encodeCalls(), encoded)
				}
				if attempt = fixture.readAttempt(t); attempt == nil || attempt.PreparedCandidate == nil {
					t.Fatal("tamper rejection consumed the durable candidate receipt")
				}
			})
		})
	}
}

// Delay only the callback, not the native work. Losing River must not prove
// quiescence. Delivering this exact callback must not remove the permit.
type delayedPublicationReturn struct {
	*persistence.SetupManagerRepository
	guard persistence.PublicationDeliveryGuard
}

func (r *delayedPublicationReturn) MarkPublicationDeliveryReturned(_ context.Context, guard persistence.PublicationDeliveryGuard) error {
	r.guard = guard
	return nil
}

func TestRetryFirstPublicationRestoresMissingInstallerAfterRename(t *testing.T) {
	t.Parallel()
	runT11FirstPublication(t, func(fixture *t11FirstPublication) {
		runner := &t11TestRunner{delegate: audioDeliveryTestCommands{}}
		executor := fixture.newExecutor(publication.NewCoordinator(), runner, uuid.New())
		fixture.startPreparation(t)
		if err := executor.ExecutePublicationPreparationDelivery(fixture.ctx, fixture.operationID, fixture.riverJobID, 1); err != nil {
			t.Fatal(err)
		}
		attempt := fixture.readAttempt(t)
		oldJob := fixture.startInstall(t, 1)
		if _, err := fixture.db.ExecContext(fixture.ctx, `
			CREATE FUNCTION reject_lost_installer_settlement() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN RAISE EXCEPTION 'injected lost installer settlement failure'; END $$;
			CREATE TRIGGER reject_lost_installer_settlement BEFORE INSERT ON track_publication
			FOR EACH ROW EXECUTE FUNCTION reject_lost_installer_settlement()
		`); err != nil {
			t.Fatal(err)
		}
		delayed := &delayedPublicationReturn{SetupManagerRepository: fixture.manager}
		installer := *executor.PublicationExecutor
		installer.repository = delayed
		installErr := installer.ExecutePublicationDelivery(executor.deliveryContext(fixture.ctx, oldJob, 1), fixture.operationID, oldJob, 1)
		if installErr == nil || !strings.Contains(installErr.Error(), "injected lost installer settlement failure") {
			t.Fatalf("interrupted install = %v, want an admitted rename followed by failed settlement", installErr)
		}
		if _, err := fixture.db.ExecContext(fixture.ctx, `
			DROP TRIGGER reject_lost_installer_settlement ON track_publication;
			DROP FUNCTION reject_lost_installer_settlement()
		`); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(fixture.output, filepath.FromSlash(fixture.target))
		if _, err := os.Stat(target); err != nil {
			t.Fatalf("admitted rename did not leave the target: %v", err)
		}
		if _, err := fixture.db.ExecContext(fixture.ctx, `DELETE FROM river_job WHERE id=?`, oldJob); err != nil {
			t.Fatal(err)
		}
		changed, err := fixture.manager.FailTerminalPublication(fixture.ctx, persistence.TerminalPublicationCandidate{
			OperationID: fixture.operationID, ApplicationAttempt: 1, RiverJobID: oldJob, RiverState: "missing",
		})
		if err != nil || !changed {
			t.Fatalf("record lost delivery: changed=%v, %v", changed, err)
		}
		client, err := river.NewClient(riverdatabasesql.New(fixture.db.DB), &river.Config{})
		if err != nil {
			t.Fatal(err)
		}
		if retried, err := fixture.manager.RetryPublicationOperationAndEnqueue(fixture.ctx, fixture.operationID, client); retried != nil ||
			!errors.Is(err, persistence.ErrPreparedPublicationInstallPending) {
			t.Fatalf("missing installer is not writer quiescence: %+v, %v", retried, err)
		}
		if err := fixture.manager.MarkPublicationDeliveryReturned(fixture.ctx, delayed.guard); err != nil {
			t.Fatal(err)
		}
		retried, err := fixture.manager.RetryPublicationOperationAndEnqueue(fixture.ctx, fixture.operationID, client)
		if err != nil || retried == nil || retried.RiverJobID == nil || *retried.RiverJobID == oldJob {
			t.Fatalf("retry missing installer: %+v, %v", retried, err)
		}
		job := fixture.startInstall(t, 1)
		if err := executor.ExecutePublicationDelivery(fixture.ctx, fixture.operationID, job, 1); err != nil {
			t.Fatalf("settle durable receipt from replacement installer: %v", err)
		}
		fixture.assertCurrent(t, attempt)
		if runner.encodeCalls() != 1 {
			t.Fatalf("recovery reran encoding %d times", runner.encodeCalls())
		}
	})
}

func TestRecoverFirstPublicationRestoresQueuedPreparation(t *testing.T) {
	t.Parallel()
	runT11FirstPublication(t, func(fixture *t11FirstPublication) {
		oldJob := fixture.riverJobID
		if _, err := fixture.db.ExecContext(fixture.ctx, `DELETE FROM river_job WHERE id=?`, oldJob); err != nil {
			t.Fatal(err)
		}
		client, err := river.NewClient(riverdatabasesql.New(fixture.db.DB), &river.Config{})
		if err != nil {
			t.Fatal(err)
		}
		if err := fixture.manager.RecoverMissingPublicationDeliveries(fixture.ctx, 0, client); err != nil {
			t.Fatal(err)
		}
		fixture.reload(t)
		if fixture.riverJobID == oldJob {
			t.Fatal("catch-up did not replace the missing delivery")
		}
		runner := &t11TestRunner{delegate: audioDeliveryTestCommands{}}
		executor := fixture.newExecutor(publication.NewCoordinator(), runner, uuid.New())
		fixture.startPreparation(t)
		if err := executor.ExecutePublicationPreparationDelivery(fixture.ctx, fixture.operationID, fixture.riverJobID, 1); err != nil {
			t.Fatal(err)
		}
		if attempt := fixture.readAttempt(t); attempt == nil || attempt.PreparedCandidate == nil {
			t.Fatalf("replacement job did not prepare a candidate: %+v", attempt)
		}
	})
}

func TestPublicationPreparationCancelReclaimsOnlyAfterWriterReturnsPostgreSQL(t *testing.T) {
	t.Parallel()
	runT11FirstPublication(t, func(fixture *t11FirstPublication) {
		// Stop before the encoder writes anything. Cancellation must not race
		// with creation of a partial file for which we have no ownership proof.
		runner := &t11TestRunner{delegate: audioDeliveryTestCommands{}, started: make(chan struct{}, 1), release: make(chan struct{})}
		executor := fixture.newExecutor(publication.NewCoordinator(), runner, uuid.New())
		stamp := fixture.startStampedRiverJob(t, fixture.riverJobID, 1, publication.PreparationQueue)
		ctx, cancel := context.WithCancel(deliverydiagnostic.WithExecutionStamp(fixture.ctx, stamp))
		defer cancel()
		done := make(chan error, 1)
		go func() {
			done <- executor.ExecutePublicationPreparationDelivery(ctx, fixture.operationID, fixture.riverJobID, 1)
		}()
		select {
		case <-runner.started:
		case <-time.After(30 * time.Second):
			t.Fatal("preparation did not reach the command stage")
		}
		stagingRoot := filepath.Join(fixture.output, publicationStagingTechnicalDir, publicationStagingDir)
		entries, err := os.ReadDir(stagingRoot)
		if err != nil {
			t.Fatalf("read staging root during preparation: %v", err)
		}
		var workDirs []string
		for _, entry := range entries {
			if entry.IsDir() {
				workDirs = append(workDirs, entry.Name())
			}
		}
		if len(workDirs) != 1 {
			t.Fatalf("staging work directories during preparation = %v, want one", workDirs)
		}
		orphan := filepath.Join(stagingRoot, workDirs[0])
		// The writer lease must keep a live subprocess's directory out of sweep.
		if err := executor.SweepPublicationStaging(fixture.ctx); err != nil {
			t.Fatalf("sweep while preparation is writing: %v", err)
		}
		if _, err := os.Stat(orphan); err != nil {
			t.Fatalf("sweep removed a leased staging directory: %v", err)
		}
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled preparation error = %v, want context.Canceled", err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("canceled preparation did not return")
		}
		attempt := fixture.readAttempt(t)
		if attempt == nil || attempt.PreparedCandidate != nil {
			t.Fatalf("attempt after canceled preparation = %+v, want no candidate receipt", attempt)
		}
		operation, err := fixture.manager.GetOperation(fixture.ctx, fixture.operationID)
		if err != nil || operation == nil || operation.RiverJobID == nil || *operation.RiverJobID != fixture.riverJobID {
			t.Fatalf("operation after canceled preparation = %+v, %v; want original preparation job", operation, err)
		}
		if _, err := os.Stat(orphan); !os.IsNotExist(err) {
			t.Fatalf("quiescent preparation retained its private reserve: %v", err)
		}
		if err := executor.SweepPublicationStaging(fixture.ctx); err != nil {
			t.Fatalf("sweep canceled orphan: %v", err)
		}
		var retained bool
		if err := fixture.db.NewRaw(`SELECT EXISTS(SELECT 1 FROM publication_workspace WHERE id=?)`, workDirs[0]).Scan(fixture.ctx, &retained); err != nil || retained {
			t.Fatalf("canceled workspace registration retained=%v, err=%v", retained, err)
		}
		if _, err := fixture.db.ExecContext(fixture.ctx, `UPDATE river_job SET state='cancelled',finalized_at=now() WHERE id=?`, fixture.riverJobID); err != nil {
			t.Fatal(err)
		}
		failed, err := fixture.manager.FailTerminalPublication(fixture.ctx, persistence.TerminalPublicationCandidate{
			OperationID: fixture.operationID, ApplicationAttempt: 1, RiverJobID: fixture.riverJobID, RiverState: "cancelled",
		})
		if err != nil || !failed {
			t.Fatalf("settle canceled preparation = %v, %v", failed, err)
		}
		client, err := river.NewClient(riverdatabasesql.New(fixture.db.DB), &river.Config{})
		if err != nil {
			t.Fatalf("create River retry client: %v", err)
		}
		retried, err := fixture.manager.RetryPublicationOperationAndEnqueue(fixture.ctx, fixture.operationID, client)
		if err != nil || retried == nil || retried.ID != fixture.operationID || retried.Attempt != 2 ||
			retried.RiverJobID == nil || *retried.RiverJobID != fixture.riverJobID {
			t.Fatalf("retry canceled preparation = %+v, %v", retried, err)
		}
		fixture.prepareAssets(t)
		fixture.startRiverJob(t, fixture.riverJobID, 2, publication.PreparationQueue)
		retryRunner := &t11TestRunner{delegate: audioDeliveryTestCommands{}}
		retryExecutor := fixture.newExecutor(publication.NewCoordinator(), retryRunner, uuid.New())
		if err := retryExecutor.ExecutePublicationPreparationDelivery(fixture.ctx, fixture.operationID, fixture.riverJobID, 2); err != nil {
			t.Fatal(err)
		}
		retryAttempt := fixture.readAttempt(t)
		installJobID := fixture.startInstall(t, 1)
		if err := retryExecutor.ExecutePublicationDelivery(fixture.ctx, fixture.operationID, installJobID, 1); err != nil {
			t.Fatal(err)
		}
		fixture.assertCurrent(t, retryAttempt)
		if retryRunner.encodeCalls() != 1 {
			t.Fatalf("retry encoded %d times, want one", retryRunner.encodeCalls())
		}
	})
}

func TestPublicationPreparedCandidateRejectsChangedSourceAuthorityPostgreSQL(t *testing.T) {
	t.Parallel()
	runT11FirstPublication(t, func(fixture *t11FirstPublication) {
		runner := &t11TestRunner{delegate: audioDeliveryTestCommands{}}
		executor := fixture.newExecutor(publication.NewCoordinator(), runner, uuid.New())
		fixture.startPreparation(t)
		if err := executor.ExecutePublicationPreparationDelivery(fixture.ctx, fixture.operationID, fixture.riverJobID, 1); err != nil {
			t.Fatalf("prepare first publication candidate: %v", err)
		}
		encoded := runner.encodeCalls()
		if _, err := fixture.db.ExecContext(fixture.ctx, `UPDATE track_source SET selected=false WHERE track_id=? AND media_variant_id=?`, fixture.trackID, fixture.variantID); err != nil {
			t.Fatalf("change source authority after preparation: %v", err)
		}
		installJobID := fixture.startInstall(t, 1)
		err := executor.ExecutePublicationDelivery(fixture.ctx, fixture.operationID, installJobID, 1)
		if err == nil {
			t.Fatal("install accepted a candidate whose source authority changed")
		}
		if _, statErr := os.Stat(filepath.Join(fixture.output, filepath.FromSlash(fixture.target))); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("changed source authority installed a target: %v", statErr)
		}
		fixture.assertNoCurrent(t)
		if runner.encodeCalls() != encoded {
			t.Fatalf("changed authority re-encoded: calls=%d, want %d", runner.encodeCalls(), encoded)
		}
		if current := fixture.readAttempt(t); current == nil || current.PreparedCandidate == nil {
			t.Fatal("changed authority consumed the durable candidate receipt")
		}
	})
}
