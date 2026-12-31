//go:build integration

package persistence_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestScanPipelineStatusJITIsTransactionLocal(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	inventory := persistence.NewSourceInventoryRepository(db)
	root := createInventoryRoot(t, ctx, inventory, "/srv/pipeline-jit")
	scan := newSourceScanOperation(t, ctx, db, root, "running")

	if _, err := db.NewRaw("SET jit = on").Exec(ctx); err != nil {
		t.Fatal(err)
	}
	var beforePID int
	if err := db.NewRaw("SELECT pg_backend_pid()").Scan(ctx, &beforePID); err != nil {
		t.Fatal(err)
	}
	for _, read := range []func(context.Context, uuid.UUID, int) (persistence.ScanPipelineStatus, error){
		inventory.ReadScanPipelineStatus,
		inventory.ReadScanPipelineStatusReadOnly,
	} {
		status, err := read(ctx, scan.ID, scan.Attempt)
		if err != nil {
			t.Fatal(err)
		}
		if status.FinishedAt != nil {
			t.Fatalf("running scan unexpectedly finished: %+v", status)
		}
		var jit string
		var afterPID int
		if err := db.NewRaw("SELECT current_setting('jit'), pg_backend_pid()").Scan(ctx, &jit, &afterPID); err != nil {
			t.Fatal(err)
		}
		if jit != "on" || afterPID != beforePID {
			t.Fatalf("pooled connection changed: jit=%q pid=%d, want on and pid=%d", jit, afterPID, beforePID)
		}
	}
}

func TestScanPipelineRetainedInventoryTracksRootMatchingGeneration(t *testing.T) {
	testScanPipelineRetainedInventory(t, false)
}

func TestScanPipelineUnchangedSettledInventoryDoesNotStartMatching(t *testing.T) {
	testScanPipelineRetainedInventory(t, true)
}

