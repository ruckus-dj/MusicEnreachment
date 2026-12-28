//go:build integration

package persistence_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/jobs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/uptrace/bun"
)

func TestAutomaticFallbackProofRetirementPostgreSQL(t *testing.T) {
	t.Parallel()
	f := seedCurrentFallbackRetirement(t)
	ctx, db, repository := f.ctx, f.db, f.repository
	parentID, childID, groupID := f.runID, f.child.ID, f.admission.GroupID
	parentPast := time.Now().UTC().Add(-96 * time.Hour)
	childPast := time.Now().UTC().Add(-48 * time.Hour)
	if _, err := db.NewRaw(`UPDATE operation SET finished_at=?,updated_at=? WHERE id=?`, parentPast, parentPast, parentID).Exec(ctx); err != nil {
		t.Fatalf("age completed parent: %v", err)
	}
	ageFallbackProviderDependencies(t, ctx, db, parentID, parentPast)
	// An old parent remains held while its successful evaluation is current.
	// Derive the lifecycle baseline once, before any cleanup, then require it
	// to stay unchanged for as long as the run is held. The queued schema-3
	// child does not have a receipt yet.
	retained := readFallbackRetirementCounts(t, ctx, db, parentID, childID)
	assertFallbackRetirementBaseline(t, retained, false)
	if err := repository.DeleteSucceededBefore(ctx, time.Now().UTC().Add(-24*time.Hour)); err != nil {
		t.Fatalf("cleanup while current header holds the graph: %v", err)
	}
	assertFallbackRetirementHeld(t, ctx, db, parentID, childID, retained)

	var highWaterBefore, manualRevisionBefore int64
	if err := db.NewRaw(`SELECT high_water FROM incoming_matching_generation WHERE group_id=?`, groupID).Scan(ctx, &highWaterBefore); err != nil {
		t.Fatalf("read generation high-water: %v", err)
	}
	if err := db.NewRaw(`SELECT COALESCE((SELECT revision FROM incoming_group_matching_authority WHERE group_id=?),0)`, groupID).Scan(ctx, &manualRevisionBefore); err != nil {
		t.Fatalf("read manual matching authority revision: %v", err)
	}
	if _, err := db.NewRaw(`DELETE FROM incoming_match_evaluation WHERE group_id=?`, groupID).Exec(ctx); err != nil {
		t.Fatalf("remove current evaluation header: %v", err)
	}
	// With no current header, the current generation owner and queued child are
	// independent holds; neither can be treated as history.
	if err := repository.DeleteSucceededBefore(ctx, time.Now().UTC().Add(-24*time.Hour)); err != nil {
		t.Fatalf("cleanup with current generation owner: %v", err)
	}
	assertFallbackRetirementHeld(t, ctx, db, parentID, childID, retained)
	if _, err := db.NewRaw(`UPDATE incoming_matching_generation SET current_run_id=NULL WHERE group_id=? AND current_run_id=?`, groupID, parentID).Exec(ctx); err != nil {
		t.Fatalf("release current generation ownership: %v", err)
	}
	if err := repository.DeleteSucceededBefore(ctx, time.Now().UTC().Add(-24*time.Hour)); err != nil {
		t.Fatalf("cleanup with queued schema-3 child: %v", err)
	}
	assertFallbackRetirementHeld(t, ctx, db, parentID, childID, retained)
	// This is a lifecycle test; supply the settled state an earlier schema-3
	// apply would leave, rather than recalculate an evaluation we removed.
	settleRetirementApply(t, ctx, db, f.child, groupID, "applied", childPast)
	var originalIntent bool
	if err := db.NewRaw(`SELECT input_snapshot=?::jsonb FROM operation WHERE id=?`,
		string(f.child.InputSnapshot), childID).Scan(ctx, &originalIntent); err != nil || !originalIntent {
		t.Fatalf("settled apply did not retain its schema-3 intent: intact=%v err=%v", originalIntent, err)
	}
	retained = readFallbackRetirementCounts(t, ctx, db, parentID, childID)
	assertFallbackRetirementBaseline(t, retained, true)

	// A still-recent parent is never eligible, even without a current header.
	recent := time.Now().UTC()
	if _, err := db.NewRaw(`UPDATE operation SET finished_at=?,updated_at=? WHERE id=?`, recent, recent, parentID).Exec(ctx); err != nil {
		t.Fatalf("make parent recently finished: %v", err)
	}
	if err := repository.DeleteSucceededBefore(ctx, recent.Add(time.Hour)); err != nil {
		t.Fatalf("cleanup with caller cutoff newer than the 24-hour boundary: %v", err)
	}
	assertFallbackRetirementHeld(t, ctx, db, parentID, childID, retained)
	if _, err := db.NewRaw(`UPDATE operation SET finished_at=?,updated_at=? WHERE id=?`, parentPast, parentPast, parentID).Exec(ctx); err != nil {
		t.Fatalf("restore expired parent finish time: %v", err)
	}
	if _, err := db.NewRaw(`INSERT INTO operation(id,kind,state,stage,input_snapshot,attempt,created_at,updated_at,finished_at)
		VALUES (?, 'move_tools_root', 'succeeded', 'complete', '{}'::jsonb, 1, ?, ?, ?)`, uuid.New(), parentPast, parentPast, parentPast).Exec(ctx); err != nil {
		t.Fatalf("create unrelated expired successful operation: %v", err)
	}
	// The caller's stricter 72-hour cutoff applies to every operation cleanup.
	// A 48-hour-old child therefore holds this proof, while the unrelated
	// 96-hour-old success is still cleaned in its own eligible path.
	if err := repository.DeleteSucceededBefore(ctx, time.Now().UTC().Add(-72*time.Hour)); err != nil {
		t.Fatalf("cleanup with caller cutoff stricter than child age: %v", err)
	}
	assertFallbackRetirementHeld(t, ctx, db, parentID, childID, retained)
	assertFallbackRetirementGraph(t, ctx, db, parentID, childID, true)
	var unrelated int
	if err := db.NewRaw(`SELECT count(*) FROM operation WHERE kind='move_tools_root' AND finished_at=?`, parentPast).Scan(ctx, &unrelated); err != nil || unrelated != 0 {
		t.Fatalf("unrelated expired operation count=%d err=%v, want cleanup despite held graph", unrelated, err)
	}

	cutoff := time.Now().UTC().Add(-24 * time.Hour)
	for _, owner := range []uuid.UUID{parentID, childID, f.requestID} {
		if _, err := db.NewRaw(`UPDATE river_job SET state='available',finalized_at=NULL
			WHERE id=(SELECT river_job_id FROM operation WHERE id=?)`, owner).Exec(ctx); err != nil {
			t.Fatal(err)
		}
		if err := repository.DeleteSucceededBefore(ctx, cutoff); err != nil {
			t.Fatalf("cleanup with live River delivery for %s: %v", owner, err)
		}
		assertFallbackRetirementHeld(t, ctx, db, parentID, childID, retained)
		if _, err := db.NewRaw(`UPDATE river_job SET state='completed',finalized_at=?
			WHERE id=(SELECT river_job_id FROM operation WHERE id=?)`, childPast, owner).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}

	// The separate publication grant keeps the apply receipt alive after all
	// matching owners have settled. No publication worker is needed for this
	// foreign-key and retirement boundary.
	albumDelivery := uuid.New()
	if _, err := db.NewRaw(`INSERT INTO publication_automatic_album(apply_operation_id,output_epoch,release_id,scope,album_delivery)
		SELECT ?,output_epoch,?,'[{}]'::jsonb,? FROM publication_namespace_state WHERE singleton`,
		childID, uuid.New(), albumDelivery).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := repository.DeleteSucceededBefore(ctx, cutoff); err != nil {
		t.Fatalf("cleanup with active automatic album grant: %v", err)
	}
	assertFallbackRetirementHeld(t, ctx, db, parentID, childID, retained)
	var grantIntact bool
	if err := db.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM publication_automatic_album album
		JOIN matching_apply_receipt receipt ON receipt.apply_operation_id=album.receipt_operation_id
		JOIN matching_apply_request request ON request.apply_operation_id=receipt.apply_operation_id
		WHERE album.album_delivery=? AND album.apply_operation_id=? AND receipt.group_id=? AND receipt.outcome='applied'
		  AND request.parent_run_id=? AND request.schema_version=?
	)`, albumDelivery, childID, groupID, parentID, persistence.CurrentArtistApplySchemaVersion).Scan(ctx, &grantIntact); err != nil || !grantIntact {
		t.Fatalf("cleanup changed the album grant or its apply receipt: intact=%v err=%v", grantIntact, err)
	}
	if _, err := db.NewRaw(`DELETE FROM publication_automatic_album WHERE apply_operation_id=? AND album_delivery=?`, childID, albumDelivery).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := repository.DeleteSucceededBefore(ctx, time.Now().UTC().Add(-24*time.Hour)); err != nil {
		t.Fatalf("retire expired proof graph after existing cutoff: %v", err)
	}
	assertFallbackRetirementGraph(t, ctx, db, parentID, childID, false)
	var preserved bool
	if err := db.NewRaw(`SELECT EXISTS (
		SELECT FROM matching_apply_request request JOIN matching_apply_receipt receipt USING (apply_operation_id,group_id)
		WHERE request.parent_run_id IS NULL AND request.group_id=? AND request.evaluation_revision<>''
		AND request.apply_operation_id=? AND receipt.outcome='applied'
	) AND (SELECT count(*) FROM operation_completion_receipt WHERE operation_id IN (?,?))=2`,
		groupID, childID, parentID, childID).Scan(ctx, &preserved); err != nil || !preserved {
		t.Fatalf("retired application evidence: preserved=%t err=%v", preserved, err)
	}
	var highWaterAfter, manualRevisionAfter int64
	if err := db.NewRaw(`SELECT high_water FROM incoming_matching_generation WHERE group_id=?`, groupID).Scan(ctx, &highWaterAfter); err != nil || highWaterAfter != highWaterBefore {
		t.Fatalf("retirement changed generation high-water: before=%d after=%d err=%v", highWaterBefore, highWaterAfter, err)
	}
	if err := db.NewRaw(`SELECT COALESCE((SELECT revision FROM incoming_group_matching_authority WHERE group_id=?),0)`, groupID).Scan(ctx, &manualRevisionAfter); err != nil || manualRevisionAfter != manualRevisionBefore {
		t.Fatalf("retirement changed manual matching authority revision: before=%d after=%d err=%v", manualRevisionBefore, manualRevisionAfter, err)
	}
	var replayLinks, replayJobs int
	if err := db.NewRaw(`SELECT count(*) FROM matching_apply_request WHERE parent_run_id=?`, parentID).Scan(ctx, &replayLinks); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE kind='matching_apply_v1' AND args->>'operation_id'=?`, childID.String()).Scan(ctx, &replayJobs); err != nil {
		t.Fatal(err)
	}
	if replayLinks != 0 || replayJobs != 1 {
		t.Fatalf("pruning/replay altered durable child job authority: apply links=%d historical jobs=%d", replayLinks, replayJobs)
	}
	assertRetiredOperationsMissing(t, ctx, repository, parentID, childID)
}

