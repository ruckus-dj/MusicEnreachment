//go:build integration

package persistence

import (
	"testing"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
)

func TestRetryPublicationReconciliationOperationPostgreSQL(t *testing.T) {
	t.Parallel()
	for _, stale := range []bool{false, true} {
		name := "same job"
		if stale {
			name = "newer generation"
		}
		t.Run(name, func(t *testing.T) {
			repo, ctx, epoch, position := reconciliationDeliveryFixture(t)
			client, err := river.NewClient(riverdatabasesql.New(repo.db.DB), &river.Config{})
			if err != nil {
				t.Fatal(err)
			}
			reconciliationDeliveryRequest(t, repo, ctx, epoch, position, []string{"scope"})
			inserter := new(reconciliationDeliveryInserter)
			if changed, err := repo.DispatchPublicationReconciliationPosition(ctx, epoch, position, inserter); err != nil || !changed {
				t.Fatalf("dispatch changed=%v err=%v", changed, err)
			}
			id, job := inserter.args[0].OperationID, inserter.ids[0]
			if _, err := repo.db.ExecContext(ctx, `UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, job); err != nil {
				t.Fatal(err)
			}
			if changed, err := repo.RecoverTerminalPublicationReconciliationJob(ctx, job, inserter); err != nil || !changed {
				t.Fatalf("terminal changed=%v err=%v", changed, err)
			}
			if stale {
				reconciliationDeliveryRequest(t, repo, ctx, epoch, position, []string{"scope"})
			}
			op, err := repo.RetryPublicationReconciliationOperation(ctx, id, client)
			if stale {
				if err == nil {
					t.Fatal("retry accepted a superseded generation")
				}
				return
			}
			if err != nil || op == nil || op.ID != id || op.RiverJobID == nil || *op.RiverJobID != job || op.State != "queued" {
				t.Fatalf("retry op=%+v err=%v", op, err)
			}
			var state string
			var count int
			if err := repo.db.NewRaw(`SELECT state FROM river_job WHERE id=?`, job).Scan(ctx, &state); err != nil {
				t.Fatal(err)
			}
			if err := repo.db.NewRaw(`SELECT count(*) FROM river_job`).Scan(ctx, &count); err != nil {
				t.Fatal(err)
			}
			if state != "available" || count != 1 {
				t.Fatalf("job state=%s count=%d", state, count)
			}
			if _, err := repo.db.ExecContext(ctx, `UPDATE river_job SET state='running',attempt=attempt+1,attempted_at=now() WHERE id=?`, job); err != nil {
				t.Fatal(err)
			}
			var attempt int
			if err := repo.db.NewRaw(`SELECT attempt FROM river_job WHERE id=?`, job).Scan(ctx, &attempt); err != nil {
				t.Fatal(err)
			}
			guard, claim, err := repo.ClaimPublicationReconciliationDelivery(ctx, id, job, attempt)
			if err != nil || claim != PublicationReconciliationClaimed || guard.ApplicationAttempt != op.Attempt {
				t.Fatalf("retry claim=%s guard=%+v err=%v", claim, guard, err)
			}
		})
	}
}
