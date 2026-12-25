//go:build integration

package persistence

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
)

func TestRecoverTerminalPublicationSourceCleanupExecutionsPostgreSQL(t *testing.T) {
	t.Parallel()
	db := openPublicationExecutionDB(t)
	for _, terminal := range []string{"discarded", "cancelled", "completed", "missing"} {
		t.Run(terminal, func(t *testing.T) {
			ctx, fixture, repo, guard, operationID, itemID := setupStartedCleanupRemoval(t, db, uuid.NewString())
			if _, err := fixture.db.NewRaw(`UPDATE river_job SET queue=? WHERE id=?`, MaintenanceQueue, guard.RiverJobID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			interruption := errors.New("native callback returned an unknown result")
			if outcome, proof, err := repo.RemovePublicationSourceCleanupItem(ctx, guard, itemID, func(context.Context, PublicationSourceCleanupRemovalRequest) (PublicationSourceCleanupNativeOutcome, error) {
				return PublicationSourceCleanupNativeUnresolved, interruption
			}); outcome != PublicationSourceCleanupRemovalBlocked || proof != nil || !errors.Is(err, interruption) {
				t.Fatalf("native outcome = %q, proof=%t, %v", outcome, proof != nil, err)
			}
			if err := repo.RecoverTerminalPublicationSourceCleanupExecutions(ctx, guard.RiverJobID); err != nil {
				t.Fatal(err)
			}
			assertCleanupOperationState(t, ctx, repo, operationID, "running", "running")
			if terminal == "missing" {
				if _, err := fixture.db.NewRaw(`DELETE FROM river_job WHERE id=?`, guard.RiverJobID).Exec(ctx); err != nil {
					t.Fatal(err)
				}
			} else if _, err := fixture.db.NewRaw(`UPDATE river_job SET state=?,attempt=max_attempts,finalized_at=now() WHERE id=?`,
				terminal, guard.RiverJobID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			if err := repo.RecoverTerminalPublicationSourceCleanupExecutions(ctx, guard.RiverJobID+100000); err != nil {
				t.Fatal(err)
			}
			assertCleanupOperationState(t, ctx, repo, operationID, "running", "running")
			for _, jobID := range []int64{guard.RiverJobID, 0} {
				if err := repo.RecoverTerminalPublicationSourceCleanupExecutions(ctx, jobID); err != nil {
					t.Fatal(err)
				}
			}
			assertCleanupOperationState(t, ctx, repo, operationID, "failed", "cleanup_recovery_required")
			var claimState, itemState string
			if err := fixture.db.NewRaw(`SELECT claim.state,item.state FROM publication_execution_claim claim
				JOIN source_cleanup_item item ON item.operation_id=claim.operation_id
				WHERE claim.operation_id=? AND item.id=? AND item.mutation_started_at IS NOT NULL AND item.mutation_completed_at IS NULL`,
				operationID, itemID).Scan(ctx, &claimState, &itemState); err != nil || claimState != "executing" || itemState != "claimed" {
				t.Fatalf("retained claim/item = %q/%q, %v; terminal event must not publish writer exit", claimState, itemState, err)
			}
			retry, err := repo.AdmitPublicationSourceCleanupExplicitRetry(ctx, operationID, new(publicationSourceCleanupTestInserter))
			if err != nil || retry.OperationID != uuid.Nil || len(retry.Blockers) == 0 {
				t.Fatalf("explicit retry after listener-only settlement = %+v, %v; want blocked", retry, err)
			}
		})
	}
}

func TestRecoverTerminalExplicitPublicationSourceCleanupKeepsOneShotGrantPostgreSQL(t *testing.T) {
	t.Parallel()
	f := newRetryResolutionFixture(t)
	jobID := f.newGuard.RiverJobID
	if _, err := f.fixture.db.NewRaw(`UPDATE river_job SET state='discarded',queue=?,finalized_at=now() WHERE id=?`, MaintenanceQueue, jobID).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.repository.RecoverTerminalPublicationSourceCleanupExecutions(f.ctx, 0); err != nil {
		t.Fatal(err)
	}
	assertCleanupOperationState(t, f.ctx, f.repository, f.newGuard.OperationID, "failed", "cleanup_retry_recovery_required")
	state, err := f.repository.ReadPublicationSourceCleanupExplicitRetryState(f.ctx, f.originalID)
	if err != nil || !state.CurrentGrant || state.RecoveryOperationID != f.newGuard.OperationID ||
		state.RecoveryClaimState != "executing" || PublicationSourceCleanupRetryRouteFor(state) != PublicationSourceCleanupRetryBlocked {
		t.Fatalf("explicit retry state = %+v, %v; want consumed and blocked", state, err)
	}
}

func assertCleanupOperationState(t *testing.T, ctx context.Context, repo *SetupManagerRepository, id uuid.UUID, wantState, wantStage string) {
	t.Helper()
	operation, err := repo.GetOperation(ctx, id)
	if err != nil || operation.State != wantState || operation.Stage != wantStage {
		t.Fatalf("cleanup operation = %+v, %v; want %s/%s", operation, err, wantState, wantStage)
	}
}