func testScanPipelineRetainedInventory(t *testing.T, settledOnly bool) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	inventory := persistence.NewSourceInventoryRepository(db)
	grouping := persistence.NewIncomingGroupingRepository(db)
	root := createInventoryRoot(t, ctx, inventory, "/srv/retained-scan")
	otherRoot := createInventoryRoot(t, ctx, inventory, "/srv/retained-other")
	mtime := probeMtime()
	candidate := enumerationCandidate("album/a.flac", 42, mtime)
	otherFolder := enumerationCandidate("other/b.flac", 42, mtime)
	scan := func(root *persistence.SourceRoot) *persistence.Operation {
		t.Helper()
		op := newSourceScanOperation(t, ctx, db, root, "running")
		candidates := []persistence.SourceScanCandidateInput{candidate}
		if root.ID != otherRoot.ID {
			candidates = append(candidates, otherFolder)
		}
		if err := inventory.AppendSourceScanCandidatesForDelivery(ctx, op.ID, op.Attempt, *op.RiverJobID, candidates); err != nil {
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
	scan(root)
	scan(otherRoot)
	if _, err := db.NewRaw(`UPDATE source_analysis_step SET state='failed',safe_error='Hash failed'
		WHERE state='pending'`).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	member := func(root *persistence.SourceRoot) persistence.IncomingGroupingMemberLocation {
		t.Helper()
		result := persistence.IncomingGroupingMemberLocation{
			RootID: root.ID, ConfiguredPath: root.ConfiguredPath,
			InventoryPath: root.ConfiguredPath, RelativePath: candidate.RelativePath, SizeBytes: 42, Mtime: mtime,
		}
		if err := db.NewRaw(`SELECT location.id,work.id FROM source_location location
			JOIN source_analysis_work work ON work.current_location_id=location.id
			WHERE location.source_root_id=? AND location.relative_path=?`, root.ID, candidate.RelativePath).
			Scan(ctx, &result.LocationID, &result.WorkID); err != nil {
			t.Fatal(err)
		}
		result.VariantID = domain.ProvisionalMember(result.WorkID) // SHA failed, so grouping uses the current work ID.
		return result
	}
	local, foreign := member(root), member(otherRoot)
	localID, foreignID := uuid.New(), uuid.New()
	groups := []persistence.IncomingGroupingGroup{
		{ID: localID, Revision: "local", Members: []domain.IncomingMemberID{local.VariantID}, Locations: []persistence.IncomingGroupingMemberLocation{local}},
		{ID: foreignID, Revision: "foreign", Members: []domain.IncomingMemberID{foreign.VariantID}, Locations: []persistence.IncomingGroupingMemberLocation{foreign}},
	}
	refresh := func() {
		t.Helper()
		if err := grouping.Refresh(ctx, func([]persistence.IncomingGroupingCapture, []persistence.IncomingGroupingGroup) ([]persistence.IncomingGroupingGroup, error) {
			return groups, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	refresh()
	// Settle both groups before scanning the exact same inventory again.
	if _, err := db.NewRaw(`UPDATE incoming_matching_generation
		SET reconciled_generation=requested_generation WHERE group_id IN (?,?)`, localID, foreignID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	generations := func() (int64, int64) {
		t.Helper()
		var localGeneration, foreignGeneration int64
		if err := db.NewRaw(`SELECT
			(SELECT requested_generation FROM incoming_matching_generation WHERE group_id=?),
			(SELECT requested_generation FROM incoming_matching_generation WHERE group_id=?)`,
			localID, foreignID).Scan(ctx, &localGeneration, &foreignGeneration); err != nil {
			t.Fatal(err)
		}
		return localGeneration, foreignGeneration
	}
	localBefore, foreignBefore := generations()
	var dirty bool
	if err := db.NewRaw(`SELECT needs_refresh FROM incoming_grouping_state WHERE singleton=true`).Scan(ctx, &dirty); err != nil {
		t.Fatal(err)
	}
	if dirty {
		t.Fatal("grouping must be clean before the unchanged scan")
	}
	if settledOnly {
		inventory.SetRiverInserter(openScanEnqueueRiver(t, db))
		settled := scan(root)
		localAfter, foreignAfter := generations()
		if localAfter != localBefore || foreignAfter != foreignBefore {
			t.Fatalf("unchanged settled scan advanced matching generations: local %d -> %d, foreign %d -> %d",
				localBefore, localAfter, foreignBefore, foreignAfter)
		}
		var settledLinks, handoffs int
		if err := db.NewRaw(`SELECT needs_refresh,
		(SELECT count(*) FROM scan_pipeline_match_request WHERE scan_operation_id=? AND scan_attempt=?),
		(SELECT count(*) FROM incoming_matching_reconcile_event WHERE source_operation_id=? AND source_attempt=? AND reason='scan_success')
		FROM incoming_grouping_state WHERE singleton=true`,
			settled.ID, settled.Attempt, settled.ID, settled.Attempt).Scan(ctx, &dirty, &settledLinks, &handoffs); err != nil {
			t.Fatal(err)
		}
		if dirty || settledLinks != 0 || handoffs != 0 {
			t.Fatalf("unchanged settled scan created work: grouping dirty=%t links=%d scan_success handoffs=%d", dirty, settledLinks, handoffs)
		}
		settledStatus, err := inventory.ReadScanPipelineStatus(ctx, settled.ID, settled.Attempt)
		if err != nil || settledStatus.GroupingPending || settledStatus.Matching.Pending != 0 || settledStatus.FinishedAt == nil {
			t.Fatalf("unchanged settled scan must be ready: %+v, %v", settledStatus, err)
		}
		return
	}

	// An existing pending request belongs to this scan, but scanning must not
	// manufacture a newer generation for either the local or foreign group.
	if _, err := db.NewRaw(`UPDATE incoming_matching_generation
		SET requested_generation=requested_generation+1 WHERE group_id=?`, localID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	localBefore, foreignBefore = generations()
	warm := scan(root)
	localAfter, foreignAfter := generations()
	if localAfter != localBefore || foreignAfter != foreignBefore {
		t.Fatalf("unchanged scan advanced pending matching generations: local %d -> %d, foreign %d -> %d",
			localBefore, localAfter, foreignBefore, foreignAfter)
	}
	var analysisCount, folderCount int
	if err := db.NewRaw(`SELECT
		(SELECT count(*) FROM scan_pipeline_analysis WHERE scan_operation_id=? AND scan_attempt=?),
		(SELECT count(*) FROM scan_pipeline_folder WHERE scan_operation_id=? AND scan_attempt=?)`,
		warm.ID, warm.Attempt, warm.ID, warm.Attempt).Scan(ctx, &analysisCount, &folderCount); err != nil {
		t.Fatal(err)
	}
	if analysisCount != 0 || folderCount != 0 {
		t.Fatalf("warm scan must have no analysis or affected folders: analysis=%d folders=%d", analysisCount, folderCount)
	}
	var linkedGroup uuid.UUID
	var linkedGeneration, requestedGeneration int64
	if err := db.NewRaw(`SELECT link.group_id,link.generation,request.requested_generation
		FROM scan_pipeline_match_request link JOIN incoming_matching_generation request ON request.group_id=link.group_id
		WHERE link.scan_operation_id=? AND link.scan_attempt=?`, warm.ID, warm.Attempt).
		Scan(ctx, &linkedGroup, &linkedGeneration, &requestedGeneration); err != nil {
		t.Fatal(err)
	}
	var links int
	if err := db.NewRaw(`SELECT count(*) FROM scan_pipeline_match_request WHERE scan_operation_id=? AND scan_attempt=?`, warm.ID, warm.Attempt).Scan(ctx, &links); err != nil {
		t.Fatal(err)
	}
	if links != 1 || linkedGroup != localID || linkedGeneration != requestedGeneration {
		t.Fatalf("unexpected retained request: count=%d group=%s generation=%d requested=%d", links, linkedGroup, linkedGeneration, requestedGeneration)
	}
	refresh()
	status, err := inventory.ReadScanPipelineStatus(ctx, warm.ID, warm.Attempt)
	if err != nil || status.FinishedAt != nil || status.Matching.Pending != 1 {
		t.Fatalf("retained request must remain pending before admission: %+v, %v", status, err)
	}
	matching := uuid.New()
	if _, err := db.NewRaw(`INSERT INTO operation(id,kind,state,stage,input_snapshot)
		VALUES(?,'matching_evaluation_v1','running','waiting_provider','{}')`, matching).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO scan_pipeline_match_admission(group_id,generation,run_id) VALUES(?,?,?)`,
		localID, linkedGeneration, matching).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := inventory.AcknowledgeCurrentRequest(ctx, localID, linkedGeneration); err != nil {
		t.Fatal(err)
	}
	status, err = inventory.ReadScanPipelineStatus(ctx, warm.ID, warm.Attempt)
	if err != nil || status.FinishedAt != nil || status.Matching.Pending != 1 {
		t.Fatalf("admitted matching must remain pending after acknowledgement: %+v, %v", status, err)
	}
	if _, err := db.NewRaw(`UPDATE operation SET state='succeeded',stage='finished',finished_at=clock_timestamp() WHERE id=?`, matching).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	status, err = inventory.ReadScanPipelineStatus(ctx, warm.ID, warm.Attempt)
	if err != nil || status.FinishedAt == nil || status.Matching.Pending != 0 {
		t.Fatalf("acknowledged retained request should settle: %+v, %v", status, err)
	}
	if _, err := db.NewRaw(`UPDATE incoming_matching_generation SET requested_generation=requested_generation+1 WHERE group_id=?`, localID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	later, err := inventory.ReadScanPipelineStatus(ctx, warm.ID, warm.Attempt)
	if err != nil || later.FinishedAt == nil || !later.FinishedAt.Equal(*status.FinishedAt) {
		t.Fatalf("later request must not reopen retained scan: %+v, %v", later, err)
	}

	// Shared work in another folder must not hide this group's pending request.
	if _, err := db.NewRaw(`UPDATE source_analysis_step step SET state='pending',safe_error=NULL
		FROM source_analysis_work work WHERE work.id=step.work_id AND work.source_root_id=? AND work.relative_path=?`,
		root.ID, otherFolder.RelativePath).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	parallel := scan(root)
	parallelStatus, err := inventory.ReadScanPipelineStatus(ctx, parallel.ID, parallel.Attempt)
	if err != nil || parallelStatus.Pending != 4 || parallelStatus.Matching.Pending != 1 {
		t.Fatalf("retained scan did not share both analysis and matching: %+v, %v", parallelStatus, err)
	}

	// A replacement at the same path can keep its location ID while grouping
	// still has the predecessor. That stale membership is not a scan descendant.
	if _, err := db.NewRaw(`UPDATE incoming_group_member_location SET size_bytes=size_bytes-1
		WHERE group_id=? AND location_id=?`, localID, local.LocationID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	stale := scan(root)
	if err := db.NewRaw(`SELECT count(*) FROM scan_pipeline_match_request WHERE scan_operation_id=? AND scan_attempt=?`, stale.ID, stale.Attempt).Scan(ctx, &links); err != nil {
		t.Fatal(err)
	}
	if links != 0 {
		t.Fatalf("retained scan adopted stale membership at a reused location: %d matching links", links)
	}
}

func TestScanPipelineRetainedInventorySharesDirtyGroupingWithoutForeignGroups(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	inventory := persistence.NewSourceInventoryRepository(db)
	grouping := persistence.NewIncomingGroupingRepository(db)
	root := createInventoryRoot(t, ctx, inventory, "/srv/dirty-retained")
	foreign := createInventoryRoot(t, ctx, inventory, "/srv/dirty-retained-foreign")
	mtime := probeMtime()
	candidate := enumerationCandidate("album/track.flac", 42, mtime)
	scan := func(root *persistence.SourceRoot) *persistence.Operation {
		t.Helper()
		op := newSourceScanOperation(t, ctx, db, root, "running")
		if err := inventory.AppendSourceScanCandidatesForDelivery(ctx, op.ID, op.Attempt, *op.RiverJobID, []persistence.SourceScanCandidateInput{candidate}); err != nil {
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
	scan(root)
	scan(foreign)
	// Analysis settles before grouping publishes any saved members.
	var works []persistence.SourceAnalysisWork
	if err := db.NewSelect().Model(&works).Scan(ctx); err != nil {
		t.Fatal(err)
	}
	for i := range works {
		seedSuccessfulSHA(t, db, &works[i])
	}
	if _, err := db.NewRaw(`UPDATE source_analysis_step SET state='skipped',skip_reason='disabled' WHERE step<>'sha256'`).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	before, err := grouping.State(ctx)
	if err != nil || !before.NeedsRefresh {
		t.Fatalf("want dirty grouping before warm scan: %+v, %v", before, err)
	}
	warm := scan(root)
	after, err := grouping.State(ctx)
	if err != nil || after != before {
		t.Fatalf("warm scan changed the dirty grouping revision: before %+v, after %+v, err %v", before, after, err)
	}
	localGroup, foreignGroup := uuid.New(), uuid.New()
	if err := grouping.RefreshIfNeeded(ctx, func(captures []persistence.IncomingGroupingCapture, _ []persistence.IncomingGroupingGroup) ([]persistence.IncomingGroupingGroup, error) {
		groups := make([]persistence.IncomingGroupingGroup, 0, len(captures))
		for _, capture := range captures {
			id := localGroup
			if capture.RootID == foreign.ID {
				id = foreignGroup
			}
			member := persistence.IncomingGroupingMemberLocation{
				RootID: capture.RootID, WorkID: capture.WorkID, VariantID: capture.MemberID(), LocationID: capture.LocationID,
				ConfiguredPath: capture.ConfiguredPath, InventoryPath: capture.InventoryPath, RelativePath: capture.RelativePath,
				SizeBytes: capture.SizeBytes, Mtime: capture.Mtime,
			}
			groups = append(groups, persistence.IncomingGroupingGroup{
				ID: id, Revision: "new-ready-group", Members: []domain.IncomingMemberID{member.VariantID},
				Locations: []persistence.IncomingGroupingMemberLocation{member},
			})
		}
		return groups, nil
	}); err != nil {
		t.Fatal(err)
	}
	var links []uuid.UUID
	if err := db.NewRaw(`SELECT group_id FROM scan_pipeline_match_request WHERE scan_operation_id=? AND scan_attempt=?`,
		warm.ID, warm.Attempt).Scan(ctx, &links); err != nil {
		t.Fatal(err)
	}
	if len(links) != 1 || links[0] != localGroup {
		t.Fatalf("warm scan should own only the new local group's request: %v", links)
	}
	status, err := inventory.ReadScanPipelineStatus(ctx, warm.ID, warm.Attempt)
	if err != nil || status.GroupingPending || status.FinishedAt != nil || status.Matching.Pending != 1 {
		t.Fatalf("warm scan did not wait for matching after its shared refresh: %+v, %v", status, err)
	}
}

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
	if got := status(); got.FinishedAt != nil || got.Matching.ManualRequired != 1 || got.Publication.Pending != 0 {
		t.Fatalf("deferred automatic publication keeps the run open even without an attributable position: %+v", got)
	}

	release, track, position, artist := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	var epoch uuid.UUID
	manager := persistence.NewSetupManagerRepository(db)
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		for _, row := range []struct {
			query string
			args  []any
		}{
			{`INSERT INTO local_release(id,title) VALUES(?,'Scan pipeline')`, []any{release}},
			{`INSERT INTO local_track(id,title) VALUES(?,'Track')`, []any{track}},
			{`WITH fixture_position AS (
				INSERT INTO release_track(id,release_id,track_id,position) VALUES(?,?,?,0) RETURNING release_id, medium
			), fixture_medium AS (
				INSERT INTO release_medium(release_id,medium)
				SELECT DISTINCT release_id, medium FROM fixture_position
				ON CONFLICT (release_id,medium) DO NOTHING
			) SELECT 1 FROM fixture_position`, []any{position, release, track}},
			{`INSERT INTO local_artist(id,name) VALUES(?,'Artist')`, []any{artist}},
			{`INSERT INTO release_artist(release_id,position,artist_id,name) VALUES(?,0,?,'Artist')`, []any{release, artist}},
		} {
			if _, err := tx.NewRaw(row.query, row.args...).Exec(ctx); err != nil {
				return err
			}
		}
		if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton`).Scan(ctx, &epoch); err != nil {
			return err
		}
		if _, err := tx.NewRaw(testpostgres.PublicationSourceCTE+`INSERT INTO track_publication(source_sha256,source_probe_result_id,position_id,epoch,generation,relative_path,
			ownership,actual_audio,actual_metadata,actual_assets,quality_policy_version,validated_at)
			VALUES ((SELECT source_sha256 FROM fixture_probe),(SELECT id FROM fixture_probe),?,?,?,'published.flac','{}','{}','{}','{}',1,now())`, position, epoch, uuid.New()).Exec(ctx); err != nil {
			return err
		}
		if err := manager.RequestPublicationReconciliationWith(ctx, tx, epoch, []uuid.UUID{position}, []string{"automatic_matching"}); err != nil {
			return err
		}
		_, err := tx.NewRaw(`INSERT INTO scan_pipeline_publication_request(parent_operation_id,output_epoch,position_id,generation)
			SELECT ?,output_epoch,position_id,requested_generation FROM publication_reconciliation_request WHERE position_id=?`,
			fallback, position).Exec(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE scan_pipeline_album SET completed_at=clock_timestamp() WHERE apply_operation_id=?`, fallback)
	if got := status(); got.FinishedAt != nil || got.Publication.Pending != 1 {
		t.Fatalf("consumed album request must not hide its actual publication: %+v", got)
	}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return manager.RequestPublicationReconciliationWith(ctx, tx, epoch, []uuid.UUID{position}, []string{"source_selection"})
	}); err != nil {
		t.Fatal(err)
	}
	if got := status(); got.FinishedAt != nil || got.Publication.Pending != 1 {
		t.Fatalf("coalescing the generation must not finish the scan: %+v", got)
	}
	guard, err := manager.ReadPendingPublicationUpdate(ctx, epoch, position)
	if err != nil || guard == nil || guard.ObservedGeneration != 2 {
		t.Fatalf("read newer pending generation = %+v, %v", guard, err)
	}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		acknowledged, err := manager.AcknowledgePendingPublicationUpdateWith(ctx, tx, *guard)
		if err == nil && !acknowledged {
			t.Error("newer generation did not acknowledge the scan's pending request")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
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
		if err := inventory.AppendSourceScanCandidatesForDelivery(ctx, op.ID, op.Attempt, *op.RiverJobID, candidates); err != nil {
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
	// Bind the removed witness to the actual inventory. The folder alone
	// must not select another saved group when a sibling disappears.
	location := readLocation(t, ctx, db, root.ID, "album/a.flac")
	var local uuid.UUID
	if err := db.NewRaw(`SELECT id FROM source_analysis_work WHERE current_location_id=?`, location.ID).Scan(ctx, &local); err != nil {
		t.Fatal(err)
	}
	groupID, unrelatedID, foreign, unrelated := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	member := func(id uuid.UUID, root *persistence.SourceRoot, path string) persistence.IncomingGroupingMemberLocation {
		return persistence.IncomingGroupingMemberLocation{
			VariantID: domain.ProvisionalMember(id), RootID: root.ID, WorkID: uuid.New(), LocationID: uuid.New(), ConfiguredPath: root.ConfiguredPath,
			InventoryPath: root.ConfiguredPath, RelativePath: path, SizeBytes: 42, Mtime: mtime,
		}
	}
	crossRoot := persistence.IncomingGroupingGroup{
		ID: groupID, Revision: "with-local-member", Members: []domain.IncomingMemberID{domain.ProvisionalMember(local), domain.ProvisionalMember(foreign)},
		Locations: []persistence.IncomingGroupingMemberLocation{member(local, root, "album/a.flac"), member(foreign, foreignRoot, "b.flac")},
	}
	crossRoot.Locations[0].LocationID, crossRoot.Locations[0].WorkID = location.ID, local
	other := persistence.IncomingGroupingGroup{
		ID: unrelatedID, Revision: "unchanged", Members: []domain.IncomingMemberID{domain.ProvisionalMember(unrelated)},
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
	crossRoot.Revision, crossRoot.Members, crossRoot.Locations = "foreign-only", []domain.IncomingMemberID{domain.ProvisionalMember(foreign)}, crossRoot.Locations[1:]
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

	scan := func(candidates ...persistence.SourceScanCandidateInput) *persistence.Operation {
		t.Helper()
		op := newSourceScanOperation(t, ctx, db, root, "running")
		if err := inventory.AppendSourceScanCandidatesForDelivery(ctx, op.ID, op.Attempt, *op.RiverJobID, candidates); err != nil {
			t.Fatal(err)
		}
		apply := enumerationApply(op, root, nil)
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
	first, second := scan(candidate), scan(candidate)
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
	third := scan(candidate)
	if got := status(third); got.Pending != 3 || got.Failed != 0 {
		t.Fatalf("a new scan should share pending analysis, not inherit a past failure: %+v", got)
	}

	empty := scan()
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

	// Recovery re-admits the retained SHA by itself. A terminal failure must
	// also settle receipts for siblings that still belong to the first batch.
	run := scan(candidate)
	pending, err = inventory.ListPendingSourceAnalysisWork(ctx, root.ID)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending after return: %+v, %v", pending, err)
	}
	item := pending[0]
	client := openScanEnqueueRiver(t, db)
	batch := normalizedOperation(t, &item.Root, item.Location, &item.Work, persistence.SourceAnalysisModeBatch, nil, nil, true, false, nil, true)
	admitAndRunNormalizedAnalysis(t, ctx, db, inventory, client, batch)
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='cancelled',finalized_at=now() WHERE id=?`, *batch.RiverJobID); err != nil {
		t.Fatal(err)
	}
	if err := inventory.RecoverNormalizedSourceAnalysisDelivery(ctx, batch.ID, persistence.SourceAnalysisOperationDelivery{Attempt: batch.Attempt, JobID: *batch.RiverJobID}, "interrupted"); err != nil {
		t.Fatal(err)
	}
	sha := string(persistence.SourceStepSHA256)
	recovered := newAnalysisStepFixture(t, ctx, db, inventory, client, &item.Root, item.Location, &item.Work, persistence.SourceAnalysisModeSingleStep, &item.Work.ID, &sha, false, nil)
	if err := inventory.SettleNormalizedSourceAnalysisOperation(ctx, recovered.operation.ID, "failed", "hashing", "hash failed"); err != nil {
		t.Fatal(err)
	}
	if got := status(run); got.Pending != 0 || got.Failed != 4 {
		t.Fatalf("unsettled scan after recovered SHA failure: %+v", got)
	}
	if got := status(scan(candidate)); got.Pending != 0 {
		t.Fatalf("repeat scan revived blocked siblings: %+v", got)
	}

}
