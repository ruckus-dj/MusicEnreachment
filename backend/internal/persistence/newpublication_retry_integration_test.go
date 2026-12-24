//go:build integration

package persistence

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/uptrace/bun"
)

func TestPublicationRetryRequiresExactQuiescentWriter(t *testing.T) {
	t.Parallel()
	db := openPublicationExecutionDB(t)
	for _, missing := range []bool{false, true} {
		name := "terminal River row"
		if missing {
			name = "missing River row"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			f := newPublicationExecutionFixtureWithDatabase(t, db, uuid.NewString())
			repo := NewSetupManagerRepository(f.db)
			guard := f.guard
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := f.db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			if outcome, err := repo.ClaimPublicationDelivery(ctx, guard); err != nil || outcome != PublicationDeliveryAcquired {
				t.Fatalf("claim = %q, %v", outcome, err)
			}
			pubSourceProtectionHoldWithFixture(t, f)
			riverState := "discarded"
			exec(`UPDATE river_job SET state='discarded',finalized_at=clock_timestamp(),queue=? WHERE id=?`,
				publication.PreparationQueue, guard.RiverJobID)
			if missing {
				exec(`DELETE FROM river_job WHERE id=?`, guard.RiverJobID)
				riverState = "missing"
			}
			candidate := TerminalPublicationCandidate{
				OperationID: guard.OperationID, ApplicationAttempt: guard.ApplicationAttempt,
				RiverJobID: guard.RiverJobID, RiverState: riverState,
			}
			if changed, err := repo.FailTerminalPublication(ctx, candidate); !changed || err != nil {
				t.Fatalf("terminal = %t, %v", changed, err)
			}
			client := openPublicationRetryRiver(t, ctx, f.db)
			assertDenied := func() {
				t.Helper()
				if got, err := repo.RetryPublicationOperationAndEnqueue(ctx, guard.OperationID, client); got != nil || err == nil {
					t.Fatalf("retry without quiescence = %+v, %v", got, err)
				}
				var claim PublicationExecutionClaim
				if err := f.db.NewSelect().Model(&claim).Where("operation_id=?", guard.OperationID).Scan(ctx); err != nil ||
					!publicationClaimMatches(claim, guard) || claim.State != "executing" {
					t.Fatalf("lost writer's exact claim: %+v, %v", claim, err)
				}
				var hold PublicationSourceHold
				if err := f.db.NewSelect().Model(&hold).Where("operation_id=?", guard.OperationID).Scan(ctx); err != nil ||
					hold.RiverJobID != guard.RiverJobID || hold.ApplicationAttempt != guard.ApplicationAttempt {
					t.Fatalf("lost writer's source hold: %+v, %v", hold, err)
				}
			}
			assertDenied()
			stale := guard
			stale.DeliveryToken += "-stale"
			if err := repo.MarkPublicationDeliveryReturned(ctx, stale); err != nil {
				t.Fatal(err)
			}
			assertDenied()
			if err := repo.MarkPublicationDeliveryReturned(ctx, guard); err != nil {
				t.Fatal(err)
			}
			if !missing {
				got, err := repo.RetryPublicationOperationAndEnqueue(ctx, guard.OperationID, client)
				if err != nil || got == nil || got.State != "queued" || got.Attempt != guard.ApplicationAttempt+1 ||
					got.RiverJobID == nil || *got.RiverJobID != guard.RiverJobID {
					t.Fatalf("quiescent terminal retry = %+v, %v", got, err)
				}
			}
		})
	}
}

func TestPublicationRetryCannotDeleteReplacedQuiescentClaim(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newPublicationExecutionFixture(t)
	repo := NewSetupManagerRepository(f.db)
	if outcome, err := repo.ClaimPublicationDelivery(ctx, f.guard); err != nil || outcome != PublicationDeliveryAcquired {
		t.Fatalf("claim = %q, %v", outcome, err)
	}
	if err := repo.MarkPublicationDeliveryReturned(ctx, f.guard); err != nil {
		t.Fatal(err)
	}
	newToken := f.guard.DeliveryToken + "-replacement"
	err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		claim, err := readPublicationRetryClaim(ctx, tx, f.guard.OperationID)
		if err != nil {
			return err
		}
		if claim.State != "quiescent" || claim.RetrySnapshot == "" {
			return errors.New("fixture did not capture a quiescent claim")
		}
		if _, err := f.db.ExecContext(ctx, `UPDATE publication_execution_claim SET delivery_token=? WHERE operation_id=?`,
			newToken, f.guard.OperationID); err != nil {
			return err
		}
		return claim.delete(ctx, tx)
	})
	if !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("delete replaced claim = %v, want conflict", err)
	}
	var token string
	if err := f.db.NewRaw(`SELECT delivery_token FROM publication_execution_claim WHERE operation_id=?`, f.guard.OperationID).
		Scan(ctx, &token); err != nil || token != newToken {
		t.Fatalf("changed claim was not preserved: %q, %v", token, err)
	}
}

func TestOrdinaryPublicationRetryDoesNotInventQuiescenceOrReplaceChangedEvidence(t *testing.T) {
	t.Parallel()
	t.Run("missing River row", func(t *testing.T) {
		t.Parallel()
		testOrdinaryPublicationRetryQuiescence(t, true)
	})
	t.Run("retained terminal job", func(t *testing.T) {
		t.Parallel()
		testOrdinaryPublicationRetryQuiescence(t, false)
	})
}