func TestFallbackProofRetirementPreservesOutstandingScanFailurePostgreSQL(t *testing.T) {
	t.Parallel()
	f := seedCurrentFallbackRetirement(t)
	ctx, db, repository := f.ctx, f.db, f.repository
	parent, child := f.runID, f.child.ID
	if _, err := db.NewRaw(`DELETE FROM incoming_match_evaluation WHERE group_id=?`, f.admission.GroupID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`UPDATE incoming_matching_generation SET current_run_id=NULL WHERE group_id=? AND current_run_id=?`, f.admission.GroupID, parent).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	old := time.Now().UTC().Add(-96 * time.Hour)
	settleRetirementApply(t, ctx, db, f.child, f.admission.GroupID, "review_required", old)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.NewRaw(query, args...).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE operation SET finished_at=?,updated_at=? WHERE id IN (?,?)`, old, old, parent, child)
	ageFallbackProviderDependencies(t, ctx, db, parent, old)
	// This failed release lookup is independent of the fallback recording proof.
	failed, scan, matchedGroup, outstandingGroup := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,provider_source_id,provider_configuration_identity,provider_cache_key,created_at,finished_at,safe_error)
		SELECT ?, 'provider_release_lookup','failed','failed','{}',provider_source_id,provider_configuration_identity,
			'release-lookup:independent',?,?, 'independent failure' FROM matching_run WHERE id=?`, failed, old, old, parent)
	exec(`INSERT INTO matching_provider_dependency(parent_run_id,request_id,cache_key,terminal_outcome,settled_at)
		VALUES (?,?,'release-lookup:independent','failed',?)`, parent, failed, old)
	// Keep the successful scan recent: general succeeded-operation retention
	// must not delete the scan itself and obscure the attribution regression.
	exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
		VALUES (?,'scan_source','succeeded','finished','{}',clock_timestamp())`, scan)
	exec(`INSERT INTO scan_pipeline_run(scan_operation_id,scan_attempt,started_at,scan_finished_at)
		VALUES (?,1,clock_timestamp(),clock_timestamp())`, scan)
	exec(`INSERT INTO scan_pipeline_match_request VALUES (?,1,?,2,false),(?,1,?,1,false)`, scan, matchedGroup, scan, outstandingGroup)
	exec(`INSERT INTO scan_pipeline_match_admission(group_id,generation,run_id,acknowledged_at)
		VALUES (?,3,?,clock_timestamp())`, matchedGroup, parent)
	inventory := persistence.NewSourceInventoryRepository(db)
	assertStoredResult := func(scanID uuid.UUID, want bool) {
		t.Helper()
		var frozen bool
		if err := db.NewRaw(`SELECT result IS NOT NULL FROM scan_pipeline_run WHERE scan_operation_id=? AND scan_attempt=1`,
			scanID).Scan(ctx, &frozen); err != nil || frozen != want {
			t.Fatalf("scan %s frozen=%v err=%v; want %v", scanID, frozen, err, want)
		}
	}
	assertRetired := func(want bool) {
		t.Helper()
		var retired bool
		if err := db.NewRaw(`SELECT NOT EXISTS (SELECT 1 FROM matching_run WHERE id=?)`, parent).Scan(ctx, &retired); err != nil || retired != want {
			t.Fatalf("matching run retired=%v err=%v; want %v", retired, err, want)
		}
	}
	cleanup := func() {
		t.Helper()
		if err := repository.DeleteSucceededBefore(ctx, time.Now().UTC().Add(-24*time.Hour)); err != nil {
			t.Fatalf("cleanup: %v", err)
		}
	}
	before, err := inventory.ReadScanPipelineStatusReadOnly(ctx, scan, 1)
	if err != nil || before.Matching.TerminalErrors != 1 || before.Matching.Pending < 1 {
		t.Fatalf("before cleanup matching=%+v err=%v; want one failure and outstanding work", before.Matching, err)
	}
	cleanup()
	after, err := inventory.ReadScanPipelineStatusReadOnly(ctx, scan, 1)
	if err != nil || after.Matching.TerminalErrors != 1 || after.Matching.Pending < 1 || after.FinishedAt != nil {
		t.Fatalf("after cleanup matching=%+v err=%v; want preserved failure and outstanding work", after.Matching, err)
	}
	assertStoredResult(scan, false)
	assertRetired(false)

	// A second scan reaches the same evidence only through a followup from
	// an older admission; settling the direct scan alone is not enough.
	followupScan, earlierGroup, earlierRun, otherPendingGroup := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
		VALUES (?,'scan_source','succeeded','finished','{}',clock_timestamp()),
		       (?,'matching_evaluation_v1','succeeded','finished','{}',clock_timestamp())`, followupScan, earlierRun)
	exec(`INSERT INTO scan_pipeline_run(scan_operation_id,scan_attempt,started_at,scan_finished_at)
		VALUES (?,1,clock_timestamp(),clock_timestamp())`, followupScan)
	exec(`INSERT INTO scan_pipeline_match_request VALUES (?,1,?,1,false),(?,1,?,1,false)`,
		followupScan, earlierGroup, followupScan, otherPendingGroup)
	exec(`INSERT INTO scan_pipeline_match_admission(group_id,generation,run_id,acknowledged_at)
		VALUES (?,1,?,clock_timestamp())`, earlierGroup, earlierRun)
	exec(`INSERT INTO scan_pipeline_match_followup(parent_run_id,group_id,generation) VALUES (?,?,2)`,
		earlierRun, matchedGroup)
	exec(`INSERT INTO scan_pipeline_match_admission(group_id,generation,acknowledged_at)
		VALUES (?,1,clock_timestamp())`, outstandingGroup)
	cleanup()
	assertStoredResult(followupScan, false)
	assertRetired(false)

	exec(`INSERT INTO scan_pipeline_match_admission(group_id,generation,acknowledged_at)
		VALUES (?,1,clock_timestamp())`, otherPendingGroup)

	// Only publication remains. The earlier admission can expire independently
	// of the fallback graph reached through its followup.
	exec(`UPDATE operation SET created_at=?,updated_at=?,finished_at=? WHERE id=?`, old, old, old, earlierRun)
	position, release := uuid.New(), uuid.New()
	exec(`WITH edition AS (INSERT INTO local_release(id,title) VALUES (?,'Edition') RETURNING id),
		artist AS (INSERT INTO local_artist(id,name) VALUES (gen_random_uuid(),'Artist') RETURNING id),
		credit AS (INSERT INTO release_artist(release_id,position,artist_id,name)
			SELECT edition.id,0,artist.id,'Artist' FROM edition,artist),
		medium AS (INSERT INTO release_medium(release_id,medium) SELECT id,0 FROM edition),
		track AS (INSERT INTO local_track(id,title) VALUES (gen_random_uuid(),'Track') RETURNING id)
		INSERT INTO release_track(id,release_id,track_id,position) SELECT ?,edition.id,track.id,0 FROM edition,track`, release, position)
	guard := persistence.PendingPublicationUpdate{PositionID: position, ObservedGeneration: 1}
	if err := db.NewRaw("SELECT output_epoch FROM publication_namespace_state WHERE singleton").Scan(ctx, &guard.OutputEpoch); err != nil {
		t.Fatal(err)
	}
	// The first attempt has released the position without publishing.
	exec(`INSERT INTO publication_reconciliation_request(output_epoch,position_id,requested_generation)
		VALUES (?,?,1)`, guard.OutputEpoch, position)
	exec(`INSERT INTO publication_reconciliation_dirty_scope(output_epoch,position_id,scope,generation)
		VALUES (?,?,'source_selection',1)`, guard.OutputEpoch, position)
	exec(`INSERT INTO scan_pipeline_publication_request(parent_operation_id,output_epoch,position_id,generation)
		VALUES (?,?,?,1)`, earlierRun, guard.OutputEpoch, position)
	snapshot := func(scanID uuid.UUID) persistence.ScanPipelineAttemptSnapshot {
		t.Helper()
		got, err := inventory.ReadScanPipelineAttemptSnapshot(ctx, scanID, 1)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	checkPending := func(phase string) {
		t.Helper()
		got := snapshot(followupScan)
		if got.Status.Publication.Pending != 1 || got.Status.Matching.Pending != 0 || got.Status.FinishedAt != nil || got.Status.Frozen {
			t.Fatalf("%s: expected outstanding publication only, got %+v", phase, got.Status)
		}
		if workload, ok := got.Workload["matching"]; !ok || workload != (persistence.ScanPipelineWorkload{Failed: 1}) {
			t.Errorf("%s: matching workload = %+v, present=%t", phase, workload, ok)
		}
		if counts := got.CurrentErrors; counts.Matching == nil || *counts.Matching != 1 ||
			counts.MatchingManual == nil || *counts.MatchingManual != 0 {
			t.Errorf("%s: want one matching failure and zero manual groups, got %+v", phase, counts)
		}
	}
	checkPending("before cleanup")
	cleanup()
	if _, err := repository.GetOperation(ctx, earlierRun); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("earlier matching operation after cleanup: %v; want no rows", err)
	}
	receipt, err := repository.ReadOperationCompletionReceipt(ctx, earlierRun)
	if err != nil || receipt.Kind != "matching_evaluation_v1" {
		t.Fatalf("earlier matching receipt = %+v, %v", receipt, err)
	}
	checkPending("after cleanup")
	assertRetired(false)
	if ok, err := repository.AcknowledgePublicationReconciliationUnpublished(ctx, release, guard); err != nil || !ok {
		t.Fatalf("settle publication reconciliation: %t, %v", ok, err)
	}

	// Without the receipt, cleanup must retain the graph and leave the scan open.
	exec(`DELETE FROM operation_completion_receipt WHERE operation_id=?`, earlierRun)
	cleanup()
	assertStoredResult(followupScan, false)
	assertRetired(false)
	if got := snapshot(followupScan).Status; got.CompletionState != persistence.ScanPipelineCompletionUnproven || got.FinishedAt != nil || got.Frozen {
		t.Fatalf("without earlier matching proof: %+v", got)
	}
	if _, err := db.NewInsert().Model(receipt).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if got := snapshot(followupScan).Status; got.CompletionState != persistence.ScanPipelineCompletionComplete || got.Frozen {
		t.Fatalf("before fallback retirement: %+v", got)
	}

	// Sharing the same group does not attribute a later run after the
	// first disposition. This unfinished scan must not hold the graph.
	unrelatedScan := uuid.New()
	exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot) VALUES (?,'scan_source','running','running','{}')`, unrelatedScan)
	exec(`INSERT INTO scan_pipeline_run(scan_operation_id,scan_attempt,started_at) VALUES (?,1,clock_timestamp())`, unrelatedScan)
	exec(`INSERT INTO scan_pipeline_match_request VALUES (?,1,?,1,false)`, unrelatedScan, matchedGroup)
	exec(`INSERT INTO scan_pipeline_match_admission(group_id,generation,acknowledged_at) VALUES (?,1,clock_timestamp())`, matchedGroup)
	cleanup()
	assertRetired(true)
	assertStoredResult(unrelatedScan, false)
	for _, scanID := range []uuid.UUID{scan, followupScan} {
		assertStoredResult(scanID, true)
		settled := snapshot(scanID).Status
		if !settled.Frozen || settled.CompletionState != persistence.ScanPipelineCompletionComplete || settled.FinishedAt == nil ||
			settled.Matching.TerminalErrors != 1 || settled.Matching.Pending != 0 || settled.Publication.Pending != 0 {
			t.Fatalf("after retirement scan=%s status=%+v; want frozen terminal failure", scanID, settled)
		}
	}
}

type currentFallbackRetirementFixture struct {
	fallbackSQLRun
	child *persistence.Operation
}

// Use real current admission, search proof, and publication. Warm canonical
// cards keep the fixture independent of HTTP and extra provider jobs.
func seedCurrentFallbackRetirement(t *testing.T) currentFallbackRetirementFixture {
	t.Helper()
	f := seedFallbackSQLRun(t, true)
	ctx, db, repository := f.ctx, f.db, f.repository
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.NewRaw(query, args...).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO app_setting(setting_name,setting_value)
		VALUES ('musicbrainz_mode','self-hosted'),('musicbrainz_base_url','https://musicbrainz.example')
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`)

	releaseID, recordingID := uuid.NewString(), uuid.NewString()
	seedCurrentFallbackEdition(t, f, releaseID, recordingID, false)
	cache := persistence.NewProviderCacheRepository(db)
	client := openScanEnqueueRiver(t, db)
	repository.SetRiverInserter(client)
	provider := currentFallbackProviderFixture{sourceID: f.sourceID, identity: f.identity, providerID: f.admission.Source.ProviderID}
	acquisition := service.NewMatchingAcquisitionService(repository, provider, client)
	worker := jobs.NewCurrentFallbackCalculationWorker(acquisition, repository, service.NewOperations(repository))
	for index := range readFallbackFixturePlan(t, f).Stages {
		stageReleaseID, stageRecordingID := "", ""
		if index == 0 {
			stageReleaseID, stageRecordingID = releaseID, recordingID
		}
		search := acceptFallbackFixtureSearch(t, f, cache, index, stageReleaseID, stageRecordingID)
		// The accepted fact drives matching. Supply the completed provider
		// delivery state as well so retirement can exercise every proof hold.
		exec(`UPDATE operation SET state='succeeded',stage='provider_response_saved',finished_at=now(),provider_delivery_claimed_at=NULL
			WHERE id=?`, search.ID)
		exec(`UPDATE matching_provider_dependency SET terminal_outcome='succeeded',settled_at=now()
			WHERE parent_run_id=? AND request_id=?`, f.runID, search.ID)
		exec(`UPDATE river_job SET state='completed',finalized_at=now() WHERE id=?`, *search.RiverJobID)
		wakeID := currentFallbackRunningJob(t, f)
		if handled, changed, err := acquisition.ContinueCurrentFallbackWake(ctx, f.runID, wakeID, 1); err != nil || !handled || !changed {
			t.Fatalf("advance fallback stage %d: handled=%v changed=%v err=%v", index, handled, changed, err)
		}
		exec(`UPDATE river_job SET state='completed',finalized_at=now() WHERE id=?`, wakeID)
	}
	scoreID := currentFallbackRunningJob(t, f)
	if err := worker.Work(ctx, &river.Job[persistence.CurrentFallbackCalculationJobArgs]{
		JobRow: &rivertype.JobRow{ID: scoreID, Attempt: 1},
		Args:   persistence.CurrentFallbackCalculationJobArgs{OperationID: f.runID},
	}); err != nil {
		t.Fatalf("finish exhausted fallback: %v", err)
	}
	exec(`UPDATE river_job SET state='completed',finalized_at=now() WHERE id=?`, scoreID)
	var childID uuid.UUID
	if err := db.NewRaw(`SELECT request.apply_operation_id FROM matching_apply_request request
		JOIN incoming_match_evaluation evaluation ON evaluation.group_id=request.group_id
			AND evaluation.evaluation_revision=request.evaluation_revision AND evaluation.target_run_id=request.parent_run_id
		WHERE request.parent_run_id=? AND request.group_id=? AND request.schema_version=?
			AND evaluation.result_kind=? AND evaluation.current_fallback_input->>'completion'='exhausted' AND evaluation.current_fallback_input->>'selected_stage_index' IS NOT NULL`,
		f.runID, f.admission.GroupID, persistence.CurrentArtistApplySchemaVersion, persistence.MatchingFallbackCurrentResultKind).Scan(ctx, &childID); err != nil {
		t.Fatalf("read current full-edition result and its schema-3 apply request: %v", err)
	}
	child, err := repository.GetOperation(ctx, childID)
	if err != nil || child == nil || child.RiverJobID == nil || child.State != "queued" {
		t.Fatalf("read queued schema-3 apply: %+v, %v", child, err)
	}
	return currentFallbackRetirementFixture{fallbackSQLRun: f, child: child}
}

