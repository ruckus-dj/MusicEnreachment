//go:build integration

package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

type rollbackCandidateRepository struct {
	*persistence.SetupManagerRepository
	candidate       *persistence.PublicationPreparedCandidate
	postCommitError error
	beforeCommit    func(persistence.PublicationPreparedCandidate)
}

type interruptedAbortRepository struct {
	*rollbackCandidateRepository
}

func (repo interruptedAbortRepository) WithPublicationWorkspaceCleanup(ctx context.Context, workspace persistence.PublicationWorkspace,
	clean func(context.Context, persistence.PublicationWorkspaceCleanupRow, persistence.PublicationWorkspaceCleanupJournal) error,
) (bool, error) {
	return repo.SetupManagerRepository.WithPublicationWorkspaceCleanup(ctx, workspace,
		func(ctx context.Context, row persistence.PublicationWorkspaceCleanupRow, journal persistence.PublicationWorkspaceCleanupJournal) error {
			return clean(ctx, row, interruptedAbortJournal{journal})
		})
}

type interruptedAbortJournal struct {
	persistence.PublicationWorkspaceCleanupJournal
}

func (journal interruptedAbortJournal) Advance(ctx context.Context, from, to persistence.PublicationWorkspaceCleanupPhase) error {
	if from == persistence.PublicationWorkspaceCleanupPhasePayloadUnlink {
		return errors.New("stop after payload unlink")
	}
	return journal.PublicationWorkspaceCleanupJournal.Advance(ctx, from, to)
}

