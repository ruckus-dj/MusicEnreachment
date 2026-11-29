//go:build integration

package persistence_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/testpostgres"
	"github.com/uptrace/bun"
)

func TestScanPipelineWaitsForMatchingFollowupAndScheduledPublication(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	inventory := persistence.NewSourceInventoryRepository(db)
	root := createInventoryRoot(t, ctx, inventory, "/srv/pipeline-followup")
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
	status := func() persistence.ScanPipelineStatus {
		t.Helper()
		got, err := inventory.ReadScanPipelineStatus(ctx, scan.ID, scan.Attempt)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	group, original, fallback := uuid.New(), uuid.New(), uuid.New()
	exec(`INSERT INTO incoming_matching_generation(group_id,requested_generation) VALUES(?,1)`, group)
	exec(`INSERT INTO scan_pipeline_match_request VALUES(?,?,?,1,false)`, scan.ID, scan.Attempt, group)
	if got := status(); got.FinishedAt != nil || got.Matching.Pending != 1 {
		t.Fatalf("unconsumed matching signal must keep the run open: %+v", got)
	}

	exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot)
		VALUES(?,'matching_evaluation_v1','running','waiting_provider','{}')`, original)
	exec(`INSERT INTO scan_pipeline_match_admission(group_id,generation,run_id) VALUES(?,1,?)`, group, original)
	if err := inventory.AcknowledgeCurrentRequest(ctx, group, 1); err != nil {
		t.Fatal(err)
	}
	if got := status(); got.FinishedAt != nil || got.Matching.Pending != 1 {
		t.Fatalf("provider wait must keep the run open after acknowledgement: %+v", got)
	}

	exec(`UPDATE operation SET state='failed',stage='failed',safe_error='Provider unavailable',
		finished_at=clock_timestamp() WHERE id=?`, original)
	exec(`UPDATE incoming_matching_generation SET requested_generation=2 WHERE group_id=?`, group)
	exec(`INSERT INTO scan_pipeline_match_followup VALUES(?,?,2)`, original, group)
	if got := status(); got.FinishedAt != nil || got.Matching.Pending != 1 || got.Matching.TerminalErrors != 1 {
		t.Fatalf("a terminal matching error must not hide its automatic fallback: %+v", got)
	}

	exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
		VALUES(?,'matching_evaluation_v1','succeeded','local_fallback_applied','{}',clock_timestamp())`, fallback)
	exec(`INSERT INTO scan_pipeline_match_admission(group_id,generation,run_id) VALUES(?,2,?)`, group, fallback)
	if err := inventory.AcknowledgeCurrentRequest(ctx, group, 2); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO scan_pipeline_match_review VALUES(?,?)`, fallback, group)
	var jobID int64
	if err := db.NewRaw(`INSERT INTO river_job(kind,args,state,scheduled_at)
		VALUES('publication_auto_album_v1','{}','scheduled',clock_timestamp()+interval '15 min')
		RETURNING id`).Scan(ctx, &jobID); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO scan_pipeline_album(apply_operation_id,job_id) VALUES(?,?)`, fallback, jobID)
	if got := status(); got.FinishedAt != nil || got.Matching.ManualRequired != 1 || got.Publication.Pending != 1 {
		t.Fatalf("manual review is visible, but deferred automatic publication keeps the run open: %+v", got)
	}

	release, track, position, artist := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	var publication uuid.UUID
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		for _, row := range []struct {
			query string
			args  []any
		}{
			{`INSERT INTO local_release(id,title) VALUES(?,'Scan pipeline')`, []any{release}},
			{`INSERT INTO local_track(id,title) VALUES(?,'Track')`, []any{track}},
			{`INSERT INTO release_track(id,release_id,track_id,position) VALUES(?,?,?,0)`, []any{position, release, track}},
			{`INSERT INTO local_artist(id,name) VALUES(?,'Artist')`, []any{artist}},
			{`INSERT INTO release_artist(release_id,position,artist_id,name) VALUES(?,0,?,'Artist')`, []any{release, artist}},
		} {
			if _, err := tx.NewRaw(row.query, row.args...).Exec(ctx); err != nil {
				return err
			}
		}
		var epoch uuid.UUID
		if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton`).Scan(ctx, &epoch); err != nil {
			return err
		}
		manager := persistence.NewSetupManagerRepository(db)
		if err := manager.RequestPublicationReconciliationWith(ctx, tx, epoch, []uuid.UUID{position}, []string{"automatic_matching"}); err != nil {
			return err
		}
		return tx.NewRaw(`SELECT operation_id FROM publication_reconciliation_event WHERE position_id=?`, position).Scan(ctx, &publication)
	}); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO scan_pipeline_publication VALUES(?,?)`, fallback, publication)
	exec(`UPDATE scan_pipeline_album SET completed_at=clock_timestamp() WHERE apply_operation_id=?`, fallback)
	if got := status(); got.FinishedAt != nil || got.Publication.Pending != 1 {
		t.Fatalf("consumed album request must not hide its actual publication: %+v", got)
	}
	exec(`WITH done AS (
		UPDATE publication_reconciliation_event SET state='completed',completed_at=clock_timestamp()
		WHERE operation_id=? RETURNING operation_id
	) UPDATE operation SET state='failed',stage='waiting',safe_error=?,finished_at=clock_timestamp()
	WHERE id IN (SELECT operation_id FROM done)`, publication, persistence.PublicationReconciliationBusyAttemptReason)
	if got := status(); got.FinishedAt != nil || got.Publication.Pending != 1 {
		t.Fatalf("parked publication must wait for its automatic wake: %+v", got)
	}
	var successor uuid.UUID
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var epoch uuid.UUID
		if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton`).Scan(ctx, &epoch); err != nil {
			return err
		}
		manager := persistence.NewSetupManagerRepository(db)
		if err := manager.RequestPublicationReconciliationWith(ctx, tx, epoch, []uuid.UUID{position}, []string{"source_selection"}); err != nil {
			return err
		}
		return tx.NewRaw(`SELECT operation_id FROM publication_reconciliation_event WHERE position_id=? AND state='pending'`, position).Scan(ctx, &successor)
	}); err != nil {
		t.Fatal(err)
	}
	if got := status(); got.FinishedAt != nil || got.Publication.Pending != 1 {
		t.Fatalf("resuming reconciliation must replace the parked obligation: %+v", got)
	}
	exec(`WITH done AS (
		UPDATE publication_reconciliation_event SET state='completed',completed_at=clock_timestamp()
		WHERE operation_id=? RETURNING operation_id
	) UPDATE operation SET state='succeeded',stage='finished',finished_at=clock_timestamp()
	WHERE id IN (SELECT operation_id FROM done)`, successor)
	finished := status()
	if finished.FinishedAt == nil || finished.Matching.ManualRequired != 1 || finished.Matching.TerminalErrors != 1 || finished.Publication.Pending != 0 {
		t.Fatalf("manual review and terminal errors are not outstanding automatic work: %+v", finished)
	}
	exec(`UPDATE incoming_matching_generation SET requested_generation=3 WHERE group_id=?`, group)
	if got := status(); got.FinishedAt == nil || !got.FinishedAt.Equal(*finished.FinishedAt) || got.Matching.Pending != 0 {
		t.Fatalf("later requests must not reopen the terminal run: %+v", got)
	}
}

func TestScanPipelineAttributesCrossRootGroupAfterRemovingLocalMember(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	inventory := persistence.NewSourceInventoryRepository(db)
	root := createInventoryRoot(t, ctx, inventory, "/srv/grouping-scan")
	foreignRoot := createInventoryRoot(t, ctx, inventory, "/srv/foreign-scan")
	grouping := persistence.NewIncomingGroupingRepository(db)
	mtime := probeMtime()
	scan := func(candidates ...persistence.SourceScanCandidateInput) *persistence.Operation {
		t.Helper()
		op := newSourceScanOperation(t, ctx, db, root, "running")
		if err := inventory.ReplaceSourceScanCandidates(ctx, op.ID, candidates); err != nil {
			t.Fatal(err)
		}
		if err := inventory.ApplySourceEnumeration(ctx, enumerationApply(op, root, nil)); err != nil {
			t.Fatal(err)
		}
		if err := inventory.FinishSourceScanDelivery(ctx, op.ID, op.Attempt, *op.RiverJobID, "succeeded", "finished", ""); err != nil {
			t.Fatal(err)
		}
		return op
	}
	scan(enumerationCandidate("album/a.flac", 42, mtime))
	groupID, unrelatedID, local, foreign, unrelated := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	member := func(id uuid.UUID, root *persistence.SourceRoot, path string) persistence.IncomingGroupingMemberLocation {
		return persistence.IncomingGroupingMemberLocation{
			VariantID: id, RootID: root.ID, WorkID: uuid.New(), LocationID: uuid.New(), ConfiguredPath: root.ConfiguredPath,
			InventoryPath: root.ConfiguredPath, RelativePath: path, SizeBytes: 42, Mtime: mtime,
		}
	}
	crossRoot := persistence.IncomingGroupingGroup{
		ID: groupID, Revision: "with-local-member", Members: []uuid.UUID{local, foreign},
		Locations: []persistence.IncomingGroupingMemberLocation{member(local, root, "album/a.flac"), member(foreign, foreignRoot, "b.flac")},
	}
	other := persistence.IncomingGroupingGroup{
		ID: unrelatedID, Revision: "unchanged", Members: []uuid.UUID{unrelated},
		Locations: []persistence.IncomingGroupingMemberLocation{member(unrelated, foreignRoot, "other/c.flac")},
	}
	refresh := func() {
		t.Helper()
		if err := grouping.Refresh(ctx, func([]persistence.IncomingGroupingCapture, []persistence.IncomingGroupingGroup) ([]persistence.IncomingGroupingGroup, error) {
			return []persistence.IncomingGroupingGroup{crossRoot, other}, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	ackGroup := func() {
		t.Helper()
		requests, err := inventory.ReadPendingCurrentRequests(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, request := range requests {
			if request.GroupID == groupID {
				if err := inventory.AcknowledgeCurrentRequest(ctx, groupID, request.RequestedGeneration); err != nil {
					t.Fatal(err)
				}
				return
			}
		}
		t.Fatal("expected a pending request for the cross-root group")
	}
	refresh()
	ackGroup()
	deletion := scan()
	// Even with the previous generation already consumed, the surviving
	// cross-root group receives a new request due to the removed member.
	ackGroup()
	crossRoot.Revision, crossRoot.Members, crossRoot.Locations = "foreign-only", []uuid.UUID{foreign}, crossRoot.Locations[1:]
	refresh()
	got, err := inventory.ReadScanPipelineStatus(ctx, deletion.ID, deletion.Attempt)
	if err != nil || got.FinishedAt != nil || got.Matching.Pending != 1 {
		t.Fatalf("deletion must own the surviving group's request: %+v, %v", got, err)
	}
	ackGroup()
	got, err = inventory.ReadScanPipelineStatus(ctx, deletion.ID, deletion.Attempt)
	if err != nil || got.FinishedAt == nil || got.Matching.Pending != 0 {
		t.Fatalf("unrelated pending groups must not delay the deletion scan: %+v, %v", got, err)
	}
}

func TestScanPipelineSharesPendingAnalysisAcrossScans(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	inventory := persistence.NewSourceInventoryRepository(db)
	root := createInventoryRoot(t, ctx, inventory, "/srv/pipeline-tracking")
	candidate := enumerationCandidate("track.flac", 50, probeMtime())
	grouping := persistence.NewIncomingGroupingRepository(db)

	scan := func(sha256Enabled bool, candidates ...persistence.SourceScanCandidateInput) *persistence.Operation {
		t.Helper()
		op := newSourceScanOperation(t, ctx, db, root, "running")
		if err := inventory.ReplaceSourceScanCandidates(ctx, op.ID, candidates); err != nil {
			t.Fatal(err)
		}
		apply := enumerationApply(op, root, nil)
		apply.SHA256Enabled = sha256Enabled
		if err := inventory.ApplySourceEnumeration(ctx, apply); err != nil {
			t.Fatal(err)
		}
		if err := inventory.FinishSourceScanDelivery(ctx, op.ID, op.Attempt, *op.RiverJobID, "succeeded", "finished", ""); err != nil {
			t.Fatal(err)
		}
		return op
	}
	status := func(op *persistence.Operation) persistence.ScanPipelineAnalysisStatus {
		t.Helper()
		got, err := inventory.ReadScanPipelineAnalysisStatus(ctx, op.ID, op.Attempt)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	first, second := scan(true, candidate), scan(true, candidate)
	for _, op := range []*persistence.Operation{first, second} {
		got := status(op)
		if got.StartedAt.IsZero() || got.ScanFinishedAt == nil || got.ScanSafeError != nil || !got.GroupingPending || got.Pending != 4 {
			t.Fatalf("unexpected scan pipeline status: %+v", got)
		}
	}
	pending, err := inventory.ListPendingSourceAnalysisWork(ctx, root.ID)
	if err != nil || len(pending) != 1 {
		t.Fatalf("want one pending work shared by both scans, got %v, %v", pending, err)
	}
	applied, err := inventory.FailPendingSourceAnalysisStep(ctx, root.ID, pending[0].Work.ID, persistence.SourceStepProbe, "Retry the probe manually.")
	if err != nil || !applied {
		t.Fatalf("fail shared pending step: applied=%v, err=%v", applied, err)
	}
	for _, op := range []*persistence.Operation{first, second} {
		if got := status(op); got.Failed != 1 || got.Pending != 3 {
			t.Fatalf("terminal step did not settle independently: %+v", got)
		}
	}
	third := scan(true, candidate)
	if got := status(third); got.Pending != 3 || got.Failed != 0 {
		t.Fatalf("a new scan should share pending analysis, not inherit a past failure: %+v", got)
	}

	empty := scan(true)
	if err := grouping.Refresh(ctx, func([]persistence.IncomingGroupingCapture, []persistence.IncomingGroupingGroup) ([]persistence.IncomingGroupingGroup, error) {
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, op := range []*persistence.Operation{first, second} {
		if got := status(op); got.GroupingPending || got.Failed != 1 || got.Pending != 0 || got.Superseded != 3 {
			t.Fatalf("retirement lost attribution or left phantom work: %+v", got)
		}
	}
	if got := status(empty); got.GroupingPending || got.Pending != 0 || got.Failed != 0 {
		t.Fatalf("empty scan inherited earlier work: %+v", got)
	}
	finished, err := inventory.ReadScanPipelineStatus(ctx, empty.ID, empty.Attempt)
	if err != nil || finished.FinishedAt == nil {
		t.Fatalf("empty run should finish when grouping settles: %+v, %v", finished, err)
	}
	withoutSHA := scan(false, candidate)
	if got := status(withoutSHA); got.Skipped != 1 || got.Pending != 3 {
		t.Fatalf("disabled SHA should be recorded separately from pending analysis: %+v", got)
	}
	repeated := scan(false, candidate)
	if got := status(repeated); got.Skipped != 0 || got.Pending != 3 {
		t.Fatalf("repeated scan recounted a previous skip: %+v", got)
	}
}
