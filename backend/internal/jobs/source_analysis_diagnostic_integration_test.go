//go:build integration

package jobs

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

func TestSourceAnalysisFailureDiagnosticCommitsWithSettlement(t *testing.T) {
	t.Parallel()
	missingFile := func(_ context.Context, fixture analysisDispatchFixture) error {
		return os.Remove(filepath.Join(fixture.source, "album", "track.flac"))
	}
	missingFileFacts := deliverydiagnostic.Facts{
		Reason: "filesystem_error", Stage: deliverydiagnostic.StagePreparingFile,
		Action: deliverydiagnostic.ActionPrepareFile, Role: deliverydiagnostic.RoleSourceFile,
		OSCode: int(syscall.ENOENT), NextStep: deliverydiagnostic.NextCheckInputs,
	}
	for _, tc := range []struct {
		name        string
		stage       string
		facts       deliverydiagnostic.Facts
		changeInput func(context.Context, analysisDispatchFixture) error
		untracked   bool
	}{
		{
			name: "missing file", stage: service.SourceAnalysisStageApplying,
			facts: missingFileFacts, changeInput: missingFile,
		},
		{
			name: "execution without exact start", stage: service.SourceAnalysisStageApplying,
			facts: missingFileFacts, changeInput: missingFile, untracked: true,
		},
		{
			name: "changed file", stage: "source_changed",
			facts: deliverydiagnostic.Facts{
				Reason: "inputs_changed", Stage: deliverydiagnostic.StagePreparingFile,
				Action: deliverydiagnostic.ActionPrepareFile, Role: deliverydiagnostic.RoleSourceFile,
				RetryCondition: deliverydiagnostic.RetryInputsRefreshed, NextStep: deliverydiagnostic.NextCheckInputs,
			},
			changeInput: func(_ context.Context, fixture analysisDispatchFixture) error {
				return os.WriteFile(filepath.Join(fixture.source, "album", "track.flac"), []byte("changed source version"), 0o600)
			},
		},
		{
			name: "stale root", stage: "recovered",
			facts: deliverydiagnostic.Facts{
				Reason: "inputs_changed", Stage: deliverydiagnostic.StageReadingState,
				Action: deliverydiagnostic.ActionAnalyzeSource, Role: deliverydiagnostic.RoleSource,
			},
			changeInput: func(ctx context.Context, fixture analysisDispatchFixture) error {
				_, err := fixture.database.ExecContext(ctx, `UPDATE source_root SET configured_path=configured_path||'-moved' WHERE id=?`, fixture.root.ID)
				return err
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fixture := newAnalysisDispatchFixture(t)
			ctx := t.Context()
			operation := fixture.startScheduled(t, ctx)
			if err := tc.changeInput(ctx, fixture); err != nil {
				t.Fatal(err)
			}
			stamp := deliverydiagnostic.ExecutionStamp{
				JobID: *operation.RiverJobID, Attempt: 1, AttemptedAt: time.Now().UTC().Truncate(time.Microsecond),
			}
			if _, err := fixture.database.ExecContext(ctx,
				`UPDATE river_job SET state='running', attempt=?, attempted_at=? WHERE id=?`, stamp.Attempt, stamp.AttemptedAt, stamp.JobID,
			); err != nil {
				t.Fatal(err)
			}
			job := &river.Job[service.SourceAnalysisJobArgs]{
				JobRow: &rivertype.JobRow{ID: stamp.JobID, Attempt: stamp.Attempt, AttemptedAt: &stamp.AttemptedAt},
				Args:   service.SourceAnalysisJobArgs{OperationID: operation.ID},
			}
			if tc.stage == "recovered" {
				wrongStart := stamp
				wrongStart.AttemptedAt = wrongStart.AttemptedAt.Add(-time.Second)
				wrongCtx, wrongOutcome := deliverydiagnostic.WithOutcome(deliverydiagnostic.WithExecutionStamp(ctx, wrongStart))
				if err := fixture.worker.Work(wrongCtx, job); err == nil {
					t.Fatal("recovery acknowledged failure under a superseded execution")
				}
				if _, reported := wrongOutcome(); reported {
					t.Fatal("rolled-back recovery reported a business failure")
				}
				assertOperationStage(t, ctx, fixture.setup, operation.ID, "queued", service.SourceAnalysisStageQueued)
			}

			// No diagnostic middleware is called: persistence must be complete by the time Work returns nil.
			trackedCtx := ctx
			if !tc.untracked {
				trackedCtx = deliverydiagnostic.WithExecutionStamp(ctx, stamp)
			}
			workCtx, outcome := deliverydiagnostic.WithOutcome(trackedCtx)
			if err := fixture.worker.Work(workCtx, job); err != nil {
				t.Fatalf("business failure did not acknowledge: %v", err)
			}
			assertOperationStage(t, ctx, fixture.setup, operation.ID, "failed", tc.stage)
			got, reported := outcome()
			persisted := deliverydiagnostic.FailureWasPersisted(workCtx)
			if !reported || persisted == tc.untracked {
				t.Fatalf("outcome = %+v, reported=%v, persisted=%v; want reported=true, persisted=%v",
					got, reported, persisted, !tc.untracked)
			}
			if got.Reason != tc.facts.Reason || got.Stage != tc.facts.Stage || got.Action != tc.facts.Action ||
				got.Role != tc.facts.Role || got.Impact != deliverydiagnostic.ImpactFailed || got.OSCode != tc.facts.OSCode ||
				got.RetryCondition != tc.facts.RetryCondition || got.NextStep != tc.facts.NextStep {
				t.Fatalf("outcome = %+v; want %+v with failed impact", got, tc.facts)
			}
			if tc.untracked {
				var stored bool
				if err := fixture.database.NewRaw(`SELECT EXISTS(
					SELECT 1 FROM operation_delivery_diagnostic WHERE operation_id=?)`, operation.ID).Scan(ctx, &stored); err != nil || stored {
					t.Fatalf("diagnostic without an exact start: stored=%v, err=%v", stored, err)
				}
				return
			}
			var data []byte
			if err := fixture.database.NewRaw(`SELECT facts FROM operation_delivery_diagnostic
				WHERE operation_id=? AND operation_attempt=? AND river_job_id=? AND river_attempt=? AND river_attempted_at=?
				  AND business_failed AND terminal_failure`,
				operation.ID, operation.Attempt, stamp.JobID, stamp.Attempt, stamp.AttemptedAt,
			).Scan(ctx, &data); err != nil {
				t.Fatal(err)
			}
			var stored deliverydiagnostic.Facts
			if err := json.Unmarshal(data, &stored); err != nil || stored != got {
				t.Fatalf("stored outcome = %+v (%v); want %+v", stored, err, got)
			}
			noopCtx, noopOutcome := deliverydiagnostic.WithOutcome(trackedCtx)
			if err := fixture.worker.Work(noopCtx, job); err != nil {
				t.Fatalf("already terminal delivery did not acknowledge: %v", err)
			}
			if _, reported := noopOutcome(); reported {
				t.Fatal("already terminal delivery invented a new failure")
			}
		})
	}
}
