//go:build integration

package persistence

import (
	"errors"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

func TestPublicationRetryRequiresExactQuiescentWriter(t *testing.T) {
	t.Parallel()
	for _, missing := range []bool{false, true} {
		name := "terminal River row"
		if missing {
			name = "missing River row"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			f := newPublicationExecutionFixture(t)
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

func TestOrdinaryPublicationRetryDoesNotInventQuiescenceOrReplaceChangedEvidence(t *testing.T) {
	t.Parallel()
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
	exec(`DELETE FROM river_job WHERE id=?`, guard.RiverJobID)
	candidate := TerminalPublicationCandidate{
		OperationID: guard.OperationID, ApplicationAttempt: guard.ApplicationAttempt,
		RiverJobID: guard.RiverJobID, RiverState: "missing",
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
		if err := f.db.NewRaw(`SELECT count(*) FROM river_job WHERE args->>'operation_id'=?`, guard.OperationID.String()).Scan(ctx, &jobs); err != nil || jobs != 0 {
			t.Fatalf("retry wrote replacement jobs: %d, %v", jobs, err)
		}
	}
	assertDenied("executing")
	// Fixture for an exact, independently established quiescence proof.
	exec(`UPDATE publication_execution_claim SET state='quiescent' WHERE operation_id=?`, guard.OperationID)
	exec(`UPDATE app_setting SET setting_value=? WHERE setting_name='output_directory'`, t.TempDir())
	assertDenied("quiescent")
	exec(`UPDATE app_setting SET setting_value=? WHERE setting_name='output_directory'`, root)
	got, err := repo.RetryPublicationOperationAndEnqueue(ctx, guard.OperationID, client)
	if err != nil || got == nil || got.State != "running" || got.Attempt != guard.ApplicationAttempt ||
		got.RiverJobID == nil || *got.RiverJobID == guard.RiverJobID {
		t.Fatalf("quiescent inspection retry = %+v, %v", got, err)
	}
	guard.RiverJobID, guard.RiverAttempt = *got.RiverJobID, 1
	pending, err := repo.PendingOrdinaryPublicationInstall(ctx, guard)
	if err != nil || pending == nil || !SameOrdinaryPublicationInstallReceipt(*pending, *admitted) {
		t.Fatalf("retry did not retain the exact F3 receipt: %+v, %v", pending, err)
	}
}
