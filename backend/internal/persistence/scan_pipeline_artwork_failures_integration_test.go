//go:build integration

package persistence_test

import (
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestScanPipelineArtworkFailureDetailsAreDistinctBoundedAndFrozen(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	inventory := persistence.NewSourceInventoryRepository(db)
	root := createInventoryRoot(t, ctx, inventory, "/srv/pipeline-artwork")
	scan := newSourceScanOperation(t, ctx, db, root, "running")
	if err := inventory.FinishSourceScanDelivery(ctx, scan.ID, scan.Attempt, *scan.RiverJobID, "succeeded", "finished", ""); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.NewRaw(query, args...).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	group, matching := uuid.New(), uuid.New()
	exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
		VALUES(?,'matching_evaluation_v1','succeeded','finished','{}',clock_timestamp())`, matching)
	exec(`INSERT INTO scan_pipeline_match_request VALUES(?,?,?,1,false)`, scan.ID, scan.Attempt, group)
	exec(`INSERT INTO scan_pipeline_match_admission(group_id,generation,run_id,acknowledged_at)
		VALUES(?,1,?,clock_timestamp())`, group, matching)

	reason := persistence.ScanPipelineAutomaticAlbumCoverUnavailable
	var want []persistence.ScanPipelineArtworkFailure
	for i := 1; i <= 12; i++ {
		apply := uuid.New()
		release := uuid.UUID{15: byte(i)}
		if i == 12 {
			release = want[0].ReleaseID // Another grant for the first release.
		}
		exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
			VALUES(?,'matching_apply_v1','succeeded','applied','{}',clock_timestamp())`, apply)
		exec(`INSERT INTO scan_pipeline_publication(parent_operation_id,operation_id) VALUES(?,?)`, matching, apply)
		exec(`INSERT INTO scan_pipeline_album(apply_operation_id,job_id,completed_at,failed,artwork_failure_reason,artwork_failure_release_id)
			VALUES(?,1,clock_timestamp(),true,?,?)`, apply, reason, release)
		if i <= 10 {
			want = append(want, persistence.ScanPipelineArtworkFailure{Reason: reason, ReleaseID: release})
		}
	}
	before, err := inventory.ReadScanPipelineStatusReadOnly(ctx, scan.ID, scan.Attempt)
	if err != nil || before.Publication.TerminalErrors != 12 || before.Matching.TerminalErrors != 0 ||
		before.FinishedAt == nil || !before.ArtworkFailuresTruncated || !slices.Equal(before.ArtworkFailures, want) {
		t.Fatalf("scan artwork failure details: %+v; err=%v", before, err)
	}
	if _, err := inventory.ReadScanPipelineStatus(ctx, scan.ID, scan.Attempt); err != nil {
		t.Fatal(err)
	}
	exec(`DELETE FROM scan_pipeline_album`)
	frozen, err := inventory.ReadScanPipelineStatusReadOnly(ctx, scan.ID, scan.Attempt)
	if err != nil || !frozen.ArtworkFailuresTruncated || !slices.Equal(frozen.ArtworkFailures, want) {
		t.Fatalf("finished scan lost artwork failure details: %+v; err=%v", frozen, err)
	}
}