func testOrdinaryPublicationRetryQuiescence(t *testing.T, missing bool) {
	t.Helper()
	ctx := t.Context()
	f, repo, input, observation := prepareManualLyricsCommitFixture(t)
	guard := f.guard
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := f.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	root := t.TempDir()
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('output_directory',?)`, root)
	receipt := ordinaryPublicationInstallFixture(input, observation, root)
	workspace, err := repo.RegisterPublicationWorkspace(ctx, guard, PublicationWorkspaceOrdinary, root)
	if err != nil {
		t.Fatal(err)
	}
	receipt.StagingName = workspace.ID.String()
	if err := repo.ConfirmPublicationWorkspaceDirectory(ctx, guard, PublicationWorkspaceOrdinary, workspace); err != nil {
		t.Fatal(err)
	}
	admitted, err := repo.BeginOrdinaryPublicationInstall(ctx, guard, input, receipt)
	if err != nil {
		t.Fatal(err)
	}
	riverState := "discarded"
	wantJobs := 1
	if missing {
		exec(`DELETE FROM river_job WHERE id=?`, guard.RiverJobID)
		riverState, wantJobs = "missing", 0
	} else {
		exec(`UPDATE river_job SET state='discarded',finalized_at=now(),queue=? WHERE id=?`, publication.Queue, guard.RiverJobID)
	}
	candidate := TerminalPublicationCandidate{
		OperationID: guard.OperationID, ApplicationAttempt: guard.ApplicationAttempt,
		RiverJobID: guard.RiverJobID, RiverState: riverState,
	}
	if changed, err := repo.FailTerminalPublication(ctx, candidate); !changed || err != nil {
		t.Fatalf("terminal = %t, %v", changed, err)
	}
	client := openPublicationRetryRiver(t, ctx, f.db)
	assertDenied := func(state string) {
		t.Helper()
		if got, err := repo.RetryPublicationOperationAndEnqueue(ctx, guard.OperationID, client); got != nil || !errors.Is(err, ErrOrdinaryPublicationInstallPending) {
			t.Fatalf("retry with unproved writer or changed evidence = %+v, %v", got, err)
		}
		var claim PublicationExecutionClaim
		if err := f.db.NewSelect().Model(&claim).Where("operation_id=?", guard.OperationID).Scan(ctx); err != nil ||
			!publicationClaimMatches(claim, guard) || claim.State != state {
			t.Fatalf("changed original claim: %+v, %v", claim, err)
		}
		op, err := repo.GetOperation(ctx, guard.OperationID)
		if err != nil || op.State != "failed" || op.Attempt != guard.ApplicationAttempt || op.RiverJobID == nil || *op.RiverJobID != guard.RiverJobID {
			t.Fatalf("changed failed operation: %+v, %v", op, err)
		}
		pending, err := repo.PendingOrdinaryPublicationInstall(ctx, guard)
		if err != nil || pending == nil || !SameOrdinaryPublicationInstallReceipt(*pending, *admitted) {
			t.Fatalf("changed F3 receipt: %+v, %v", pending, err)
		}
		var jobs int
		if err := f.db.NewRaw(`SELECT count(*) FROM river_job WHERE args->>'operation_id'=?`, guard.OperationID.String()).Scan(ctx, &jobs); err != nil || jobs != wantJobs {
			t.Fatalf("retry wrote replacement jobs: %d, %v", jobs, err)
		}
	}
	stale := guard
	stale.ClaimUUID = uuid.New()
	if err := repo.MarkPublicationDeliveryReturned(ctx, stale); err != nil {
		t.Fatal(err)
	}
	assertDenied("executing")
	if err := repo.MarkPublicationDeliveryReturned(ctx, guard); err != nil {
		t.Fatal(err)
	}
	if !missing {
		exec(`UPDATE river_job SET attempted_at=clock_timestamp() WHERE id=?`, guard.RiverJobID)
		assertDenied("quiescent")
		exec(`UPDATE river_job SET attempted_at=(SELECT river_attempted_at FROM publication_execution_claim WHERE operation_id=?) WHERE id=?`,
			guard.OperationID, guard.RiverJobID)
	}
	exec(`UPDATE app_setting SET setting_value=? WHERE setting_name='output_directory'`, t.TempDir())
	assertDenied("quiescent")
	exec(`UPDATE app_setting SET setting_value=? WHERE setting_name='output_directory'`, root)
	got, err := repo.RetryPublicationOperationAndEnqueue(ctx, guard.OperationID, client)
	if err != nil || got == nil || got.State != "running" || got.Attempt != guard.ApplicationAttempt ||
		got.RiverJobID == nil || (*got.RiverJobID != guard.RiverJobID) != missing {
		t.Fatalf("quiescent inspection retry = %+v, %v", got, err)
	}
	job, err := client.JobGet(ctx, *got.RiverJobID)
	if err != nil || string(job.State) != "available" || job.Queue != publication.Queue {
		t.Fatalf("inspection delivery = %+v, %v", job, err)
	}
	if missing {
		guard.RiverJobID, guard.RiverAttempt = *got.RiverJobID, 1
	}
	pending, err := repo.PendingOrdinaryPublicationInstall(ctx, guard)
	if err != nil || pending == nil || !SameOrdinaryPublicationInstallReceipt(*pending, *admitted) {
		t.Fatalf("retry did not retain the exact F3 receipt: %+v, %v", pending, err)
	}
}
