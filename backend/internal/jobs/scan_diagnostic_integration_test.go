//go:build integration

package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

type scanDiagnosticRepository struct {
	scanDispatchRepository
	readErr  error
	applyErr error
}

func (repo scanDiagnosticRepository) ReadSourceScanInputs(ctx context.Context, fence persistence.SourceScanIdentityFence) (*persistence.SourceRoot, error) {
	if repo.readErr != nil {
		return nil, repo.readErr
	}
	return repo.SourceInventoryRepository.ReadSourceScanInputs(ctx, fence)
}

func (repo scanDiagnosticRepository) ApplySourceEnumeration(ctx context.Context, apply persistence.SourceEnumerationApply) error {
	if repo.applyErr != nil {
		return repo.applyErr
	}
	return repo.SourceInventoryRepository.ApplySourceEnumeration(ctx, apply)
}

type scanDiagnosticApplyError struct{}

func (scanDiagnosticApplyError) Error() string    { return "private injected SQL detail" }
func (scanDiagnosticApplyError) SQLState() string { return "40001" }

func TestSourceScanFailureDiagnosticCommitsBeforeAck(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		stage      string
		safe       string
		facts      deliverydiagnostic.Facts
		removeRoot bool
		readErr    error
		applyErr   error
		untracked  bool
		checkStale bool
	}{
		{
			name: "missing root record", stage: service.SourceScanStageQueued, safe: scanSafeRootGone, readErr: sql.ErrNoRows,
			facts: deliverydiagnostic.Facts{
				Reason: "inputs_changed", Stage: deliverydiagnostic.StageReadingState, NextStep: deliverydiagnostic.NextCheckInputs,
			},
		},
		{
			name: "missing source directory", stage: service.SourceScanStageTraversing, safe: scanSafePath, removeRoot: true,
			facts: deliverydiagnostic.Facts{
				Reason: "filesystem_error", Stage: deliverydiagnostic.StageScanningSource, NextStep: deliverydiagnostic.NextCheckInputs,
			},
		},
		{
			name: "inventory commit contention", stage: service.SourceScanStageApplying, safe: scanSafeApply,
			applyErr: scanDiagnosticApplyError{}, checkStale: true,
			facts: deliverydiagnostic.Facts{
				Reason: "database_contention", Stage: deliverydiagnostic.StageSavingResult, Action: deliverydiagnostic.ActionPersistResult,
				SQLState: "40001", NextStep: deliverydiagnostic.NextInspectLogs,
			},
		},
		{
			name: "direct scan fixture", stage: service.SourceScanStageQueued, safe: scanSafeRootGone, readErr: sql.ErrNoRows, untracked: true,
			facts: deliverydiagnostic.Facts{
				Reason: "inputs_changed", Stage: deliverydiagnostic.StageReadingState, NextStep: deliverydiagnostic.NextCheckInputs,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			db := testpostgres.OpenMigratedWithRiver(t)
			client, err := river.NewClient(riverdatabasesql.New(db.DB), &river.Config{})
			if err != nil {
				t.Fatal(err)
			}
			registry := settings.New(persistence.NewSettingsRepository(db), nil)
			if err := registry.CompleteSetup(ctx); err != nil {
				t.Fatal(err)
			}
			setup := persistence.NewSetupManagerRepository(db)
			inventory := persistence.NewSourceInventoryRepository(db)
			roots := service.NewSourceRoots(inventory, registry)
			source := t.TempDir()
			writeScanDispatchFile(t, filepath.Join(source, "track.flac"), "audio")
			root, err := roots.Create(ctx, "Scan", source, "in_place")
			if err != nil {
				t.Fatal(err)
			}
			platform := settings.PlatformState{Platform: settings.CurrentPlatform()}
			op, err := service.NewSourceScanOperations(inventory, roots, registry, platform, client).Start(ctx, root.ID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.removeRoot {
				if err := os.RemoveAll(source); err != nil {
					t.Fatal(err)
				}
			}
			stamp := deliverydiagnostic.ExecutionStamp{
				JobID: *op.RiverJobID, Attempt: 1, AttemptedAt: time.Now().UTC().Truncate(time.Microsecond),
			}
			if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='running', attempt=?, attempted_at=? WHERE id=?`,
				stamp.Attempt, stamp.AttemptedAt, stamp.JobID); err != nil {
				t.Fatal(err)
			}
			job := &river.Job[service.ScanSourceJobArgs]{
				JobRow: &rivertype.JobRow{ID: stamp.JobID, Attempt: stamp.Attempt, AttemptedAt: &stamp.AttemptedAt},
				Args:   service.ScanSourceJobArgs{OperationID: op.ID},
			}
			worker := NewSourceScanWorker(scanDiagnosticRepository{
				scanDispatchRepository: scanDispatchRepository{setup, inventory}, readErr: tc.readErr, applyErr: tc.applyErr,
			})
			if tc.checkStale {
				old := stamp
				old.AttemptedAt = old.AttemptedAt.Add(-time.Second)
				staleCtx, staleOutcome := deliverydiagnostic.WithOutcome(deliverydiagnostic.WithExecutionStamp(ctx, old))
				if err := worker.Work(staleCtx, job); err == nil {
					t.Fatal("superseded execution acknowledged a business failure")
				}
				if got, ok := staleOutcome(); ok {
					t.Fatalf("rolled-back failure was reported: %+v", got)
				}
				assertOperationStage(t, ctx, setup, op.ID, "running", tc.stage)
				requireScanDispatchCandidates(t, ctx, db, op.ID, 1)
			}
			workCtx := ctx
			if !tc.untracked {
				workCtx = deliverydiagnostic.WithExecutionStamp(ctx, stamp)
			}
			workCtx, outcome := deliverydiagnostic.WithOutcome(workCtx)
			if err := worker.Work(workCtx, job); err != nil {
				t.Fatalf("scan failure did not acknowledge: %v", err)
			}
			assertOperationStage(t, ctx, setup, op.ID, "failed", tc.stage)
			requireScanDispatchSafeError(t, readScanDispatchOperation(t, ctx, setup, op.ID), tc.safe)
			requireScanDispatchCandidates(t, ctx, db, op.ID, 0)
			requireScanDispatchGeneration(t, ctx, inventory, root.ID, 0)
			got, reported := outcome()
			want := tc.facts
			want.Role, want.Impact = deliverydiagnostic.RoleSource, deliverydiagnostic.ImpactFailed
			if tc.removeRoot {
				if got.OSCode <= 0 {
					t.Fatalf("missing root lost its errno: %+v", got)
				}
				want.OSCode = got.OSCode
			}
			if !reported || got != want || deliverydiagnostic.FailureWasPersisted(workCtx) == tc.untracked {
				t.Fatalf("outcome = %+v, reported=%v, persisted=%v; want %+v, reported=true, persisted=%v",
					got, reported, deliverydiagnostic.FailureWasPersisted(workCtx), want, !tc.untracked)
			}
			if tc.untracked {
				var stored bool
				if err := db.NewRaw(`SELECT EXISTS(
					SELECT 1 FROM operation_delivery_diagnostic WHERE operation_id=?)`, op.ID).Scan(ctx, &stored); err != nil || stored {
					t.Fatalf("untracked delivery: diagnostic stored=%v, err=%v", stored, err)
				}
				return
			}
			var data []byte
			if err := db.NewRaw(`SELECT facts FROM operation_delivery_diagnostic
				WHERE operation_id=? AND operation_attempt=? AND river_job_id=? AND river_attempt=? AND river_attempted_at=?
				  AND business_failed AND terminal_failure`, op.ID, op.Attempt, stamp.JobID, stamp.Attempt, stamp.AttemptedAt,
			).Scan(ctx, &data); err != nil {
				t.Fatal(err)
			}
			var stored deliverydiagnostic.Facts
			if err := json.Unmarshal(data, &stored); err != nil || stored != got {
				t.Fatalf("stored = %+v (%v); want %+v", stored, err, got)
			}
		})
	}
}