func settleRetirementApply(t *testing.T, ctx context.Context, db *bun.DB, child *persistence.Operation, groupID uuid.UUID, outcome string, finishedAt time.Time) {
	t.Helper()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewRaw(`UPDATE operation SET state='succeeded',stage=?,finished_at=?,updated_at=? WHERE id=?`,
			outcome, finishedAt, finishedAt, child.ID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO matching_apply_receipt(apply_operation_id,group_id,outcome,applied_at)
			VALUES (?,?,?,?)`, child.ID, groupID, outcome, finishedAt).Exec(ctx); err != nil {
			return err
		}
		_, err := tx.NewRaw(`UPDATE river_job SET state='completed',finalized_at=? WHERE id=?`, finishedAt, *child.RiverJobID).Exec(ctx)
		return err
	}); err != nil {
		t.Fatalf("seed settled schema-3 apply lineage: %v", err)
	}
}

func ageFallbackProviderDependencies(t *testing.T, ctx context.Context, db *bun.DB, parentID uuid.UUID, finishedAt time.Time) {
	t.Helper()
	if _, err := db.NewRaw(`UPDATE operation SET finished_at=?,updated_at=? WHERE id IN
		(SELECT request_id FROM matching_provider_dependency WHERE parent_run_id=?)`, finishedAt, finishedAt, parentID).Exec(ctx); err != nil {
		t.Fatalf("age terminal provider dependency operations: %v", err)
	}
	if _, err := db.NewRaw(`UPDATE river_job job SET state='completed',finalized_at=? FROM operation child
		JOIN matching_provider_dependency dependency ON dependency.request_id=child.id
		WHERE dependency.parent_run_id=? AND job.id=child.river_job_id`, finishedAt, parentID).Exec(ctx); err != nil {
		t.Fatalf("age terminal provider dependency jobs: %v", err)
	}
}

func assertFallbackRetirementGraph(t *testing.T, ctx context.Context, db interface {
	NewRaw(string, ...any) *bun.RawQuery
}, parentID, childID uuid.UUID, retained bool) {
	t.Helper()
	counts := readFallbackRetirementCounts(t, ctx, db, parentID, childID)
	for name, count := range counts {
		if !retained && name == "apply_receipt" {
			if count != 1 {
				t.Fatalf("retirement lost the settled apply receipt: count=%d", count)
			}
			continue
		}
		if !retained && count != 0 {
			t.Fatalf("retirement closure %s count=%d retained=%v, want zero", name, count, retained)
		}
	}
	if retained {
		for _, name := range []string{"parent_operation", "child_operation", "run", "acquisition", "acquisition_phase", "stage_fact", "search_receipt", "request_registration", "apply_request", "apply_receipt", "provider_dependency", "target", "delivery"} {
			if counts[name] <= 0 {
				t.Fatalf("retained retirement closure %s count=%d, want positive", name, counts[name])
			}
		}
	}
}

func readFallbackRetirementCounts(t *testing.T, ctx context.Context, db interface {
	NewRaw(string, ...any) *bun.RawQuery
}, parentID, childID uuid.UUID) map[string]int {
	t.Helper()
	counts := make(map[string]int)
	queries := []struct {
		name  string
		query string
		id    uuid.UUID
	}{
		{"parent_operation", `SELECT count(*) FROM operation WHERE id=?`, parentID},
		{"child_operation", `SELECT count(*) FROM operation WHERE id=?`, childID},
		{"run", `SELECT count(*) FROM matching_run WHERE id=?`, parentID},
		{"acquisition", `SELECT count(*) FROM matching_acquisition WHERE run_id=?`, parentID},
		{"acquisition_phase", `SELECT count(*) FROM matching_acquisition_phase WHERE run_id=?`, parentID},
		{"stage_fact", `SELECT count(*) FROM matching_fallback_stage_fact WHERE run_id=?`, parentID},
		{"search_receipt", `SELECT count(*) FROM matching_fallback_search_receipt WHERE run_id=?`, parentID},
		{"request_registration", `SELECT count(*) FROM matching_fallback_request_registration WHERE run_id=?`, parentID},
		{"apply_request", `SELECT count(*) FROM matching_apply_request WHERE parent_run_id=?`, parentID},
		{"apply_receipt", `SELECT count(*) FROM matching_apply_receipt WHERE apply_operation_id=?`, childID},
		{"provider_dependency", `SELECT count(*) FROM matching_provider_dependency WHERE parent_run_id=?`, parentID},
		{"target", `SELECT count(*) FROM matching_run_target WHERE run_id=?`, parentID},
		{"delivery", `SELECT count(*) FROM matching_delivery WHERE run_id=?`, parentID},
	}
	for _, item := range queries {
		var count int
		if err := db.NewRaw(item.query, item.id).Scan(ctx, &count); err != nil {
			t.Fatalf("read retirement count %s: %v", item.name, err)
		}
		counts[item.name] = count
	}
	return counts
}

func assertFallbackRetirementBaseline(t *testing.T, counts map[string]int, hasApplyReceipt bool) {
	t.Helper()
	for _, name := range []string{
		"acquisition", "acquisition_phase", "stage_fact", "search_receipt",
		"request_registration", "apply_request", "provider_dependency", "target", "delivery",
	} {
		if counts[name] <= 0 {
			t.Fatalf("retirement baseline %s count=%d, want a positive persisted proof", name, counts[name])
		}
	}
	if counts["retirement_authorization"] != 0 {
		t.Fatalf("retirement baseline authorization count=%d, want zero before authorized cleanup", counts["retirement_authorization"])
	}
	wantReceipt := 0
	if hasApplyReceipt {
		wantReceipt = 1
	}
	if counts["apply_receipt"] != wantReceipt {
		t.Fatalf("retirement baseline apply receipt count=%d, want %d", counts["apply_receipt"], wantReceipt)
	}
}

func assertFallbackRetirementHeld(t *testing.T, ctx context.Context, db interface {
	NewRaw(string, ...any) *bun.RawQuery
}, parentID, childID uuid.UUID, baseline map[string]int) {
	t.Helper()
	current := readFallbackRetirementCounts(t, ctx, db, parentID, childID)
	for name, count := range baseline {
		if current[name] != count {
			t.Fatalf("held retirement closure %s count=%d, baseline=%d", name, current[name], count)
		}
	}
}

func assertRetiredOperationsMissing(t *testing.T, ctx context.Context, repository *persistence.SetupManagerRepository, parentID, childID uuid.UUID) {
	t.Helper()
	for _, id := range []uuid.UUID{parentID, childID} {
		if _, err := repository.GetOperation(ctx, id); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("retired operation %s lookup error=%v, want sql.ErrNoRows", id, err)
		}
	}
}
