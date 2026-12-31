//go:build integration

package persistence

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestCleanupAcceptanceAndOutcomesDatabaseGroup(t *testing.T) {
	db := testpostgres.OpenMigratedWithRiver(t)
	t.Run("deleted_missing_redelivery", func(t *testing.T) { runCleanupOutcomeDeletedAndMissingFinalizeArtifactAndRedelivery(t, db) })
	t.Run("callback_error", func(t *testing.T) { runCleanupOutcomeCallbackErrorIsSafeAndCandidateCanBeSelectedAgain(t, db) })
	t.Run("admission_atomic_rollback", func(t *testing.T) { runCleanupAcceptanceAdmissionAndAtomicRollback(t, db) })
}

func admitCleanupOutcomeFixture(t *testing.T) (context.Context, *SetupManagerRepository, uuid.UUID, SourceAnalysisArtifactCleanupFence) {
	t.Helper()
	return admitCleanupOutcomeFixtureWithDatabase(t, testpostgres.OpenMigratedWithRiver(t))
}

func admitCleanupOutcomeFixtureWithDatabase(t *testing.T, db *bun.DB) (context.Context, *SetupManagerRepository, uuid.UUID, SourceAnalysisArtifactCleanupFence) {
	t.Helper()
	ctx := context.Background()
	repo := NewSetupManagerRepository(db)
	id := insertCleanupAcceptanceArtifactAtRoot(t, ctx, db, SourceAnalysisArtifactCleanupEligible, t.TempDir())
	client := &cleanupAcceptanceInserter{jobID: cleanupAcceptanceJobID.Add(1) + 981236}
	op, err := repo.AdmitSourceAnalysisArtifactCleanupWithArgsFactory(ctx, []uuid.UUID{id}, client, func(id uuid.UUID) river.JobArgs {
		return cleanupAcceptanceArgs{OperationID: id}
	}, nil)
	if err != nil {
		t.Fatalf("admit cleanup: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE operation SET state='running',started_at=now() WHERE id=?`, op.ID); err != nil {
		t.Fatalf("start cleanup operation: %v", err)
	}
	return ctx, repo, id, SourceAnalysisArtifactCleanupFence{OperationID: op.ID, OperationAttempt: op.Attempt, JobID: client.jobID}
}

func finishCleanupWithConcurrentSibling(ctx context.Context, repo *SetupManagerRepository, session *OutputAdmissionSession,
	fence SourceAnalysisArtifactCleanupFence, artifact *SourceAnalysisArtifact,
) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	siblingID := uuid.New()
	if _, err := repo.db.ExecContext(ctx, `INSERT INTO source_analysis_artifact
		(id,work_id,relative_output_path,source_size_bytes,source_mtime,owner_operation_id,owner_operation_attempt,owner_job_id,state)
		SELECT ?,work_id,replace(relative_output_path,id::text,?::text),source_size_bytes,source_mtime,
			owner_operation_id,owner_operation_attempt,owner_job_id,state FROM source_analysis_artifact WHERE id=?`,
		siblingID, siblingID, artifact.ID); err != nil {
		return err
	}
	if err := repo.DeleteSucceededBefore(ctx, time.Now().Add(time.Hour)); err != nil {
		return err
	}
	var pid int
	if err := session.conn.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
		return err
	}
	tx, err := repo.db.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	var done chan struct{}
	defer func() {
		_ = tx.Rollback()
		cancel()
		if done != nil {
			<-done
		}
	}()
	var sibling SourceAnalysisArtifact
	if err := tx.QueryRowContext(ctx, `DELETE FROM source_analysis_artifact WHERE id=$1
		RETURNING work_id,owner_operation_id,owner_operation_attempt,owner_job_id`, siblingID).
		Scan(&sibling.WorkID, &sibling.OwnerOperationID, &sibling.OwnerOperationAttempt, &sibling.OwnerJobID); err != nil {
		return err
	}
	if err := deleteOrphanedArtifactExecution(ctx, tx, &sibling); err != nil {
		return err
	}

	// Both statements initially see the other copy. Only a fresh snapshot after
	// waiting for the execution lock can see the sibling's committed deletion.
	var finishErr error
	done = make(chan struct{})
	go func() {
		defer close(done)
		finishErr = finishCleanupArtifact(ctx, session, fence, artifact.ID, SourceAnalysisArtifactCleanupOutcome{Succeeded: true})
	}()
	for {
		select {
		case <-done:
			return errors.Join(errors.New("cleanup finished without waiting for the sibling execution lock"), finishErr)
		default:
		}
		var blocked bool
		if err := tx.QueryRowContext(ctx, "SELECT pg_backend_pid()=ANY(pg_blocking_pids($1))", pid).Scan(&blocked); err != nil {
			return err
		}
		if blocked {
			break
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	<-done
	if finishErr != nil {
		return finishErr
	}
	var settled bool
	if err := session.conn.QueryRowContext(ctx, `SELECT
		NOT EXISTS (SELECT FROM operation WHERE id=$2)
		AND NOT EXISTS (SELECT FROM source_analysis_artifact WHERE work_id=w.id)
		AND NOT EXISTS (SELECT FROM source_analysis_work_execution WHERE work_id=w.id)
		FROM source_analysis_work w WHERE w.id=$1`, artifact.WorkID, artifact.OwnerOperationID).Scan(&settled); err != nil {
		return err
	}
	if !settled {
		return errors.New("concurrent cleanup left creator history, artifact or execution behind")
	}
	return nil
}

func runCleanupOutcomeDeletedAndMissingFinalizeArtifactAndRedelivery(t *testing.T, db *bun.DB) {
	for _, outcomeName := range []string{"deleted", "missing"} {
		t.Run(outcomeName, func(t *testing.T) {
			ctx, repo, artifactID, fence := admitCleanupOutcomeFixtureWithDatabase(t, db)
			var detached uuid.UUID
			if outcomeName == "missing" {
				if err := db.NewRaw(`UPDATE source_analysis_work SET current_location_id=NULL,invalidated_at=now()
					WHERE id=(SELECT work_id FROM source_analysis_artifact WHERE id=?) RETURNING id`, artifactID).Scan(ctx, &detached); err != nil {
					t.Fatal(err)
				}
				if n, err := repo.RetireDetachedSourceAnalysis(ctx, 1); err != nil || n != 0 {
					t.Fatalf("retirement with cleanup pending: n=%d err=%v", n, err)
				}
			}
			calls := 0
			err := repo.RunSourceAnalysisArtifactCleanupDelivery(ctx, fence, func(context.Context, SourceAnalysisArtifact) (SourceAnalysisArtifactCleanupOutcome, error) {
				calls++
				return SourceAnalysisArtifactCleanupOutcome{Succeeded: true}, nil
			})
			if err != nil || calls != 1 {
				t.Fatalf("delivery error/callback calls = %v/%d", err, calls)
			}
			if detached != uuid.Nil {
				if n, err := repo.RetireDetachedSourceAnalysis(ctx, 1); err != nil || n != 1 {
					t.Fatalf("retirement after cleanup: n=%d err=%v", n, err)
				}
				var gone bool
				if err := db.NewRaw(`SELECT NOT EXISTS (SELECT FROM source_analysis_work WHERE id=?)
					AND NOT EXISTS (SELECT FROM source_analysis_work_execution WHERE work_id=?)`,
					detached, detached).Scan(ctx, &gone); err != nil || !gone {
					t.Fatalf("orphan after cleanup: gone=%v err=%v", gone, err)
				}
			}
			var artifacts, succeeded int
			if err := repo.db.NewRaw(`SELECT count(*) FROM source_analysis_artifact WHERE id=?`, artifactID).Scan(ctx, &artifacts); err != nil {
				t.Fatal(err)
			}
			if err := repo.db.NewRaw(`SELECT count(*) FROM source_analysis_artifact_cleanup_item WHERE artifact_id=? AND state='succeeded'`, artifactID).Scan(ctx, &succeeded); err != nil {
				t.Fatal(err)
			}
			if artifacts != 0 || succeeded != 1 {
				t.Fatalf("artifact rows/item successes = %d/%d, want 0/1", artifacts, succeeded)
			}
			if err := repo.RunSourceAnalysisArtifactCleanupDelivery(ctx, fence, func(context.Context, SourceAnalysisArtifact) (SourceAnalysisArtifactCleanupOutcome, error) {
				calls++
				return SourceAnalysisArtifactCleanupOutcome{Succeeded: true}, nil
			}); err == nil {
				t.Fatal("duplicate delivery unexpectedly succeeded")
			}
			if calls != 1 {
				t.Fatalf("duplicate delivery re-executed filesystem callback: %d calls", calls)
			}
		})
	}
}

func runCleanupOutcomeCallbackErrorIsSafeAndCandidateCanBeSelectedAgain(t *testing.T, db *bun.DB) {
	ctx, repo, artifactID, fence := admitCleanupOutcomeFixtureWithDatabase(t, db)
	if err := repo.RunSourceAnalysisArtifactCleanupDelivery(ctx, fence, func(context.Context, SourceAnalysisArtifact) (SourceAnalysisArtifactCleanupOutcome, error) {
		return SourceAnalysisArtifactCleanupOutcome{}, errors.New("sensitive filesystem path")
	}); err != nil {
		t.Fatalf("delivery: %v", err)
	}
	var state, cleanupError, itemState, itemError string
	var cleanupAt time.Time
	if err := repo.db.NewRaw(`SELECT state,cleanup_error,cleanup_at FROM source_analysis_artifact WHERE id=?`, artifactID).Scan(ctx, &state, &cleanupError, &cleanupAt); err != nil {
		t.Fatal(err)
	}
	if err := repo.db.NewRaw(`SELECT state,safe_error FROM source_analysis_artifact_cleanup_item WHERE artifact_id=?`, artifactID).Scan(ctx, &itemState, &itemError); err != nil {
		t.Fatal(err)
	}
	const safe = "The staged analysis artifact could not be cleaned up."
	if state != "cleanup_failed" || cleanupError != safe || cleanupAt.IsZero() || itemState != "failed" || itemError != safe {
		t.Fatalf("artifact/item outcome = %q %q %v / %q %q", state, cleanupError, cleanupAt, itemState, itemError)
	}
	var steps int
	if err := repo.db.NewRaw(`SELECT count(*) FROM source_analysis_step WHERE work_id=(SELECT work_id FROM source_analysis_artifact WHERE id=?)`, artifactID).Scan(ctx, &steps); err != nil {
		t.Fatal(err)
	}
	if steps != 0 {
		t.Fatalf("cleanup mutated analysis steps: %d", steps)
	}
	deleted, err := db.ExecContext(ctx, `DELETE FROM source_location WHERE id=(
		SELECT work.location_id FROM source_analysis_work work
		JOIN source_analysis_artifact artifact ON artifact.work_id=work.id WHERE artifact.id=?)`, artifactID)
	if err != nil {
		t.Fatalf("remove source location: %v", err)
	}
	if rows, err := deleted.RowsAffected(); err != nil || rows != 1 {
		t.Fatalf("removed %d source locations, want 1: %v", rows, err)
	}
	if candidates, err := repo.ListSourceAnalysisArtifactCleanupCandidates(ctx, 10); err != nil || len(candidates) != 1 ||
		candidates[0].ArtifactID != artifactID || candidates[0].State != "cleanup_failed" || candidates[0].SourceRelativePath != "music/song.flac" {
		t.Fatalf("cleanup candidates = %+v, %v; want failed artifact %s with its original path after location removal", candidates, err, artifactID)
	}
}