func TestPreparedCandidateAbortResumesWithLiveRiverJob(t *testing.T) {
	t.Parallel()
	runT11FirstPublication(t, func(f *t11FirstPublication) {
		repo := interruptedAbortRepository{&rollbackCandidateRepository{SetupManagerRepository: f.manager}}
		executor := f.newExecutor(publication.NewCoordinator(), audioDeliveryTestCommands{}, uuid.New())
		executor.candidateJobs, executor.repository = rejectedInstaller{}, repo
		f.startPreparation(t)
		err := executor.ExecutePublicationPreparationDelivery(f.ctx, f.operationID, f.riverJobID, 1)
		if !errors.Is(err, persistence.ErrPreparedHandoffNotCommitted) || repo.candidate == nil {
			t.Fatalf("handoff: %v", err)
		}
		dir := filepath.Join(f.output, publicationStagingTechnicalDir, publicationStagingDir, repo.candidate.DirectoryName)
		if _, err := os.Stat(filepath.Join(dir, repo.candidate.FileName)); !os.IsNotExist(err) {
			t.Fatalf("payload still present: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, publicationStagingWriterLock)); err != nil {
			t.Fatalf("marker not retained for restart: %v", err)
		}
		var phase string
		if err := f.db.NewRaw(`SELECT cleanup_phase FROM publication_workspace w JOIN river_job j ON j.id=w.river_job_id
			WHERE w.id=? AND j.state='running'`, repo.candidate.DirectoryName).Scan(f.ctx, &phase); err != nil || phase != "payload_unlink" {
			t.Fatalf("journal before restart: %q, %v", phase, err)
		}
		sweeper := NewPublicationWorkspaceSweeper(persistence.NewSetupManagerRepository(f.db), nil)
		if err := sweeper.Sweep(f.ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("aborted directory after restart: %v", err)
		}
		var retained bool
		if err := f.db.NewRaw(`SELECT EXISTS(SELECT 1 FROM publication_workspace WHERE id=?)`, repo.candidate.DirectoryName).Scan(f.ctx, &retained); err != nil || retained {
			t.Fatalf("registration after restart: %v, %v", retained, err)
		}
	})
}

func TestPreparedCandidateAbortPreservesForeignContents(t *testing.T) {
	t.Parallel()
	runT11FirstPublication(t, func(f *t11FirstPublication) {
		repo := &rollbackCandidateRepository{SetupManagerRepository: f.manager}
		executor := f.newExecutor(publication.NewCoordinator(), audioDeliveryTestCommands{}, uuid.New())
		executor.candidateJobs, executor.repository = rejectedInstaller{}, repo
		var foreign string
		repo.beforeCommit = func(candidate persistence.PublicationPreparedCandidate) {
			foreign = filepath.Join(f.output, publicationStagingTechnicalDir, publicationStagingDir, candidate.DirectoryName, "foreign")
			if err := os.WriteFile(foreign, []byte("unowned"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		f.startPreparation(t)
		err := executor.ExecutePublicationPreparationDelivery(f.ctx, f.operationID, f.riverJobID, 1)
		if !errors.Is(err, persistence.ErrPreparedHandoffNotCommitted) {
			t.Fatalf("handoff: %v", err)
		}
		if contents, err := os.ReadFile(foreign); err != nil || string(contents) != "unowned" {
			t.Fatalf("foreign file changed: %q, %v", contents, err)
		}
		for _, name := range []string{publicationStagingWriterLock, repo.candidate.FileName} {
			if _, err := os.Stat(filepath.Join(filepath.Dir(foreign), name)); err != nil {
				t.Fatalf("cleanup touched %q despite foreign contents: %v", name, err)
			}
		}
	})
}

func (repo *rollbackCandidateRepository) CommitPublicationPreparedCandidate(ctx context.Context, client persistence.RiverInserter, guard persistence.PublicationDeliveryGuard, candidate persistence.PublicationPreparedCandidate) (bool, error) {
	repo.candidate = &candidate
	if repo.beforeCommit != nil {
		repo.beforeCommit(candidate)
	}
	committed, err := repo.SetupManagerRepository.CommitPublicationPreparedCandidate(ctx, client, guard, candidate)
	if err == nil && committed && repo.postCommitError != nil {
		return false, repo.postCommitError
	}
	return committed, err
}

// Insert a real installer job before failing the body of the handoff
// transaction. Neither the payload checkpoint nor that job may commit.
type rejectedInstaller struct{}

func (rejectedInstaller) InsertTx(ctx context.Context, tx *sql.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	if _, err := (libraryPublicationTestInserter{}).InsertTx(ctx, tx, args, opts); err != nil {
		return nil, err
	}
	return nil, errors.New("injected definite handoff rollback")
}

type busyRollbackRepository struct {
	*rollbackCandidateRepository
	marker os.FileInfo
}

func (repo *busyRollbackRepository) WithPublicationWorkspaceCleanup(ctx context.Context, workspace persistence.PublicationWorkspace,
	clean func(context.Context, persistence.PublicationWorkspaceCleanupRow, persistence.PublicationWorkspaceCleanupJournal) error,
) (bool, error) {
	// The producer has closed its lease. The path helper can create a marker,
	// so require the original empty file before taking the competing lease.
	path := filepath.Join(workspace.RootPath, workspace.RelativePath, publicationStagingWriterLock)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() != 0 {
		return false, errors.New("expected existing empty writer marker before cleanup")
	}
	lease, acquired, err := tools.TryPublicationStagingLeasePath(path)
	if err != nil || !acquired {
		return false, errors.Join(errors.New("could not acquire competing writer lease"), err)
	}
	invoked, cleanupErr := repo.rollbackCandidateRepository.WithPublicationWorkspaceCleanup(ctx, workspace, clean)
	if err := lease.Close(); err != nil {
		return false, errors.Join(cleanupErr, err)
	}
	repo.marker = info
	return invoked, cleanupErr
}

func (repo *busyRollbackRepository) assertDeferredRollback(t *testing.T, f *t11FirstPublication, dir string, deliveryErr error) {
	t.Helper()
	var cleanup publicationWorkspaceCleanupError
	if repo.marker == nil || !errors.As(deliveryErr, &cleanup) || cleanup.reason != "busy" {
		t.Fatalf("expected busy cleanup with competing writer: %v", deliveryErr)
	}
	var pending int
	err := f.db.NewRaw(`SELECT count(*) FROM publication_workspace w JOIN river_job j ON j.id=w.river_job_id
		WHERE w.id=? AND w.prepared_aborted AND w.cleanup_phase='pending' AND w.payload_file_name=?
		AND j.id=? AND j.state='running'`, repo.candidate.DirectoryName, repo.candidate.FileName, f.riverJobID).Scan(f.ctx, &pending)
	if err != nil || pending != 1 {
		t.Fatalf("pending aborted workspaces with live job = %d, want 1, error %v", pending, err)
	}
	marker, err := os.Lstat(filepath.Join(dir, publicationStagingWriterLock))
	if err != nil || !os.SameFile(repo.marker, marker) || marker.Size() != 0 {
		t.Fatalf("writer marker changed during busy cleanup: %v", err)
	}
	payload, err := os.ReadFile(filepath.Join(dir, repo.candidate.FileName))
	sum := sha256.Sum256(payload)
	if err != nil || hex.EncodeToString(sum[:]) != repo.candidate.Result.InstalledOwnership.Identity.SHA256 {
		t.Fatalf("prepared payload missing or changed during busy cleanup: %v", err)
	}
}

func TestPreparedCandidateDefiniteRollbackReleasesExactWorkspace(t *testing.T) {
	// A concurrent fork can retain the writer until exec after our Close.
	runT11FirstPublication(t, func(fixture *t11FirstPublication) {
		ctx := fixture.ctx
		source, err := os.ReadFile(fixture.sourceFile)
		if err != nil {
			t.Fatal(err)
		}
		executor := fixture.newExecutor(publication.NewCoordinator(), audioDeliveryTestCommands{}, uuid.New())
		repo := &rollbackCandidateRepository{SetupManagerRepository: fixture.manager}
		executor.repository = repo
		executor.candidateJobs = rejectedInstaller{}
		// Eleven real renders exceed the ten nominal 3 GiB reservations which
		// fit under the 32 GiB staging limit if rollback leaves marker-only dirs.
		// The same River job stays nonterminal for every attempt.
		const deferredAttempt = 12
		busy := &busyRollbackRepository{rollbackCandidateRepository: repo}
		for n := 1; n <= deferredAttempt; n++ {
			if n == deferredAttempt {
				executor.repository = busy
			}
			fixture.startRiverJob(t, fixture.riverJobID, n, publication.PreparationQueue)
			repo.candidate = nil
			deliveryErr := executor.ExecutePublicationPreparationDelivery(ctx, fixture.operationID, fixture.riverJobID, n)
			if !errors.Is(deliveryErr, persistence.ErrPreparedHandoffNotCommitted) || !strings.Contains(deliveryErr.Error(), "injected definite handoff rollback") {
				t.Fatalf("attempt %d preparation error = %v, want injected transaction rollback after render", n, deliveryErr)
			}
			if repo.candidate == nil {
				t.Fatalf("attempt %d handoff was not reached after rendering", n)
			}
			candidate := repo.candidate
			attempt := fixture.readAttempt(t)
			if attempt == nil || attempt.PreparedCandidate != nil {
				t.Fatalf("attempt %d rolled-back candidate unexpectedly durable: %+v", n, attempt)
			}
			fixture.assertNoCurrent(t)
			dir := filepath.Join(fixture.output, publicationStagingTechnicalDir, publicationStagingDir, candidate.DirectoryName)
			if n == deferredAttempt {
				executor.repository = repo
				busy.assertDeferredRollback(t, fixture, dir, deliveryErr)
				if err := NewPublicationWorkspaceSweeper(fixture.manager, nil).Sweep(ctx); err != nil {
					t.Fatal(err)
				}
			}
			var payloads int
			sqlErr := fixture.db.NewRaw(`SELECT count(*) FROM publication_workspace WHERE id=? AND payload_file_name IS NOT NULL`, candidate.DirectoryName).Scan(ctx, &payloads)
			if sqlErr != nil || payloads != 0 {
				var aborted bool
				var phase string
				stateErr := fixture.db.NewRaw(`SELECT prepared_aborted, cleanup_phase FROM publication_workspace WHERE id=?`,
					candidate.DirectoryName).Scan(ctx, &aborted, &phase)
				status := func(path string) string {
					_, statErr := os.Lstat(path)
					if os.IsNotExist(statErr) {
						return "absent"
					}
					if statErr != nil {
						return "unknown"
					}
					return "present"
				}
				t.Fatalf("attempt %d durable workspace payloads = %d, SQL error %v, prepared_aborted=%t cleanup_phase=%q state error %v directory=%s marker=%s payload=%s delivery=%v",
					n, payloads, sqlErr, aborted, phase, stateErr, status(dir), status(filepath.Join(dir, publicationStagingWriterLock)),
					status(filepath.Join(dir, candidate.FileName)), deliveryErr)
			}
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Errorf("attempt %d definitely rolled-back workspace remains at %s: %v", n, dir, err)
			}
			var rows int
			if err := fixture.db.NewRaw(`SELECT count(*) FROM publication_workspace WHERE id=?`, candidate.DirectoryName).Scan(ctx, &rows); err != nil || rows != 0 {
				t.Errorf("attempt %d rolled-back workspace registrations = %d, error %v", n, rows, err)
			}
		}
		after, err := os.ReadFile(fixture.sourceFile)
		if err != nil || !bytes.Equal(source, after) {
			t.Errorf("original source changed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(fixture.output, filepath.FromSlash(fixture.target))); !os.IsNotExist(err) {
			t.Errorf("output appeared after rollback: %v", err)
		}
		executor.candidateJobs = libraryPublicationTestInserter{}
		fixture.startRiverJob(t, fixture.riverJobID, deferredAttempt+1, publication.PreparationQueue)
		if err := executor.ExecutePublicationPreparationDelivery(ctx, fixture.operationID, fixture.riverJobID, deferredAttempt+1); err != nil {
			t.Fatalf("retry preparation after rollback: %v", err)
		}
		attempt := fixture.readAttempt(t)
		if attempt == nil || attempt.PreparedCandidate == nil {
			t.Fatal("retry did not hand off a candidate")
		}
		job := fixture.startInstall(t, 1)
		if err := executor.ExecutePublicationDelivery(ctx, fixture.operationID, job, 1); err != nil {
			t.Fatalf("install after twelve rollbacks: %v", err)
		}
		fixture.assertCurrent(t, attempt)
	})
}

func TestPreparedCandidateAmbiguousHandoffRetainsDurableWorkspace(t *testing.T) {
	t.Parallel()
	runT11FirstPublication(t, func(fixture *t11FirstPublication) {
		executor := fixture.newExecutor(publication.NewCoordinator(), audioDeliveryTestCommands{}, uuid.New())
		repo := &rollbackCandidateRepository{
			SetupManagerRepository: fixture.manager,
			postCommitError:        context.DeadlineExceeded,
		}
		executor.repository = repo
		fixture.startPreparation(t)
		err := executor.ExecutePublicationPreparationDelivery(fixture.ctx, fixture.operationID, fixture.riverJobID, 1)
		if err == nil {
			t.Fatal("expected ambiguous handoff error")
		}
		attempt := fixture.readAttempt(t)
		if attempt == nil || attempt.PreparedCandidate == nil || repo.candidate == nil ||
			attempt.PreparedCandidate.DirectoryName != repo.candidate.DirectoryName {
			t.Fatalf("committed receipt lost after ambiguous error: %+v", attempt)
		}
		if _, err := os.Stat(fixture.candidatePath(t, attempt)); err != nil {
			t.Fatalf("ambiguous handoff removed durable candidate: %v", err)
		}
		fixture.assertNoCurrent(t)
		jobID := fixture.startInstall(t, 1)
		executor.repository = fixture.manager
		if err := executor.ExecutePublicationDelivery(fixture.ctx, fixture.operationID, jobID, 1); err != nil {
			t.Fatalf("install candidate after ambiguous handoff: %v", err)
		}
		fixture.assertCurrent(t, attempt)
	})
}
