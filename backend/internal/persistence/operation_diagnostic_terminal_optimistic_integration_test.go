//go:build integration

package persistence

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestTerminalOperationDiagnosticConcurrentExecutionChange(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	for _, tc := range []struct {
		name   string
		commit bool
	}{
		{name: "committed newer execution", commit: true},
		{name: "rolled back newer execution", commit: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := seedOperationDiagnostic(t, db)
			owner := f.find(t, f.stamp, true)
			f.exec(t, `UPDATE river_job SET metadata='{"output":{"preserved":true},"other":"value"}'::jsonb WHERE id=?`, f.stamp.JobID)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()

			competitor, err := f.db.DB.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer competitor.Rollback()
			var pid int
			if err := competitor.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
				t.Fatal(err)
			}
			if _, err := competitor.ExecContext(ctx, `UPDATE river_job SET attempted_at=$1 WHERE id=$2`,
				f.stamp.AttemptedAt.Add(time.Second), f.stamp.JobID); err != nil {
				t.Fatal(err)
			}

			done := make(chan error, 1)
			go func() {
				tx, err := f.db.DB.BeginTx(ctx, nil)
				if err != nil {
					done <- err
					return
				}
				defer tx.Rollback()
				if _, err = tx.ExecContext(ctx, `UPDATE operation SET state='failed', safe_error='test failure', finished_at=now() WHERE id=$1`, f.id); err != nil {
					done <- err
					return
				}
				stamped := deliverydiagnostic.WithExecutionStamp(ctx, f.stamp)
				written, err := writeTerminalOperationDiagnosticTx(stamped, tx, owner, f.stamp.JobID,
					deliverydiagnostic.Facts{Reason: "network_error"})
				if err != nil {
					done <- err
					return
				}
				if !written {
					done <- fmt.Errorf("terminal diagnostic was not written")
					return
				}
				done <- tx.Commit()
			}()
			waitForPublicationNamespaceBlocker(t, ctx, f.db, pid, done)
			if tc.commit {
				err = competitor.Commit()
			} else {
				err = competitor.Rollback()
			}
			if err != nil {
				t.Fatal(err)
			}
			select {
			case err = <-done:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if tc.commit && err == nil {
				t.Fatal("stale execution unexpectedly succeeded")
			}
			if !tc.commit && err != nil {
				t.Fatalf("current execution failed: %v", err)
			}

			var state, metadata string
			var diagnostics int
			if err := f.db.DB.QueryRowContext(ctx, `SELECT op.state, j.metadata::text,
				(SELECT count(*) FROM operation_delivery_diagnostic WHERE operation_id=op.id)
				FROM operation op JOIN river_job j ON j.id=op.river_job_id WHERE op.id=$1`, f.id).
				Scan(&state, &metadata, &diagnostics); err != nil {
				t.Fatal(err)
			}
			wantState, wantDiagnostics := "failed", 1
			if tc.commit {
				wantState, wantDiagnostics = "running", 0
			}
			if state != wantState || diagnostics != wantDiagnostics {
				t.Errorf("state=%q diagnostics=%d, want %q and %d", state, diagnostics, wantState, wantDiagnostics)
			}
			if !tc.commit {
				var matches bool
				err := f.db.DB.QueryRowContext(ctx, `SELECT business_failed AND terminal_failure
					AND river_job_id=$2 AND river_attempt=$3 AND river_attempted_at=$4
					AND facts->>'delivery_reason'='network_error'
					FROM operation_delivery_diagnostic WHERE operation_id=$1`,
					f.id, f.stamp.JobID, f.stamp.Attempt, f.stamp.AttemptedAt).Scan(&matches)
				if err != nil || !matches {
					t.Errorf("terminal diagnostic mismatch: matches=%v err=%v", matches, err)
				}
			}
			var preserved bool
			if err := f.db.DB.QueryRowContext(ctx, `SELECT metadata->'output' = '{"preserved":true}'::jsonb
				AND metadata->>'other'='value' FROM river_job WHERE id=$1`, f.stamp.JobID).Scan(&preserved); err != nil {
				t.Fatal(err)
			}
			if !preserved {
				t.Errorf("River output changed: %s", metadata)
			}
		})
	}
}
