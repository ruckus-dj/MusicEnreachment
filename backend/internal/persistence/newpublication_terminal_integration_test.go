//go:build integration

package persistence

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
)

func TestRecoverTerminalPublicationJobPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newPublicationExecutionFixture(t)
	repo := NewSetupManagerRepository(f.db)
	assertState := func(want string) {
		t.Helper()
		op, err := repo.GetOperation(ctx, f.guard.OperationID)
		if err != nil || op.State != want {
			t.Fatalf("operation = %+v, %v; want state %s", op, err, want)
		}
	}
	if err := repo.RecoverTerminalPublicationJob(ctx, f.guard.RiverJobID); err != nil {
		t.Fatal(err)
	}
	assertState("queued")
	var replacement int64
	if err := f.db.NewRaw(`INSERT INTO river_job(kind,args,state,attempt)
		VALUES ('prepare_publication_assets_v1','{}','running',1) RETURNING id`).Scan(ctx, &replacement); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE operation SET river_job_id=? WHERE id=?`, replacement, f.guard.OperationID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE river_job SET state='cancelled',finalized_at=now() WHERE id=?`, f.guard.RiverJobID); err != nil {
		t.Fatal(err)
	}
	if err := repo.RecoverTerminalPublicationJob(ctx, f.guard.RiverJobID); err != nil {
		t.Fatal(err)
	}
	assertState("queued")
	if _, err := f.db.ExecContext(ctx, `UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, replacement); err != nil {
		t.Fatal(err)
	}
	if err := repo.RecoverTerminalPublicationJob(ctx, replacement); err != nil {
		t.Fatal(err)
	}
	assertState("failed")
	if err := repo.RecoverTerminalPublicationJob(ctx, replacement); err != nil {
		t.Fatal(err)
	}
}

func TestRecoverTerminalPublicationsCatchupPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	first := newPublicationExecutionFixture(t)
	repo := NewSetupManagerRepository(first.db)
	fixtures := []publicationExecutionFixture{first}
	for i := 0; i < 101; i++ {
		fixtures = append(fixtures, newPublicationExecutionFixtureWithDatabase(t, first.db, uuid.NewString()))
	}
	for _, f := range fixtures {
		if _, err := f.db.ExecContext(ctx, `UPDATE river_job SET state='cancelled',finalized_at=now() WHERE id=?`, f.guard.RiverJobID); err != nil {
			t.Fatal(err)
		}
	}
	if err := repo.RecoverTerminalPublications(ctx); err != nil {
		t.Fatal(err)
	}
	for _, f := range fixtures {
		op, err := repo.GetOperation(ctx, f.guard.OperationID)
		if err != nil || op.State != "failed" {
			t.Fatalf("operation %s = %+v, %v; want failed", f.guard.OperationID, op, err)
		}
	}
}

func TestRecoverTerminalPublicationSnapshotsExactRiverDiagnosticPostgreSQL(t *testing.T) {
	t.Parallel()
	for _, scenario := range []struct {
		name        string
		staleOutput bool
	}{
		{name: "exact diagnostic"},
		{name: "same attempt older execution", staleOutput: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			f := newPublicationExecutionFixture(t)
			ctx := t.Context()
			stamp := deliverydiagnostic.ExecutionStamp{JobID: f.guard.RiverJobID, Attempt: 2, AttemptedAt: time.Now().UTC().Truncate(time.Microsecond)}
			output := deliverydiagnostic.DeliveryOutput{
				Facts: deliverydiagnostic.Facts{Reason: "http_status", HTTPStatus: 503, Stage: deliverydiagnostic.StageReadingState},
			}.SafeFor(stamp)
			if scenario.staleOutput {
				output.AttemptedAt = output.AttemptedAt.Add(-time.Minute)
			}
			raw, err := json.Marshal(output)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.db.ExecContext(ctx, `UPDATE river_job SET state='discarded',finalized_at=now(),
				attempt=?,attempted_at=?,metadata=jsonb_build_object('output',
					?::jsonb || '{"delivery_os_code":{"unexpected":"value"}}'::jsonb) WHERE id=?`,
				stamp.Attempt, stamp.AttemptedAt, string(raw), stamp.JobID); err != nil {
				t.Fatal(err)
			}
			repo := NewSetupManagerRepository(f.db)
			if changed, err := repo.FailTerminalPublication(ctx, TerminalPublicationCandidate{
				OperationID: f.guard.OperationID, ApplicationAttempt: f.guard.ApplicationAttempt,
				RiverJobID: stamp.JobID, RiverState: "cancelled",
			}); err != nil || changed {
				t.Fatalf("stale cancelled candidate changed the discarded delivery: %t, %v", changed, err)
			}
			if err := repo.RecoverTerminalPublicationJob(ctx, stamp.JobID); err != nil {
				t.Fatal(err)
			}
			if op, err := repo.GetOperation(ctx, f.guard.OperationID); err != nil || op.State != "failed" {
				t.Fatalf("operation = %+v, %v; want failed", op, err)
			}
			if scenario.staleOutput {
				var count int
				if err := f.db.NewRaw(`SELECT count(*) FROM operation_delivery_diagnostic WHERE operation_id=?`,
					f.guard.OperationID).Scan(ctx, &count); err != nil || count != 0 {
					t.Fatalf("stale output produced %d diagnostics, %v", count, err)
				}
				return
			}
			var saved bool
			if err := f.db.NewRaw(`SELECT EXISTS(SELECT 1 FROM operation_delivery_diagnostic
				WHERE operation_id=? AND operation_attempt=? AND river_job_id=? AND river_attempt=? AND river_attempted_at=?
					AND business_failed AND terminal_failure AND facts->>'delivery_reason'='http_status'
					AND facts->>'delivery_stage'='reading_state' AND NOT jsonb_exists(facts,'delivery_os_code'))`,
				f.guard.OperationID, f.guard.ApplicationAttempt, stamp.JobID, stamp.Attempt, stamp.AttemptedAt).Scan(ctx, &saved); err != nil || !saved {
				t.Fatalf("terminal diagnostic saved = %t, %v", saved, err)
			}
			if _, err := f.db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, stamp.JobID); err != nil {
				t.Fatal(err)
			}
			rows, _, err := repo.ListCurrentOperations(ctx, CurrentOperationsFilter{Status: "all"})
			if err != nil || len(rows) != 1 {
				t.Fatalf("current operations = %d rows, %v", len(rows), err)
			}
			row := rows[0]
			if row.DisplayState != "failed" || row.DeliveryReason == nil || *row.DeliveryReason != "http_status" ||
				row.DeliveryHTTPStatus == nil || *row.DeliveryHTTPStatus != 503 {
				t.Fatalf("terminal diagnostic not projected after River pruning: %+v", row)
			}
		})
	}
}
