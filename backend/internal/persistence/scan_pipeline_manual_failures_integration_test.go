//go:build integration

package persistence_test

import (
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestScanPipelineManualFailuresArePositionSpecificAndFrozen(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	inventory := persistence.NewSourceInventoryRepository(db)
	root := createInventoryRoot(t, ctx, inventory, "/srv/pipeline-publication-manual")
	scan := newSourceScanOperation(t, ctx, db, root, "running")
	if err := inventory.FinishSourceScanDelivery(ctx, scan.ID, scan.Attempt, *scan.RiverJobID, "succeeded", "finished", ""); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	group, matching := uuid.New(), uuid.New()
	exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
		VALUES(?,'matching_evaluation_v1','succeeded','finished','{}',clock_timestamp())`, matching)
	exec(`INSERT INTO scan_pipeline_match_request VALUES(?,?,?,1,false)`, scan.ID, scan.Attempt, group)
	exec(`INSERT INTO scan_pipeline_match_admission(group_id,generation,run_id,acknowledged_at)
		VALUES(?,1,?,clock_timestamp())`, group, matching)

	releaseID := uuid.New()
	var want []persistence.ScanPipelinePublicationManualFailure
	for i := 1; i <= 12; i++ {
		applyID, positionID := uuid.New(), uuid.UUID{15: byte(i)}
		reason := persistence.ScanPipelineAutomaticAlbumManualSourceRequired
		if i%2 == 0 {
			reason = persistence.ScanPipelineAutomaticAlbumManualLyricsRequired
		}
		if i == 12 {
			positionID, reason = want[0].PositionID, want[0].Reason
		}
		exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
			VALUES(?,'matching_apply_v1','succeeded','applied','{}',clock_timestamp())`, applyID)
		exec(`INSERT INTO scan_pipeline_publication(parent_operation_id,operation_id) VALUES(?,?)`, matching, applyID)
		exec(`INSERT INTO scan_pipeline_album(apply_operation_id,job_id,completed_at,manual_failure_reason,manual_failure_release_id,manual_failure_position_id)
			VALUES(?,1,clock_timestamp(),?,?,?)`, applyID, reason, releaseID, positionID)
		if i <= 10 {
			want = append(want, persistence.ScanPipelinePublicationManualFailure{Reason: reason, ReleaseID: releaseID, PositionID: positionID})
		}
	}
	status, err := inventory.ReadScanPipelineStatus(ctx, scan.ID, scan.Attempt)
	if err != nil || status.FinishedAt == nil || status.Publication.ManualRequired != 11 || status.Publication.TerminalErrors != 0 ||
		len(status.ArtworkFailures) != 0 || len(status.LyricsFailures) != 0 ||
		!status.ManualFailuresTruncated || !slices.Equal(status.ManualFailures, want) {
		t.Fatalf("scan publication manual findings: %+v, %v", status, err)
	}
	exec(`DELETE FROM scan_pipeline_album`)
	frozen, err := inventory.ReadScanPipelineStatusReadOnly(ctx, scan.ID, scan.Attempt)
	if err != nil || !frozen.ManualFailuresTruncated || !slices.Equal(frozen.ManualFailures, want) {
		t.Fatalf("finished scan lost manual review details: %+v, %v", frozen, err)
	}
}
