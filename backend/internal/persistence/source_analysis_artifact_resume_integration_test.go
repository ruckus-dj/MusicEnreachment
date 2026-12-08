//go:build integration

package persistence_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

var errResumeInsert = errors.New("injected cleanup insert failure")

type failResumeAfterInsert struct{ persistence.RiverInserter }

func (i failResumeAfterInsert) InsertTx(ctx context.Context, tx *sql.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	if _, err := i.RiverInserter.InsertTx(ctx, tx, args, opts); err != nil {
		return nil, err
	}
	return nil, errResumeInsert
}

func TestSourceAnalysisArtifactResumeTransactionalPostgreSQL(t *testing.T) {
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	for _, mode := range []string{"settle", "recover"} {
		for _, fail := range []bool{false, true} {
			name := mode
			if fail {
				name += "_insert_rollback"
			}
			t.Run(name, func(t *testing.T) {
				target := prepareArtifactRetirement(t, db)
				other := prepareArtifactRetirement(t, db)
				// The other work has an active hold even without a borrower. It
				// must not be retired by the target's release.
				if _, err := db.ExecContext(ctx, `UPDATE source_analysis_work_artifact_binding SET borrower_operation_id=NULL, borrower_operation_attempt=NULL, borrower_job_id=NULL WHERE work_id=?`, other.work.ID); err != nil {
					t.Fatal(err)
				}
				if mode == "recover" {
					if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='completed',finalized_at=now() WHERE id=?`, target.fence.JobID); err != nil {
						t.Fatal(err)
					}
				}
				client := target.client
				if fail {
					client = failResumeAfterInsert{client}
				}
				target.repository.SetRiverInserter(client)
				delivery := persistence.SourceAnalysisOperationDelivery{Attempt: target.fence.OperationAttempt, JobID: target.fence.JobID}
				var err error
				if mode == "settle" {
					err = target.repository.SettleNormalizedSourceAnalysisDelivery(ctx, target.fence.OperationID, delivery, "failed", "analysis", "failed")
				} else {
					err = target.repository.RecoverNormalizedSourceAnalysisDelivery(ctx, target.fence.OperationID, delivery, "interrupted")
				}
				if fail && !errors.Is(err, errResumeInsert) {
					t.Fatalf("release error = %v, want injected insert failure", err)
				}
				if !fail && err != nil {
					t.Fatalf("release delivery: %v", err)
				}
				var state, operationState string
				var bindings, holds int
				if err := db.NewRaw(`SELECT state FROM source_analysis_artifact WHERE id=?`, target.artifactID).Scan(ctx, &state); err != nil {
					t.Fatal(err)
				}
				if err := db.NewRaw(`SELECT state FROM operation WHERE id=?`, target.fence.OperationID).Scan(ctx, &operationState); err != nil {
					t.Fatal(err)
				}
				if err := db.NewRaw(`SELECT count(*) FROM source_analysis_work_artifact_binding WHERE work_id=? AND borrower_operation_id=? AND borrower_operation_attempt=? AND borrower_job_id=?`, target.work.ID, target.fence.OperationID, target.fence.OperationAttempt, target.fence.JobID).Scan(ctx, &bindings); err != nil {
					t.Fatal(err)
				}
				if err := db.NewRaw(`SELECT count(*) FROM operation_source_work_hold WHERE operation_id=? AND work_id=?`, target.fence.OperationID, target.work.ID).Scan(ctx, &holds); err != nil {
					t.Fatal(err)
				}
				if fail {
					if state != "ready" || operationState != "running" || bindings != 1 || holds != 1 {
						t.Fatalf("rollback state=%s operation=%s borrower=%d hold=%d", state, operationState, bindings, holds)
					}
				} else if state != "cleanup_eligible" || operationState != "failed" || bindings != 0 || holds != 0 {
					t.Fatalf("released state=%s operation=%s borrower=%d hold=%d", state, operationState, bindings, holds)
				}
				var otherState string
				var otherBinding int
				if err := db.NewRaw(`SELECT state FROM source_analysis_artifact WHERE id=?`, other.artifactID).Scan(ctx, &otherState); err != nil {
					t.Fatal(err)
				}
				if err := db.NewRaw(`SELECT count(*) FROM source_analysis_work_artifact_binding WHERE work_id=?`, other.work.ID).Scan(ctx, &otherBinding); err != nil {
					t.Fatal(err)
				}
				if otherState != "ready" || otherBinding != 1 {
					t.Fatalf("held unrelated artifact state=%s binding=%d", otherState, otherBinding)
				}
				var count int
				if err := db.NewRaw(`SELECT count(*) FROM operation WHERE kind=? AND input_snapshot->'artifact_ids' @> ?::jsonb`, persistence.SourceAnalysisArtifactCleanupOperationKind, `["`+target.artifactID.String()+`"]`).Scan(ctx, &count); err != nil {
					t.Fatal(err)
				}
				if fail {
					if count != 0 {
						t.Fatalf("rolled-back cleanup operations = %d", count)
					}
					return
				}
				if count != 1 {
					t.Fatalf("cleanup operations containing target = %d", count)
				}
				var snapshot []byte
				var jobKind, queue, jobState string
				var attempt, maxAttempts int
				if err := db.NewRaw(`SELECT o.input_snapshot, o.attempt, j.kind, j.queue, j.state, j.max_attempts
					FROM operation o JOIN river_job j ON j.id=o.river_job_id
					WHERE o.kind=? AND o.input_snapshot->'artifact_ids' @> ?::jsonb`,
					persistence.SourceAnalysisArtifactCleanupOperationKind, `["`+target.artifactID.String()+`"]`).Scan(ctx, &snapshot, &attempt, &jobKind, &queue, &jobState, &maxAttempts); err != nil {
					t.Fatal(err)
				}
				var decoded struct {
					ArtifactIDs []uuid.UUID `json:"artifact_ids"`
				}
				if err := json.Unmarshal(snapshot, &decoded); err != nil {
					t.Fatal(err)
				}
				if len(decoded.ArtifactIDs) != 1 || decoded.ArtifactIDs[0] != target.artifactID || attempt != 1 || jobKind != persistence.SourceAnalysisArtifactCleanupJobKind || queue != persistence.MaintenanceQueue || jobState != "available" || maxAttempts != 1 {
					t.Fatalf("unexpected cleanup snapshot/job: ids=%v attempt=%d kind=%s queue=%s state=%s max=%d", decoded.ArtifactIDs, attempt, jobKind, queue, jobState, maxAttempts)
				}
			})
		}
	}
}

func TestSourceAnalysisArtifactResumePreservesActiveWorkPostgreSQL(t *testing.T) {
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	borrowed := prepareArtifactRetirement(t, db)
	held := prepareArtifactRetirement(t, db)
	if _, err := db.ExecContext(ctx, `UPDATE source_analysis_work_artifact_binding SET borrower_operation_id=NULL, borrower_operation_attempt=NULL, borrower_job_id=NULL WHERE work_id=?`, held.work.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := persistence.AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		if err := persistence.LockSourceAnalysisArtifactCleanupReservationsTx(ctx, tx); err != nil {
			return err
		}
		return persistence.ResumeSourceAnalysisArtifactCleanupTx(ctx, tx, []uuid.UUID{borrowed.work.ID, held.work.ID}, borrowed.client)
	}); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		fixture artifactRetirementFixture
		hold    int
	}{{borrowed, 1}, {held, 1}} {
		fixture := test.fixture
		var state string
		var binding, hold int
		if err := db.NewRaw(`SELECT state FROM source_analysis_artifact WHERE id=?`, fixture.artifactID).Scan(ctx, &state); err != nil {
			t.Fatal(err)
		}
		if err := db.NewRaw(`SELECT count(*) FROM source_analysis_work_artifact_binding WHERE work_id=?`, fixture.work.ID).Scan(ctx, &binding); err != nil {
			t.Fatal(err)
		}
		if err := db.NewRaw(`SELECT count(*) FROM operation_source_work_hold WHERE work_id=?`, fixture.work.ID).Scan(ctx, &hold); err != nil {
			t.Fatal(err)
		}
		if state != "ready" || binding != 1 || hold != test.hold {
			t.Fatalf("active work %s: state=%s binding=%d hold=%d", fixture.work.ID, state, binding, hold)
		}
	}
	var borrower uuid.UUID
	if err := db.NewRaw(`SELECT borrower_operation_id FROM source_analysis_work_artifact_binding WHERE work_id=?`, borrowed.work.ID).Scan(ctx, &borrower); err != nil {
		t.Fatal(err)
	}
	if borrower != borrowed.fence.OperationID {
		t.Fatalf("borrower = %s, want %s", borrower, borrowed.fence.OperationID)
	}
	var count int
	if err := db.NewRaw(`SELECT count(*) FROM operation WHERE kind=?`, persistence.SourceAnalysisArtifactCleanupOperationKind).Scan(ctx, &count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("created %d cleanup operations for active work", count)
	}
}
