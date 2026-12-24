//go:build integration

package jobs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

// Pause after the classifier receives the unrepaired snapshot. The source
// repair must commit before that classifier releases its old decision.
func verifyOverlappingManualSettlementSeesSourceRepair(
	t *testing.T, parent context.Context, fixture analysisDispatchFixture,
	client persistence.RiverInserter, decision *service.AutomaticAlbumManualDecision,
	associationID uuid.UUID, metadataID *uuid.UUID, selected bool, origin string, oldJobID int64,
) {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	db := fixture.database
	type result struct {
		settled bool
		err     error
	}
	done := make(chan result, 1)
	classifying := make(chan struct{})
	resume := make(chan struct{})
	go func() {
		settled, err := fixture.setup.SettleAutomaticAlbumManualReview(ctx, decision.Request, decision.Failure,
			func(snapshot *persistence.LibraryFirstPublicationContext, _ map[string]string) (persistence.ScanPipelinePublicationManualReason, error) {
				for _, source := range snapshot.Sources {
					if source.AssociationID != associationID || source.AnalysedMetadata != nil {
						continue
					}
					close(classifying)
					select {
					case <-resume:
						return decision.Failure.Reason, nil
					case <-ctx.Done():
						return "", ctx.Err()
					}
				}
				return "", errors.New("classifier did not receive the unrepaired source")
			}, client)
		done <- result{settled, err}
	}()
	select {
	case <-classifying:
	case got := <-done:
		t.Fatalf("settlement did not reach the classifier: %+v", got)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	repairCtx, stopRepair := context.WithTimeout(ctx, 5*time.Second)
	defer stopRepair()
	var repaired uuid.UUID
	if err := db.NewRaw(`UPDATE track_source SET source_metadata_result_id=?,selected=true,decision_method='manual',decision_origin=NULL
		WHERE id=? RETURNING id`, metadataID, associationID).Scan(repairCtx, &repaired); err != nil || repaired != associationID {
		t.Fatalf("repair could not commit while classification was paused: %s, %v", repaired, err)
	}
	close(resume)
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
	AND album.manual_failure_position_id IS NULL AND job.kind=? AND job.args->>'apply_operation_id'=album.apply_operation_id::text
	AND job.args->>'delivery'=?
	AND EXISTS (SELECT 1 FROM publication_automatic_album grant_row
		WHERE grant_row.apply_operation_id=album.apply_operation_id AND grant_row.album_delivery=?)
	AND NOT EXISTS (SELECT 1 FROM automatic_publication_outcome outcome
		WHERE outcome.apply_operation_id=album.apply_operation_id AND outcome.position_id=?)
	AND EXISTS (SELECT 1 FROM track_source WHERE id=? AND source_metadata_result_id=? AND selected AND decision_method='manual')`,
		decision.Request.ApplyOperationID, (persistence.PublicationAutoAlbumArgs{}).Kind(), decision.Request.Delivery.String(),
		decision.Request.Delivery, decision.Failure.PositionID, associationID, metadataID).Scan(ctx, &wake); err != nil || wake == oldJobID {
		t.Fatalf("repair did not preserve the grant and enqueue a fresh wake: job=%d err=%v", wake, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE scan_pipeline_album SET job_id=? WHERE apply_operation_id=?`, oldJobID, decision.Request.ApplyOperationID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, wake); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE track_source SET source_metadata_result_id=NULL,selected=?,decision_method='automatic',decision_origin=? WHERE id=?`, selected, origin, associationID); err != nil {
		t.Fatal(err)
	}
}
