//go:build integration

package persistence_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestMatchingParentCoalesceOptimisticSettlementPostgreSQL(t *testing.T) {
	for _, name := range []string{"running", "starting", "rollback"} {
		t.Run(name, func(t *testing.T) {
			f := newAutomaticMatchingTargetFenceFixture(t)
			ctx, cancel := context.WithTimeout(f.ctx, 15*time.Second)
			defer cancel()
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := f.db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			var childID uuid.UUID
			if err := f.db.NewRaw(`SELECT request_id FROM matching_provider_dependency
				WHERE parent_run_id=? AND terminal_outcome IS NULL`, f.runID).Scan(ctx, &childID); err != nil {
				t.Fatal(err)
			}
			exec(`UPDATE operation SET mandatory_artist_search=false WHERE id=?`, childID)
			child, err := f.repository.GetOperation(ctx, childID)
			if err != nil || child == nil || child.RiverJobID == nil || child.MandatoryArtistSearch {
				t.Fatalf("expected generic provider operation: %+v, %v", child, err)
			}
			epoch, claimed, err := f.repository.ClaimProviderOperationDelivery(ctx, childID, child.Attempt, *child.RiverJobID)
			if err != nil || !claimed {
				t.Fatalf("claim provider: claimed=%v err=%v", claimed, err)
			}
			exec(`UPDATE matching_run SET state='waiting_provider' WHERE id=?`, f.runID)
			exec(`UPDATE matching_acquisition SET current_phase='artist_current_calculation' WHERE run_id=?`, f.runID)
			// Use the already registered actual delivery, ensuring the exact
			// queue, args and initial state required by coalescing.
			exec(`UPDATE river_job SET state='available', queue=?, kind='matching_evaluation_v1',
				args=jsonb_build_object('operation_id',?::text), metadata='{}'::jsonb,
				attempt=0, attempted_at=NULL WHERE id=?`, persistence.MatchingLocalQueue, f.runID.String(), f.jobID)
			var before int
			if err := f.db.NewRaw(`SELECT count(*) FROM matching_delivery WHERE run_id=?`, f.runID).Scan(ctx, &before); err != nil {
				t.Fatal(err)
			}
			client := openScanEnqueueRiver(t, f.db)
			writer, err := f.db.DB.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer writer.Rollback()
			result, err := writer.ExecContext(ctx, `UPDATE river_job SET state='running', attempted_at=now(), attempt=1 WHERE id=$1`, f.jobID)
			if err != nil {
				t.Fatal(err)
			}
			if n, err := result.RowsAffected(); err != nil || n != 1 {
				t.Fatalf("dispatch update: rows=%d err=%v", n, err)
			}
			if name == "running" {
				if err := writer.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			// A starting dispatcher owns the River row and can itself need
			// the run. Settlement must not wait on its uncommitted claim.
			settleCtx, stop := context.WithTimeout(ctx, 3*time.Second)
			defer stop()
			changed, err := f.repository.TransitionProviderOperationForDeliveryWithMatchingWake(
				settleCtx, childID, child.Attempt, *child.RiverJobID, epoch, client,
				func(op *persistence.Operation) error {
					now := time.Now().UTC()
					op.State, op.Stage, op.FinishedAt = "succeeded", "provider_response_saved", &now
					return nil
				})
			if err != nil || !changed {
				t.Fatalf("settlement changed=%t err=%v", changed, err)
			}
			switch name {
			case "starting":
				err = writer.Commit()
			case "rollback":
				err = writer.Rollback()
			}
			if err != nil {
				t.Fatal(err)
			}
			var state, outcome string
			var marked, settled bool
			var deliveries int
			err = f.db.NewRaw(`SELECT j.state, r.provider_wake_generation=1,
				d.terminal_outcome, d.settled_at IS NOT NULL,
				(SELECT count(*) FROM matching_delivery WHERE run_id=?)
				FROM river_job j JOIN matching_provider_dependency d ON d.parent_run_id=? AND d.request_id=?
				JOIN matching_run r ON r.id=d.parent_run_id
				WHERE j.id=?`, f.runID, f.runID, childID, f.jobID).
				Scan(ctx, &state, &marked, &outcome, &settled, &deliveries)
			wantState, wantDeliveries := "available", before
			if name != "rollback" {
				wantState = "running"
			}
			if name == "running" {
				wantDeliveries++
			}
			if err != nil || state != wantState || !marked || outcome != "succeeded" || !settled || deliveries != wantDeliveries {
				t.Fatalf("state=%q marked=%v outcome=%q settled=%v deliveries=%d want=%d err=%v",
					state, marked, outcome, settled, deliveries, wantDeliveries, err)
			}
			var valid int
			err = f.db.NewRaw(`SELECT count(*) FROM matching_delivery d
				JOIN operation o ON o.id=?
				JOIN river_job j ON j.id=d.river_job_id
				WHERE d.run_id=? AND d.river_job_id<>? AND d.operation_attempt=o.attempt
				AND d.consumed_at IS NULL AND j.kind='matching_evaluation_v1'
				AND j.queue=? AND j.state IN ('available','pending')
				AND j.args=jsonb_build_object('operation_id',o.id::text)`,
				f.runID, f.runID, f.jobID, persistence.MatchingLocalQueue).Scan(ctx, &valid)
			wantValid := 0
			if name == "running" {
				wantValid = 1
			}
			if err != nil || valid != wantValid {
				t.Fatalf("registered successor count=%d want=%d err=%v", valid, wantValid, err)
			}
		})
	}
}
