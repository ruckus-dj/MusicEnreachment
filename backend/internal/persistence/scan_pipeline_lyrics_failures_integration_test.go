//go:build integration

package persistence_test

import (
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestScanPipelineLyricsFailuresAreDistinctBoundedAndFrozen(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	inventory := persistence.NewSourceInventoryRepository(db)
	root := createInventoryRoot(t, ctx, inventory, "/srv/pipeline-lyrics")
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

	var want []persistence.ScanPipelineLyricsFailure
	for i := 1; i <= 12; i++ {
		apply, release := uuid.New(), uuid.UUID{15: byte(i)}
		if i == 12 {
			release = want[0].ReleaseID // An additional failed request for the same release.
		}
		exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
			VALUES(?,'matching_apply_v1','succeeded','applied','{}',clock_timestamp())`, apply)
		exec(`INSERT INTO scan_pipeline_publication(parent_operation_id,operation_id) VALUES(?,?)`, matching, apply)
		exec(`INSERT INTO scan_pipeline_album(apply_operation_id,job_id,completed_at,failed,lyrics_failure_release_id)
			VALUES(?,1,clock_timestamp(),true,?)`, apply, release)
		if i <= 10 {
			want = append(want, persistence.ScanPipelineLyricsFailure{Reason: persistence.ScanPipelineAutomaticAlbumLyricsUnavailable, ReleaseID: release})
		}
	}
	status, err := inventory.ReadScanPipelineStatus(ctx, scan.ID, scan.Attempt)
	if err != nil || status.FinishedAt == nil || status.Publication.TerminalErrors != 12 || len(status.ArtworkFailures) != 0 ||
		!status.LyricsFailuresTruncated || !slices.Equal(status.LyricsFailures, want) {
		t.Fatalf("scan lyrics failures: %+v, %v", status, err)
	}
	exec(`DELETE FROM scan_pipeline_album`)
	frozen, err := inventory.ReadScanPipelineStatusReadOnly(ctx, scan.ID, scan.Attempt)
	if err != nil || !frozen.LyricsFailuresTruncated || !slices.Equal(frozen.LyricsFailures, want) {
		t.Fatalf("finished scan lost lyrics failure details: %+v, %v", frozen, err)
	}
}
