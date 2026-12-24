//go:build integration

package persistence_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

const holdSourceMutationCompatibility = "SELECT pg_advisory_xact_lock_shared(1297371734, 4)"

func TestSourceRootDisplayNameEditDoesNotNeedSourceMutationGatePostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), analysisRaceTimeout)
	defer cancel()
	inventory := persistence.NewSourceInventoryRepository(db)
	root := createInventoryRoot(t, ctx, inventory, mustFixturePath(t, t.TempDir()))
	other := createInventoryRoot(t, ctx, inventory, mustFixturePath(t, t.TempDir()))
	holder, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	if _, err := holder.ExecContext(ctx, "SELECT pg_advisory_xact_lock(1297371734, 4)"); err != nil {
		t.Fatal(err)
	}
	if err := holder.NewRaw(`SELECT id FROM source_root WHERE id=? FOR UPDATE`, other.ID).Scan(ctx, new(uuid.UUID)); err != nil {
		t.Fatal(err)
	}

	name := "Renamed"
	if err := inventory.UpdateSourceRoot(ctx, persistence.SourceRootPatch{
		ID: root.ID, ExpectedScanGeneration: root.ScanGeneration, DisplayName: &name,
	}); err != nil {
		t.Fatalf("edit while unrelated source is locked: %v", err)
	}
}

func TestSourceAnalysisFingerprintAdmissionDoesNotExcludeUnrelatedSourceWork(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	tool := insertVerifiedAnalysisTool(t, ctx, db, "fpcalc", "fpcalc", "1.5.1", "fpcalc version 1.5.1")
	for _, state := range []string{"failed", "recovered_pending", "succeeded"} {
		t.Run(state, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), analysisRaceTimeout)
			defer cancel()
			fixture := normalizedWorkOperationWithDatabase(t, db, mustFixturePath(t, t.TempDir()), false,
				[]persistence.SourceAnalysisStepInput{{Step: persistence.SourceStepFingerprint, State: "pending"}})
			step := string(persistence.SourceStepFingerprint)
			op := normalizedOperation(t, fixture.root, fixture.location, fixture.work, persistence.SourceAnalysisModeSingleStep, &fixture.work.ID, &step, false, state != "failed", []persistence.SourceAnalysisToolSelection{tool})
			switch state {
			case "succeeded":
				result := &persistence.SourceFingerprintResult{
					ID: uuid.New(), FPCalcVersion: "1.5.1", VersionBanner: "fpcalc version 1.5.1",
					AlgorithmNamespace: "chromaprint", AlgorithmID: 1, Fingerprint: "previous",
					ReportedDuration: 12.5, CalculatedAt: time.Now().UTC(),
					AppliedOperationID: uuid.New(), ParserContractVersion: 1,
				}
				if _, err := db.NewInsert().Model(result).Exec(ctx); err != nil {
					t.Fatal(err)
				}
				if _, err := db.ExecContext(ctx, `UPDATE source_analysis_step SET state='succeeded',success_fingerprint_result_id=?,success_reuse_origin='executed' WHERE work_id=? AND step='fingerprint'`, result.ID, fixture.work.ID); err != nil {
					t.Fatal(err)
				}
			case "failed":
				if _, err := db.ExecContext(ctx, `UPDATE source_analysis_step SET state='failed',safe_error='fpcalc failed' WHERE work_id=? AND step='fingerprint'`, fixture.work.ID); err != nil {
					t.Fatal(err)
				}
			case "recovered_pending":
				snapshot, err := persistence.DecodeSourceAnalysisOperationSnapshot(op.InputSnapshot)
				if err != nil {
					t.Fatal(err)
				}
				retained, err := persistence.ProjectSourceAnalysisStepSnapshot(snapshot, fixture.work.ID, persistence.SourceStepFingerprint)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := db.ExecContext(ctx, `UPDATE source_analysis_step SET input_snapshot=?::jsonb WHERE work_id=? AND step='fingerprint'`, retained, fixture.work.ID); err != nil {
					t.Fatal(err)
				}
			}
			admit := func(ctx context.Context) error {
				return enqueueNormalizedAnalysis(t, ctx, fixture.repository, fixture.client, op)
			}
			if state != "succeeded" {
				holder, err := db.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = holder.Rollback() }()
				if _, err := holder.ExecContext(ctx, holdSourceMutationCompatibility); err != nil {
					t.Fatal(err)
				}
				if err := admit(ctx); err != nil {
					t.Fatalf("reserve delivery while a compatibility holder is active: %v", err)
				}
				return
			}

			groupID := uuid.New()
			if _, err := db.ExecContext(ctx, `INSERT INTO incoming_group(id,manual,revision) VALUES(?,false,'test')`, groupID); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO incoming_group_member(group_id,variant_id) VALUES(?,uuid_send(?::uuid))`, groupID, fixture.work.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO incoming_group_member_location(group_id,variant_id,source_root_id,location_id,configured_path,inventory_path,relative_path,size_bytes,mtime)
				SELECT ?,uuid_send(id),source_root_id,location_id,configured_path,inventory_path,relative_path,size_bytes,mtime FROM source_analysis_work WHERE id=?`, groupID, fixture.work.ID); err != nil {
				t.Fatal(err)
			}
			before := analysisJobs(t, ctx, db)
			holder, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = holder.Rollback() }()
			if _, err := holder.ExecContext(ctx, holdSourceMutationCompatibility); err != nil {
				t.Fatal(err)
			}
			if err := admit(ctx); err != nil {
				t.Fatalf("withdraw successful fingerprint: %v", err)
			}
			if jobs := analysisJobs(t, ctx, db); jobs != before+1 {
				t.Fatalf("fingerprint rerun queued %d jobs, want 1", jobs-before)
			}
			var requested int64
			if err := db.NewRaw(`SELECT requested_generation FROM incoming_matching_generation WHERE group_id=?`, groupID).Scan(ctx, &requested); err != nil || requested != 1 {
				t.Fatalf("withdrawn fingerprint's group generation = %d, %v; want 1", requested, err)
			}
		})
	}
}
