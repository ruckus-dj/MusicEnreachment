//go:build integration

package persistence

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestSourceAnalysisOwnershipChecksBeforeCommit(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	rootID, locationID, workID, operationID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewRaw(`INSERT INTO source_root(id,configured_path,display_name,processing_mode)
			VALUES (?,'/source','Source','in_place')`, rootID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO source_location(id,source_root_id,relative_path,size_bytes,mtime,last_seen_scan_generation,probe_status)
			VALUES (?,?,'track.flac',1,now(),1,'audio')`, locationID, rootID).Exec(ctx); err != nil {
			return err
		}
		insertWork := func(id uuid.UUID) error {
			_, err := tx.NewRaw(`INSERT INTO source_analysis_work(id,location_id,source_root_id,configured_path,inventory_path,relative_path,size_bytes,mtime,origin_scan_operation_id,current_location_id)
				VALUES (?,?,?,'/source','/source','track.flac',1,now(),?,?)`, id, locationID, rootID, uuid.New(), locationID).Exec(ctx)
			return err
		}
		retiredWorkID := uuid.New()
		if err := insertWork(retiredWorkID); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`UPDATE source_analysis_work SET current_location_id=NULL WHERE id=?`, retiredWorkID).Exec(ctx); err != nil {
			return err
		}
		if err := insertWork(workID); err != nil {
			return err
		}
		snapshot := `{"schema_version":1,"mode":"batch","work_ids":["` + workID.String() +
			`"],"selected_steps":[{"work_id":"` + workID.String() + `","step":"sha256"}],"rerun_target":false}`
		if _, err := tx.NewRaw(`INSERT INTO operation(id,kind,state,stage,input_snapshot,attempt,river_job_id,source_analysis_mode,target_source_root_id)
			VALUES (?,'analyze_source','queued','queued',?::jsonb,1,1,'batch',?)`, operationID, snapshot, rootID).Exec(ctx); err != nil {
			return err
		}
		if err := insertSourceAnalysisWorkHolds(ctx, tx, []sourceAnalysisWorkHold{{operationID: operationID, workID: retiredWorkID}}); !errors.Is(err, ErrSourceAnalysisStale) {
			t.Fatalf("hold detached work: %v, want stale", err)
		}
		if err := insertSourceAnalysisWorkHolds(ctx, tx, []sourceAnalysisWorkHold{{operationID: operationID, workID: workID}}); err != nil {
			return err
		}
		if err := validateSourceAnalysisOwnership(ctx, tx, operationID); err != nil {
			return err
		}
		// Revocation can race settlement. Only the unrelated, unheld work
		// may disappear, even before the held step has claimed execution.
		if _, err := tx.ExecContext(ctx, `UPDATE source_analysis_work SET invalidated_at=now(),current_location_id=NULL WHERE id=?`, workID); err != nil {
			return err
		}
		if n, err := retireDetachedSourceAnalysis(ctx, tx, rootID, 0); err != nil || n != 1 {
			t.Fatalf("retire with active analysis: count=%d err=%v", n, err)
		}
		if err := validateSourceAnalysisOwnership(ctx, tx, operationID); err != nil {
			return err
		}
		intent, err := DecodeSourceAnalysisOperationSnapshot([]byte(snapshot))
		if err != nil {
			return err
		}
		input, err := ProjectSourceAnalysisStepSnapshot(intent, workID, SourceStepProbe)
		if err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO source_analysis_step(work_id,step,state,input_snapshot,execution_operation_id,execution_operation_attempt,execution_job_id)
			VALUES (?,'probe','queued',?::jsonb,?,1,1)`, workID, input, operationID).Exec(ctx); err != nil {
			return err
		}
		return validateSourceAnalysisOwnership(ctx, tx, operationID)
	})
	if err == nil || !strings.Contains(err.Error(), "has inconsistent holds or step execution") {
		t.Fatalf("reject execution outside pinned step before commit: %v", err)
	}
	var persisted int
	if err := db.NewRaw(`SELECT count(*) FROM operation WHERE id=?`, operationID).Scan(ctx, &persisted); err != nil || persisted != 0 {
		t.Fatalf("invalid ownership persisted %d operations: %v", persisted, err)
	}
}
