//go:build integration

package jobs

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// Keep a real second source-analysis delivery scheduled while the first
// folder's matching and publication workers are driven explicitly.
func prepareIndependentPendingAnalysis(t *testing.T, ctx context.Context, fixture analysisDispatchFixture) func() {
	t.Helper()
	writeScanDispatchFile(t, filepath.Join(fixture.source, "other", "track.flac"), "other audio")
	location := registerAnalysisDispatchLocation(t, ctx, fixture.database, fixture.root, "other/track.flac", 1)
	work := persistence.SourceAnalysisWork{
		ID: uuid.New(), LocationID: location.ID, SourceRootID: fixture.root.ID,
		ConfiguredPath: fixture.root.ConfiguredPath, InventoryPath: fixture.root.ConfiguredPath,
		RelativePath: location.RelativePath, SizeBytes: location.SizeBytes, Mtime: location.Mtime,
		OriginScanOperationID: uuid.New(),
	}
	if err := fixture.inventory.StoreSourceAnalysisWork(ctx, &work, []persistence.SourceAnalysisStepInput{
		{Step: persistence.SourceStepSHA256, State: "pending"},
		{Step: persistence.SourceStepProbe, State: "pending"},
		{Step: persistence.SourceStepFingerprint, State: "not_requested"},
	}); err != nil {
		t.Fatal(err)
	}
	other := fixture
	other.track, other.work, other.metadataStep = location, work, false
	other.fpcalcID = uuid.Nil
	op := other.startScheduled(t, ctx)
	return func() {
		t.Helper()
		var state, jobState string
		var pending int
		err := fixture.database.NewRaw(`SELECT operation.state,job.state,
			(SELECT count(*) FROM source_analysis_step WHERE work_id=? AND state IN ('pending','queued','running'))
			FROM operation JOIN river_job job ON job.id=operation.river_job_id
			WHERE operation.id=?`, work.ID, op.ID).Scan(ctx, &state, &jobState, &pending)
		if err != nil || state != "queued" || jobState != "scheduled" || pending == 0 {
			t.Fatalf("other folder analysis operation=%s job=%s pending steps=%d err=%v", state, jobState, pending, err)
		}
	}
}
