//go:build integration

package jobs

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

// Hold the same source mutation gate as a repair while its new facts are
// uncommitted. PostgreSQL's blocking graph proves settlement has reached that
// gate before the repair commits; merely starting a goroutine would not.
func verifyOverlappingManualSettlementSeesSourceRepair(
	t *testing.T, parent context.Context, fixture analysisDispatchFixture,
	publications *service.LibraryPublications, decision *service.AutomaticAlbumManualDecision,
	associationID uuid.UUID, metadataID *uuid.UUID, selected bool, policy string, oldJobID int64,
) {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	db := fixture.database
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	var repairPID int
	if err := tx.NewRaw(`SELECT pg_backend_pid()`).Scan(ctx, &repairPID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(?, ?)`, 0x4d545256, 4); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE track_source SET source_metadata_result_id=?,selected=true,decision_method='manual',policy_version=NULL WHERE id=?`, metadataID, associationID); err != nil {
		t.Fatal(err)
	}
	type result struct {
		settled bool
		err     error
	}
	done := make(chan result, 1)
	go func() {
		settled, err := publications.SettleAutomaticAlbumManualDecision(ctx, decision)
		done <- result{settled, err}
	}()
	for {
		var blocked bool
		err := db.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM pg_stat_activity
			WHERE ? = ANY(pg_blocking_pids(pid))
			  AND query LIKE '%pg_advisory_xact_lock%'
		)`, repairPID).Scan(ctx, &blocked)
		if err != nil {
			t.Fatalf("observe settlement waiting for repair: %v", err)
		}
		if blocked {
			break
		}
		select {
		case got := <-done:
			t.Fatalf("settlement returned before waiting for repair: settled=%t err=%v", got.settled, got.err)
		case <-ctx.Done():
			t.Fatalf("settlement did not wait for repair: %v", ctx.Err())
		default:
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		if got.err != nil || got.settled {
			t.Fatalf("settlement ignored committed source repair: settled=%t err=%v", got.settled, got.err)
		}
	case <-ctx.Done():
		t.Fatalf("settlement did not finish: %v", ctx.Err())
	}
	var wake int64
	if err := db.NewRaw(`SELECT job.id FROM scan_pipeline_album album JOIN river_job job ON job.id=album.job_id
		WHERE album.apply_operation_id=? AND album.completed_at IS NULL AND NOT album.failed
		AND album.manual_failure_reason IS NULL AND album.manual_failure_release_id IS NULL
		AND album.manual_failure_position_id IS NULL AND job.kind=? AND job.args->>'delivery'=?`,
		decision.Request.ApplyOperationID, (persistence.PublicationAutoAlbumArgs{}).Kind(), decision.Request.Delivery.String()).Scan(ctx, &wake); err != nil || wake == oldJobID {
		t.Fatalf("repair did not preserve the grant and enqueue a fresh wake: job=%d err=%v", wake, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE scan_pipeline_album SET job_id=? WHERE apply_operation_id=?`, oldJobID, decision.Request.ApplyOperationID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, wake); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE track_source SET source_metadata_result_id=NULL,selected=?,decision_method='automatic',policy_version=? WHERE id=?`, selected, policy, associationID); err != nil {
		t.Fatal(err)
	}
}
