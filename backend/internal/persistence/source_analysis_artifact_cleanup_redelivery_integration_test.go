//go:build integration

package persistence

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/uptrace/bun"
)

func runCleanupRestoreOnlyMissingUnstartedDeliveries(t *testing.T, db *bun.DB) {
	client, err := river.NewClient(riverdatabasesql.New(db.DB), &river.Config{})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name         string
		mutation     string
		nullJob      bool
		keepJob      bool
		wantRestore  bool
		wantTerminal bool
	}{
		{name: "missing exact job", wantRestore: true},
		{name: "unbound job", nullJob: true, wantRestore: true},
		{name: "running", mutation: `UPDATE operation SET state='running',started_at=now() WHERE id=?`},
		{name: "existing terminal job", keepJob: true, wantTerminal: true, mutation: `UPDATE river_job SET state='discarded',finalized_at=now()
			WHERE id=(SELECT river_job_id FROM operation WHERE id=?)`},
		{name: "execution evidence", mutation: `INSERT INTO source_analysis_artifact_cleanup_item
			(artifact_id,operation_id,operation_attempt,job_id,relative_output_path,state)
			SELECT artifact.id,op.id,op.attempt,op.river_job_id,artifact.relative_output_path,'claimed'
			FROM operation op JOIN source_analysis_artifact artifact
			ON op.input_snapshot->'artifact_ids' @> jsonb_build_array(artifact.id::text) WHERE op.id=?`},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			repo := NewSetupManagerRepository(db)
			workClient := NewWorkEnqueuer(db.DB, client)
			repo.SetRiverInserter(workClient)
			artifactID := insertCleanupAcceptanceArtifactAtRoot(t, ctx, db, SourceAnalysisArtifactCleanupEligible, t.TempDir())
			op, err := repo.AdmitSourceAnalysisArtifactCleanupWithArgsFactory(ctx, []uuid.UUID{artifactID}, workClient,
				cleanupAcceptanceArgsFactory, &river.InsertOpts{Queue: MaintenanceQueue})
			if err != nil {
				t.Fatal(err)
			}
			oldJobID := op.RiverJobID
			if test.mutation != "" {
				if _, err := db.ExecContext(ctx, test.mutation, op.ID); err != nil {
					t.Fatal(err)
				}
			}
			if !test.keepJob {
				if _, err := db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, *oldJobID); err != nil {
					t.Fatal(err)
				}
			}
			if test.nullJob {
				if _, err := db.ExecContext(ctx, `UPDATE operation SET river_job_id=NULL WHERE id=?`, op.ID); err != nil {
					t.Fatal(err)
				}
				oldJobID = nil
			}
			if test.wantRestore {
				insertErr := errors.New("injected replacement insertion failure")
				repo.SetRiverInserter(&cleanupAcceptanceInserter{err: insertErr})
				if restored, err := repo.RestoreMissingSourceAnalysisArtifactCleanupDelivery(ctx, op.ID, op.Attempt, oldJobID); restored || !errors.Is(err, insertErr) {
					t.Fatalf("restore with failing insert = %t, %v", restored, err)
				}
				current, err := repo.GetOperation(ctx, op.ID)
				if err != nil || current.Attempt != op.Attempt || !sameOptionalInt64(current.RiverJobID, oldJobID) {
					t.Fatalf("insertion failure changed the fence: %+v, %v", current, err)
				}
				repo.SetRiverInserter(workClient)
			}
			restored, err := repo.RestoreMissingSourceAnalysisArtifactCleanupDelivery(ctx, op.ID, op.Attempt, oldJobID)
			if err != nil || restored != test.wantRestore {
				t.Fatalf("restore = %t, %v, want %t", restored, err, test.wantRestore)
			}
			current, err := repo.GetOperation(ctx, op.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !test.wantRestore {
				if current.Attempt != op.Attempt || !sameOptionalInt64(current.RiverJobID, oldJobID) {
					t.Fatalf("unsafe replacement changed the fence: %+v", current)
				}
				if test.wantTerminal {
					if err := repo.RecoverTerminalSourceAnalysisArtifactCleanupDeliveries(ctx, *oldJobID); err != nil {
						t.Fatalf("settle exhausted staged cleanup: %v", err)
					}
					failed, err := repo.GetOperation(ctx, op.ID)
					if err != nil || failed.State != "failed" || failed.SafeError == nil || !sameOptionalInt64(failed.RiverJobID, oldJobID) {
						t.Fatalf("terminal settlement failed to retain the delivery and safe reason: %+v, %v", failed, err)
					}
					var state string
					if err := db.NewRaw(`SELECT state FROM source_analysis_artifact WHERE id=?`, artifactID).Scan(ctx, &state); err != nil ||
						state != SourceAnalysisArtifactCleanupEligible {
						t.Fatalf("terminal settlement inferred an unlink for an unstarted artifact: %s, %v", state, err)
					}
				}
				return
			}
			if current.Attempt != op.Attempt+1 || current.RiverJobID == nil || sameOptionalInt64(current.RiverJobID, oldJobID) {
				t.Fatalf("replacement did not change the delivery fence: %+v", current)
			}
			ids, err := decodeCleanupArtifactIDs(current.InputSnapshot)
			if err != nil || len(ids) != 1 || ids[0] != artifactID {
				t.Fatalf("replacement changed the confirmed artifact IDs: %v, %v", ids, err)
			}
			var validJob bool
			err = db.NewRaw(`SELECT EXISTS (
				SELECT 1 FROM river_job WHERE id=? AND kind=? AND queue=? AND max_attempts=1
				AND args=jsonb_build_object('operation_id',?::text))`,
				*current.RiverJobID, SourceAnalysisArtifactCleanupJobKind, MaintenanceQueue, op.ID).Scan(ctx, &validJob)
			if err != nil || !validJob {
				t.Fatalf("replacement River job must be bound to the same operation: %t, %v", validJob, err)
			}
			if restored, err := repo.RestoreMissingSourceAnalysisArtifactCleanupDelivery(ctx, op.ID, op.Attempt, oldJobID); err != nil || restored {
				t.Fatalf("redelivery with stale fence restored again: %t, %v", restored, err)
			}
		})
	}
}
