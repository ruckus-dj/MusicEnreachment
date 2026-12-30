//go:build integration

package persistence_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/jobs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

// Commit the competing receipt once the reader has acquired its snapshot.
type controlReceiptCommit struct {
	writer bun.Tx
	done   bool
	err    error
}

func (*controlReceiptCommit) BeforeQuery(ctx context.Context, _ *bun.QueryEvent) context.Context {
	return ctx
}

func (h *controlReceiptCommit) AfterQuery(_ context.Context, event *bun.QueryEvent) {
	if !h.done && event.Err == nil && strings.HasPrefix(strings.ToUpper(strings.TrimSpace(event.Query)), "SELECT") {
		h.done = true
		h.err = h.writer.Commit()
	}
}

func TestPublishCurrentArtistCalculationForDeliveryPostgreSQL(t *testing.T) {
	// Keep this test serial while intercepting the default HTTP transport.
	transport := &rejectDiscographyHTTP{}
	original := http.DefaultTransport
	http.DefaultTransport = transport
	defer func() { http.DefaultTransport = original }()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	fixture := newIncomingMatchFixture(t, ctx, db)
	setup := persistence.NewSetupManagerRepository(db)
	inserter := openScanEnqueueRiver(t, db)
	setup.SetRiverInserter(inserter)
	results := persistence.NewIncomingMatchCandidateRepository(db)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	queue := func() string {
		t.Helper()
		var versions string
		if err := db.NewRaw(`SELECT jsonb_agg(jsonb_build_array(id,xmin) ORDER BY id)::text FROM river_job`).Scan(ctx, &versions); err != nil {
			t.Fatal(err)
		}
		return versions
	}
	control := func(kind string, want int) persistence.MatchingControl {
		t.Helper()
		before := queue()
		first, err := persistence.ReadMatchingControl(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		if n := first.Count(kind); n != want {
			t.Fatalf("control: expected %d %s observations, got %d", want, kind, n)
		}
		if first.Count("failed_lookup") != 3 || (kind != "incomplete" && first.Count("incomplete") != 0) {
			t.Fatal("control conflated historical lookup failures with missing cards")
		}
		second, err := persistence.ReadMatchingControl(ctx, db)
		if err != nil || !first.SameSnapshot(second) || !second.SameSnapshot(first) {
			t.Fatalf("control changed on repeat (%s): %v", kind, err)
		}
		if queue() != before {
			t.Fatal("control changed River jobs")
		}
		if transport.calls.Load() != 0 {
			t.Fatal("unexpected HTTP during control")
		}
		return first
	}
	exec(`INSERT INTO app_setting(setting_name,setting_value)
		VALUES ('musicbrainz_mode','self-hosted'),('musicbrainz_base_url','https://musicbrainz.example')
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`)
	exec(`DELETE FROM provider_response_cache WHERE provider_source_id=?`, fixture.source)
	setRecording := func(title string, fetchOrder int) {
		t.Helper()
		const recording = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
		exec(`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,fields,field_evidence,authority,fetch_order,complete)
			VALUES (?,?,'recording',?,?,jsonb_build_object('title',?::text,'artist-credit','[]'::jsonb),
				'{"__direct_recording_lookup":{"authority":3,"fetch_order":2},"artist-credit":{"authority":3,"fetch_order":2},
				"name":{"authority":3,"fetch_order":2},"title":{"authority":3,"fetch_order":2}}',3,?,true)
			ON CONFLICT (provider_source_id,entity_kind,provider_key)
			DO UPDATE SET name=EXCLUDED.name,fields=EXCLUDED.fields,field_evidence=EXCLUDED.field_evidence,
				fetch_order=EXCLUDED.fetch_order,complete=true`, fixture.source, fixture.provider, recording, title, title, fetchOrder)
	}

	type delivery struct {
		runID uuid.UUID
		jobID int64
	}
	evaluation := fixture.evaluation(nil)
	var generation int64
	newDelivery := func(mode string) delivery {
		t.Helper()
		generation++
		d := delivery{runID: uuid.New()}
		if err := db.NewRaw(`INSERT INTO river_job(kind,args,state,attempt)
			VALUES ('matching_evaluation_v1',jsonb_build_object('operation_id',?::text),'running',1) RETURNING id`,
			d.runID).Scan(ctx, &d.jobID); err != nil {
			t.Fatal(err)
		}
		exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,attempt,river_job_id)
			VALUES (?,'matching_evaluation_v1','running','running','{}',1,?)`, d.runID, d.jobID)
		exec(`INSERT INTO matching_run(id,operation_id,plan_admission_key,plan_digest,immutable_plan,
			grouping_revision,grouping_epoch,provider_source_id,provider_configuration_identity,
			state,execution_epoch,current_river_job_id,active_river_job_id,active_river_attempt,active_execution_epoch)
			VALUES (?,?,?,?,jsonb_build_object('mode',?::text),?,?,?,?,'running',1,?,?,1,1)`,
			d.runID, d.runID, d.runID.String(), make([]byte, 32), mode, fixture.groupingEpoch, fixture.groupingEpoch,
			fixture.source, evaluation.Provider.ConfigurationIdentity, d.jobID, d.jobID)
		exec(`INSERT INTO matching_run_target(run_id,group_id,captured_group_revision,target_generation)
			VALUES (?,?,'superseded admission capture',?)`, d.runID, fixture.group.ID, generation)
		exec(`INSERT INTO incoming_matching_generation(group_id,high_water,current_run_id)
			VALUES (?,?,?) ON CONFLICT(group_id) DO UPDATE SET high_water=EXCLUDED.high_water,current_run_id=EXCLUDED.current_run_id,
			reconciled_generation=incoming_matching_generation.requested_generation`,
			fixture.group.ID, generation, d.runID)
		exec(`INSERT INTO matching_delivery(run_id,river_job_id,operation_attempt) VALUES (?,?,1)`, d.runID, d.jobID)
		return d
	}
	read := func() persistence.CurrentArtistCalculationStart {
		t.Helper()
		start, err := setup.ReadCurrentArtistCalculationStart(ctx, uuid.Nil, fixture.group.ID, fixture.releaseKeys[:1])
		if err != nil {
			t.Fatal(err)
		}
		return start
	}
	claim := persistence.MatchingDeliveryClaim{ExecutionEpoch: 1, RiverAttempt: 1}
	var result persistence.CurrentArtistCalculationResult
	calculateUnique := func(start persistence.CurrentArtistCalculationStart) persistence.CurrentArtistCalculationResult {
		t.Helper()
		calculated, err := service.CalculateCurrentArtistResult(ctx, start.CurrentArtistCalculationInput)
		if err != nil {
			t.Fatal(err)
		}
		decision, err := service.DecodeMatchingDecision(calculated.Evidence)
		if err != nil || decision.Outcome != service.MatchingDecisionOutcomeUnique || len(decision.Assignments) != 2 {
			t.Fatalf("expected two unique positions: %+v, %v", decision, err)
		}
		return calculated
	}
	publish := func(d delivery, start persistence.CurrentArtistCalculationStart, claim persistence.MatchingDeliveryClaim, wantChange bool, wantErr error) {
		t.Helper()
		change, err := setup.PublishCurrentArtistCalculationForDelivery(ctx, d.runID, 1, d.jobID, claim, start, result)
		if change != wantChange || !errors.Is(err, wantErr) {
			t.Fatalf("publish at %d: changed=%v err=%v, want %v/%v", start.Order, change, err, wantChange, wantErr)
		}
		if errors.Is(err, persistence.ErrCurrentArtistCalculationInputsChanged) != (wantErr == persistence.ErrCurrentArtistCalculationInputsChanged) {
			t.Fatalf("publish at %d: incorrect input-drift classification: %v", start.Order, err)
		}
		if wantErr == persistence.ErrCurrentArtistCalculationInputsChanged && !errors.Is(err, persistence.ErrIncomingMatchConflict) {
			t.Fatalf("input drift must also be an incoming match conflict: %v", err)
		}
	}
	assertCommitted := func(d delivery, start persistence.CurrentArtistCalculationStart) string {
		t.Helper()
		header, _ := mustIncomingMatchResult(t, ctx, results, fixture.group.ID)
		if header.ResultKind != persistence.MatchingArtistCurrentResultKind || header.FenceVersion != 3 ||
			header.CalcOrder == nil || *header.CalcOrder != start.Order || header.TargetRunID != d.runID ||
			!reflect.DeepEqual(header.CurrentArtistInput, &start.Witness) {
			t.Fatalf("unexpected current result: %#v", header)
		}
		var clean, consumed bool
		var order int64
		var locations, members, applies int
		if err := db.NewRaw(`SELECT
			provider_fences IS NULL AND cache_key IS NULL AND cache_revision IS NULL AND provider_snapshot_revision IS NULL
				AND target_capture IS NULL AND target_capture_digest IS NULL AND canonical_dependencies IS NULL,
			(SELECT consumed_at IS NOT NULL FROM matching_delivery WHERE run_id=?),
			(SELECT committed_current_artist_order FROM incoming_matching_generation WHERE group_id=?),
			(SELECT count(*) FROM incoming_match_evaluation_location WHERE group_id=?),
			(SELECT count(*) FROM incoming_match_evaluation_member WHERE group_id=?),
			(SELECT count(*) FROM matching_apply_request WHERE group_id=? AND parent_run_id=?)
			FROM incoming_match_evaluation WHERE group_id=?`, d.runID, fixture.group.ID, fixture.group.ID,
			fixture.group.ID, fixture.group.ID, d.runID, fixture.group.ID).Scan(ctx, &clean, &consumed, &order, &locations, &members, &applies); err != nil {
			t.Fatal(err)
		}
		outcome, err := service.DecodeMatchingDecision(header.EvaluationEvidence)
		if err != nil {
			t.Fatal(err)
		}
		wantApplies := 0
		if outcome.Outcome == service.MatchingDecisionOutcomeUnique {
			wantApplies = 1
		}
		if !clean || !consumed || order != start.Order || locations != 2 || members != 2 || applies != wantApplies {
			t.Fatalf("unexpected committed result: NULL legacy gates=%v consumed=%v order=%d locations=%d members=%d applies=%d",
				clean, consumed, order, locations, members, applies)
		}
		return header.EvaluationRevision
	}

	// Acquire under A but calculate under B. Neither the old admission target
	// nor a later start (even on another admission) is a publication CAS.
	setRecording("A", 2)
	old := newDelivery("automatic")
	// An unrelated older provider child is not an input to this calculation.
	pendingChild := uuid.New()
	pendingKey := "release-lookup:" + fixture.releaseKeys[1]
	exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,
		provider_source_id,provider_configuration_identity,provider_cache_key)
		VALUES (?,'provider_release_lookup','queued','queued',jsonb_build_object('schema_version',1,'mbid',?::text),?,?,?)`,
		pendingChild, fixture.releaseKeys[1], fixture.source, evaluation.Provider.ConfigurationIdentity, pendingKey)
	exec(`INSERT INTO matching_provider_dependency(parent_run_id,request_id,cache_key)
		VALUES (?,?,?)`, old.runID, pendingChild, pendingKey)
	const usedRecording = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	const otherRecording = "88888888-8888-4888-8888-888888888888"
	failedRecording := func(mbid string) uuid.UUID {
		t.Helper()
		id := uuid.New()
		key := "recording-lookup:" + mbid
		exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,provider_source_id,
			provider_configuration_identity,provider_cache_key,finished_at,safe_error)
			VALUES (?,'provider_recording_lookup','failed','failed',jsonb_build_object('mbid',?::text),?,?,?,clock_timestamp(),'lookup failed')`,
			id, mbid, fixture.source, evaluation.Provider.ConfigurationIdentity, key)
		exec(`INSERT INTO matching_provider_dependency(parent_run_id,request_id,cache_key,terminal_outcome,settled_at)
			VALUES (?,?,?,'failed',clock_timestamp())`, old.runID, id, key)
		return id
	}
	exactChild := failedRecording(usedRecording)
	sameKeyOtherRequest := failedRecording(usedRecording)
	otherManifestChild := failedRecording(otherRecording)
	exec(`INSERT INTO matching_acquisition(run_id,intent_version,intent,intent_digest,current_phase,revision)
		VALUES (?,2,'{}',?,?,2)`, old.runID, make([]byte, 32), persistence.MatchingAcquisitionCurrentArtistCalculation)
	exec(`INSERT INTO matching_acquisition_phase(run_id,revision,phase,input,output,response_provenance)
		VALUES (?,1,?,'{}',jsonb_build_object('recording_lookups',jsonb_build_array(
			jsonb_build_object('request_id',?::uuid,'recording_id',?::text),
			jsonb_build_object('request_id',?::uuid,'recording_id',?::text)),
			'recording_hydration_deadline',clock_timestamp()),'[]')`,
		old.runID, persistence.MatchingAcquisitionArtistRecordingHydration, exactChild, usedRecording, otherManifestChild, otherRecording)
	scanID := uuid.New()
	exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
		VALUES (?,'scan_source','succeeded','finished','{}',clock_timestamp())`, scanID)
	exec(`INSERT INTO scan_pipeline_run(scan_operation_id,scan_attempt,started_at,scan_finished_at)
		VALUES (?,1,clock_timestamp(),clock_timestamp())`, scanID)
	exec(`INSERT INTO scan_pipeline_match_request VALUES (?,1,?,1,false)`, scanID, fixture.group.ID)
	exec(`INSERT INTO scan_pipeline_match_admission(group_id,generation,run_id,acknowledged_at)
		VALUES (?,1,?,clock_timestamp())`, fixture.group.ID, old.runID)
	assertScanFailures := func(want int) {
		t.Helper()
		scan, err := persistence.NewSourceInventoryRepository(db).ReadScanPipelineStatusReadOnly(ctx, scanID, 1)
		if err != nil || scan.Matching.TerminalErrors != want {
			t.Fatalf("scan matching failures: %+v, %v; want %d", scan.Matching, err, want)
		}
	}
	setRecording("B", 3)
	olderStart := read()
	if got := olderStart.Materializations[0].Tracks[0].RecordingTitle; got != "B" {
		t.Fatalf("calculation read %q, want B", got)
	}
	result, err := service.CalculateCurrentArtistResult(ctx, olderStart.CurrentArtistCalculationInput)
	if err != nil {
		t.Fatal(err)
	}
	newer := newDelivery("automatic")
	newerStart := read()
	publish(old, olderStart, persistence.MatchingDeliveryClaim{ExecutionEpoch: 1, RiverAttempt: 2}, false, nil)
	assertScanFailures(3)
	// A stale discovery-only dependency must not survive the fresh graph
	// read merely because the detached scoring witness still matches.
	changedSet := olderStart
	changedSet.RecordingIDs = map[string]uuid.UUID{usedRecording: olderStart.RecordingIDs[usedRecording], otherRecording: uuid.New()}
	publish(old, changedSet, claim, false, persistence.ErrCurrentArtistCalculationInputsChanged)
	publish(old, olderStart, claim, true, nil)
	oldRevision := assertCommitted(old, olderStart)
	assertScanFailures(2)
	control("score_rejected", 1)
	var used, independent, truthful bool
	if err := db.NewRaw(`SELECT current_calculation_recording_used,
		NOT EXISTS (SELECT 1 FROM matching_provider_dependency WHERE request_id IN (?,?) AND current_calculation_recording_used),
		terminal_outcome='failed' AND settled_at IS NOT NULL AND
			(SELECT state='failed' FROM operation WHERE id=dependency.request_id)
		FROM matching_provider_dependency dependency WHERE parent_run_id=? AND request_id=?`,
		sameKeyOtherRequest, otherManifestChild, old.runID, exactChild).Scan(ctx, &used, &independent, &truthful); err != nil ||
		!used || !independent || !truthful {
		t.Fatalf("historical recording use: stamped=%v independent=%v truthful=%v err=%v", used, independent, truthful, err)
	}
	var pending bool
	if err := db.NewRaw(`SELECT terminal_outcome IS NULL FROM matching_provider_dependency
		WHERE parent_run_id=? AND request_id=?`, old.runID, pendingChild).Scan(ctx, &pending); err != nil || !pending {
		t.Fatalf("independent provider child should stay pending: %v, %v", pending, err)
	}
	publish(old, olderStart, claim, false, nil)
	if replayRevision := assertCommitted(old, olderStart); replayRevision != oldRevision {
		t.Fatalf("duplicate publication replaced revision %q with %q", oldRevision, replayRevision)
	}

	// Real graph changes discard in-flight work, not the last good result.
	setRecording("C", 4)
	publish(newer, newerStart, claim, false, persistence.ErrCurrentArtistCalculationInputsChanged)
	assertCommitted(old, olderStart)
	staleTarget := read()
	exec(`UPDATE media_metadata_result SET observed_tags=observed_tags || '{"ALBUM":["changed comparison tag"]}'::jsonb`)
	publish(newer, staleTarget, claim, false, persistence.ErrCurrentArtistCalculationInputsChanged)
	assertCommitted(old, olderStart)
	exec(`UPDATE media_metadata_result SET observed_tags=observed_tags || '{"ALBUM":["Fixture Album"]}'::jsonb`)

	// Two distinct release positions share a recording. Match each file
	// by its track metadata even when the recording title changes.
	lookup := json.RawMessage(`{"id":"` + fixture.releaseKeys[0] + `","title":"Fixture Album",
		"artist-credit":[{"name":"Fixture Artist","artist":{"id":"cccccccc-cccc-4ccc-8ccc-cccccccccccc","name":"Fixture Artist"}}],
		"media":[{"position":1,"track-count":2,"track-offset":0,"tracks":[
			{"id":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","position":1,"title":"Fixture Track","number":"1","recording":{"id":"` + usedRecording + `","title":"Embedded"}},
			{"id":"cccccccc-bbbb-4bbb-8bbb-bbbbbbbbbbbb","position":2,"title":"Second Position","number":"2","recording":{"id":"` + usedRecording + `","title":"Embedded"}}]}]}`)
	graph, err := service.NormalizeMusicBrainzReleaseLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: lookup}})
	if err != nil {
		t.Fatal(err)
	}
	cache := persistence.NewProviderCacheRepository(db)
	ticket, err := cache.BeginRefresh(ctx, fixture.source, "release-lookup:"+fixture.releaseKeys[0], evaluation.Provider.ConfigurationIdentity)
	if err != nil {
		t.Fatal(err)
	}
	if err := cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{Ticket: ticket, FetchedAt: time.Now().UTC(), Payload: lookup, Graph: graph}); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE media_metadata_result m SET observed_tags=m.observed_tags ||
		'{"ALBUMARTIST":["Fixture Artist"],"DISCNUMBER":["1"]}'::jsonb ||
		CASE WHEN step.work_id=? THEN '{"TITLE":["Fixture Track"],"TRACKNUMBER":["1"]}'::jsonb
			ELSE '{"TITLE":["Second Position"],"TRACKNUMBER":["2"]}'::jsonb END
		FROM source_analysis_step step WHERE step.success_metadata_result_id=m.id AND step.work_id IN (?,?)`,
		fixture.workA, fixture.workA, fixture.workB)
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('matching_pair_threshold','0.8')
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`)
	setRecording("C", 4)
	newerStart = read()
	newest := newDelivery("automatic")
	newestStart := read()
	// Churn the raw group revision and provider provenance without changing
	// effective values. The saved witness reports the live active revision.
	exec(`UPDATE incoming_group SET revision=revision || '-refreshed' WHERE id=?`, fixture.group.ID)
	setRecording("C", 5)
	live := read()
	if live.Witness.ActiveGroupRevision == newestStart.Witness.ActiveGroupRevision ||
		live.Witness.TargetSHA256 != newestStart.Witness.TargetSHA256 ||
		live.Witness.EffectiveGraphSHA256 != newestStart.Witness.EffectiveGraphSHA256 {
		t.Fatalf("expected only presentation revision to change: before=%+v live=%+v", newestStart.Witness, live.Witness)
	}
	result = calculateUnique(newestStart)
	for _, invalid := range []persistence.CurrentArtistCalculationResult{
		{GroupID: result.GroupID, MemberIDs: result.MemberIDs, Evidence: result.Evidence},
		{GroupID: result.GroupID, ReleaseIDs: result.ReleaseIDs, MemberIDs: []domain.MediaVariantID{result.MemberIDs[0], result.MemberIDs[0]}, Evidence: result.Evidence},
	} {
		if changed, err := setup.PublishCurrentArtistCalculationForDelivery(ctx, newest.runID, 1, newest.jobID, claim, newestStart, invalid); changed || err == nil {
			t.Fatalf("bad publication scope: changed=%v err=%v", changed, err)
		}
	}
	assertCommitted(old, olderStart)
	setup.SetRiverInserter(nil)
	if changed, err := setup.PublishCurrentArtistCalculationForDelivery(ctx, newest.runID, 1, newest.jobID, claim, newestStart, result); changed || err == nil {
		t.Fatalf("publication without an apply inserter: changed=%v err=%v", changed, err)
	}
	assertCommitted(old, olderStart)
	setup.SetRiverInserter(inserter)
	publish(newest, newestStart, claim, true, nil)
	newestStart.Witness = live.Witness
	assertCommitted(newest, newestStart)
	lostGraph := newDelivery("automatic")
	lostGraphStart := read()
	exec(`DELETE FROM provider_source_entity WHERE provider_source_id=? AND entity_kind='recording'`, fixture.source)
	control("incomplete", 1)
	publish(newer, newerStart, claim, false, persistence.ErrIncomingMatchConflict)
	publish(lostGraph, lostGraphStart, claim, false, persistence.ErrCurrentArtistCalculationInputsChanged)
	setRecording("C", 5)
	assertCommitted(newest, newestStart)

	manualRun := newDelivery("manual")
	manualStart := read()
	publish(manualRun, manualStart, claim, false, nil)
	exec(`INSERT INTO incoming_group_matching_authority(group_id,mode,revision) VALUES (?,'manual',1)`, fixture.group.ID)
	automatic := newDelivery("automatic")
	publish(automatic, manualStart, claim, false, persistence.ErrIncomingMatchConflict)
	publish(newest, newestStart, claim, false, nil)
	assertCommitted(newest, newestStart)

	// Model an existing review receipt before its evaluation is replaced.
	exec(`INSERT INTO matching_apply_receipt(apply_operation_id,group_id,outcome)
		SELECT apply_operation_id,group_id,'review_required' FROM matching_apply_request WHERE parent_run_id=?`, newest.runID)

	// A genuinely evaluated empty shortlist still saves every active member.
	exec(`UPDATE incoming_group_matching_authority SET mode='automatic',revision=2 WHERE group_id=?`, fixture.group.ID)
	empty, err := setup.ReadCurrentArtistCalculationStart(ctx, uuid.Nil, fixture.group.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	result, err = service.CalculateCurrentArtistResult(ctx, empty.CurrentArtistCalculationInput)
	if err != nil {
		t.Fatal(err)
	}
	outcome, err := service.DecodeMatchingDecision(result.Evidence)
	if err != nil || outcome.Outcome != service.MatchingDecisionOutcomeInfeasible {
		t.Fatalf("empty shortlist outcome: %+v, %v", outcome, err)
	}
	publish(automatic, empty, claim, true, nil)
	assertCommitted(automatic, empty)
	if err := setup.ValidateCatalogMissForTest(ctx, fixture.group.ID, automatic.runID); err != nil {
		t.Fatalf("fresh artist miss should permit Local: %v", err)
	}
	control("no_candidate", 1)
	var replaced int
	if err := persistence.ReadMatchingApplyDiagnostics(ctx, db, func(row persistence.MatchingApplyDiagnostic) {
		if row.Unavailable == "evaluation_replaced" {
			replaced++
		}
	}); err != nil || replaced != 1 {
		t.Fatalf("superseded review should not use the latest evaluation: replaced=%d err=%v", replaced, err)
	}
	// Leave the queued child unprocessed for the real worker.
	exec(`DELETE FROM matching_apply_receipt WHERE apply_operation_id IN
		(SELECT apply_operation_id FROM matching_apply_request WHERE parent_run_id=?)`, newest.runID)

	drift := newDelivery("automatic")
	driftStart := read()
	result = calculateUnique(driftStart)
	publish(drift, driftStart, claim, true, nil)
	assertCommitted(drift, driftStart)
	checkArtistApplyThresholdDrift(t, db, setup, inserter, drift.runID, fixture.group.ID)

	// Admit the requested recalculation under the new threshold.
	last := newDelivery("automatic")
	// The current child can arrive after ACK. Bind it to the real request
	// generation so the worker must record its winner in the same commit.
	exec(`UPDATE matching_run_target target SET reconciliation_generation=g.requested_generation
		FROM incoming_matching_generation g WHERE target.group_id=g.group_id AND target.run_id=?`, last.runID)
	lastStart := read()
	result = calculateUnique(lastStart)
	publish(last, lastStart, claim, true, nil)
	publish(last, lastStart, claim, false, nil)
	assertCommitted(last, lastStart)
	// Model an unresolved receipt on the exact current evaluation. Reading
	// it must not settle the real queued child or materialize its sources.
	selected := control("selected", 1)
	saved, _ := mustIncomingMatchResult(t, ctx, results, fixture.group.ID)
	if selected.Count("file") != 2 || selected.Count("group") != 1 || selected.Count("grouping") != 1 || selected.Count("evaluated_member") != 2 {
		t.Fatal("control omitted the two-file group")
	}
	exec(`UPDATE incoming_grouping_state SET needs_refresh=NOT needs_refresh WHERE singleton`)
	if selected.SameSnapshot(control("selected", 1)) {
		t.Fatal("control missed grouping readiness change")
	}
	exec(`UPDATE incoming_grouping_state SET needs_refresh=NOT needs_refresh WHERE singleton`)
	// The same recording appears twice. Swapping the files must be visible
	// even though every count and the selected edition stay the same.
	decision, err := service.DecodeMatchingDecision(saved.EvaluationEvidence)
	if err != nil {
		t.Fatal(err)
	}
	first, second := &decision.Assignments[0], &decision.Assignments[1]
	first.FileMemberID, second.FileMemberID = second.FileMemberID, first.FileMemberID
	swapped, err := json.Marshal(decision)
	if err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE incoming_match_evaluation SET evaluation_evidence=jsonb_set(evaluation_evidence,'{evaluation_decision}',?::jsonb) WHERE group_id=?`, string(swapped), fixture.group.ID)
	if selected.Equal(control("selected", 1)) {
		t.Fatal("control missed swapped positions")
	}
	exec(`UPDATE incoming_match_evaluation SET evaluation_evidence=?::jsonb WHERE group_id=?`, string(saved.EvaluationEvidence), fixture.group.ID)
	writer, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Rollback() }()
	if _, err := writer.ExecContext(ctx, `INSERT INTO matching_apply_receipt(apply_operation_id,group_id,outcome)
		SELECT apply_operation_id,group_id,'review_required' FROM matching_apply_request WHERE parent_run_id=?`, last.runID); err != nil {
		t.Fatal(err)
	}
	commit := &controlReceiptCommit{writer: writer}
	readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	during, err := persistence.ReadMatchingControl(readCtx, db.WithQueryHook(commit))
	if err != nil || !commit.done || commit.err != nil || !during.SameSnapshot(selected) {
		t.Fatalf("inconsistent control during receipt commit: read=%v committed=%t err=%v", err, commit.done, commit.err)
	}
	// Two threshold changes, the changed target and the committed review.
	if selected.SameSnapshot(control("write_rejected", 4)) {
		t.Fatal("next snapshot missed committed receipt")
	}
	checkReview := func(changed bool) {
		t.Helper()
		var rows []persistence.MatchingApplyDiagnostic
		if err := persistence.ReadMatchingApplyDiagnostics(ctx, db, func(row persistence.MatchingApplyDiagnostic) {
			rows = append(rows, row)
		}); err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0].Unavailable != "" || !rows[0].PlanValid || rows[0].PositionOccupied ||
			rows[0].SourceLinked || rows[0].TargetChanged != changed || rows[0].GraphChanged != changed {
			t.Fatalf("unexpected review observations after change=%t: %+v", changed, rows)
		}
	}
	checkReview(false)
	setRecording("D before apply", 7)
	exec(`UPDATE incoming_group SET revision=revision || '-before-apply' WHERE id=?`, fixture.group.ID)
	checkReview(true)
	exec(`DELETE FROM matching_apply_receipt WHERE apply_operation_id IN
		(SELECT apply_operation_id FROM matching_apply_request WHERE parent_run_id=?)`, last.runID)
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('publication_auto_complete_albums','true')
		ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`)
	// The exact request and its current evaluation are committed. Parent
	// bookkeeping is not authority for the already-admitted child.
	exec(`UPDATE matching_run SET state='waiting_provider' WHERE id=?`, last.runID)
	exec(`UPDATE operation SET state='running',stage='waiting_provider',finished_at=NULL WHERE id=?`, last.runID)
	runCurrentArtistApplyJobs(t, db, setup, newest.runID, last.runID, fixture.provider, fixture.releaseID)
	var appliedOnce bool
	if err := db.NewRaw(`SELECT EXISTS (SELECT 1 FROM incoming_matching_generation
		WHERE group_id=? AND catalog_apply_receipt->>'code'='musicbrainz'
		AND catalog_apply_receipt->>'generation'=requested_generation::text
		AND requested_generation=reconciled_generation)`, fixture.group.ID).Scan(ctx, &appliedOnce); err != nil || !appliedOnce {
		t.Fatalf("missing MusicBrainz receipt after ACK and replay: %v", err)
	}
	applied := control("applied", 1)
	if applied.Count("assignment") != 2 || applied.Count("local_recording") != 1 || applied.Count("local_release") != 1 || applied.Count("local_position") != 2 || applied.Count("position_content") != 2 {
		t.Fatal("control lost applied identities")
	}
	// Check replay inputs independently of the stored evaluation envelope.
	if err := setup.SetCatalogPolicy(ctx, "musicbrainz", 3, true); err != nil {
		t.Fatal(err)
	}
	policy := control("applied", 1)
	if policy.Count("catalog_policy") == 0 || policy.Equal(applied) {
		t.Fatal("control missed catalog policy")
	}
	var album uuid.UUID
	if err := db.NewRaw(`SELECT id FROM local_release`).Scan(ctx, &album); err != nil {
		t.Fatal(err)
	}
	if err := setup.SetMetadataEdition(ctx, album, uuid.Nil, fixture.releaseID); err != nil {
		t.Fatal(err)
	}
	edition := control("applied", 1)
	if edition.Count("metadata_edition") == 0 || edition.Equal(policy) {
		t.Fatal("control missed pinned metadata edition")
	}
	parent, err := setup.GetOperation(ctx, last.runID)
	if err != nil || parent.State != "running" || parent.Stage != "waiting_provider" {
		t.Fatalf("applying child changed parent bookkeeping: %+v, %v", parent, err)
	}
	// Later runs, apply, and deletion of the current artifacts cannot revoke
	// what the original successful calculation consumed.
	exec(`DELETE FROM incoming_match_evaluation WHERE group_id=?`, fixture.group.ID)
	exec(`DELETE FROM provider_source_entity WHERE provider_source_id=? AND entity_kind='recording'`, fixture.source)
	assertScanFailures(2)
}

func runCurrentArtistApplyJobs(t *testing.T, db *bun.DB, setup *persistence.SetupManagerRepository, supersededRun, currentRun, provider, release uuid.UUID) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	type child struct {
		ID       uuid.UUID `bun:"apply_operation_id"`
		ParentID uuid.UUID `bun:"parent_run_id"`
		JobID    int64     `bun:"river_job_id"`
	}
	var children []child
	if err := db.NewRaw(`SELECT request.apply_operation_id,request.parent_run_id,operation.river_job_id
		FROM matching_apply_request request JOIN operation ON operation.id=request.apply_operation_id
		WHERE request.parent_run_id IN (?,?) AND request.schema_version=?`,
		supersededRun, currentRun, persistence.CurrentArtistApplySchemaVersion).Scan(ctx, &children); err != nil || len(children) != 2 {
		t.Fatalf("current artist apply children: %+v, %v", children, err)
	}
	pool, err := pgxpool.New(ctx, testpostgres.URL(t, db))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	workers := river.NewWorkers()
	worker := jobs.NewMatchingApplyWorker(setup, service.NewOperations(setup))
	river.AddWorker(workers, worker)
	river.AddWorker(workers, &jobs.LibraryEditionArtworkWorker{})
	river.AddWorker(workers, &jobs.LibraryArtistPhotoWorker{})
	river.AddWorker(workers, &jobs.PublicationAutoAlbumWorker{})
	client, err := river.NewClient(riverdatabasesql.NewWithPgxListener(db.DB, pool), &river.Config{
		Workers: workers, Queues: map[string]river.QueueConfig{persistence.MatchingLocalQueue: {MaxWorkers: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	setup.SetRiverInserter(client)
	events, unsubscribe := client.Subscribe(river.EventKindJobCompleted, river.EventKindJobFailed)
	defer unsubscribe()
	// A second delivery has created the same release but has not committed
	// yet. The worker must wait before looking up that mapping.
	winner, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = winner.Rollback() }()
	local, err := persistence.CreateConcurrentMatchingRelease(ctx, winner, provider, release, persistence.DecisionOriginMatching)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := client.Stop(shutdown); err != nil {
			t.Error(err)
		}
	}()
	for {
		var blocked bool
		if err := winner.NewRaw(`SELECT EXISTS(SELECT 1 FROM pg_locks
			WHERE locktype='advisory' AND NOT granted AND objsubid=1
			AND objid=hashtext(?)::oid AND pg_backend_pid()=ANY(pg_blocking_pids(pid)))`,
			"frozen-apply-release:"+provider.String()+":"+release.String()).Scan(ctx, &blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := winner.Commit(); err != nil {
		t.Fatal(err)
	}
	await := make(map[int64]bool)
	for _, child := range children {
		await[child.JobID] = true
	}
	for len(await) != 0 {
		select {
		case <-ctx.Done():
			t.Fatalf("worker did not settle current artist jobs: %v", await)
		case event := <-events:
			if event != nil && await[event.Job.ID] {
				if event.Kind != river.EventKindJobCompleted {
					t.Fatalf("current artist job failed: %+v", event.Job.Errors)
				}
				delete(await, event.Job.ID)
			}
		}
	}
	for _, child := range children {
		want, wantAlbums := "stale", 0
		if child.ParentID == currentRun {
			want, wantAlbums = "applied", 1
		}
		var outcome string
		var albums int
		if err := db.NewRaw(`SELECT receipt.outcome,
			(SELECT count(*) FROM scan_pipeline_album WHERE apply_operation_id=receipt.apply_operation_id)
			FROM matching_apply_receipt receipt WHERE receipt.apply_operation_id=?`,
			child.ID).Scan(ctx, &outcome, &albums); err != nil || outcome != want || albums != wantAlbums {
			t.Fatalf("child settlement: outcome=%q album edges=%d err=%v, want %q/%d", outcome, albums, err, want, wantAlbums)
		}
		if changed, err := setup.ApplyMatchingOperation(ctx, child.ID, child.JobID, 1, service.MatchingApplyKey); err != nil || changed {
			t.Fatalf("apply replay: changed=%v err=%v", changed, err)
		}
		if child.ParentID == currentRun {
			var albumDelivery uuid.UUID
			if err := db.NewRaw(`SELECT album_delivery FROM publication_automatic_album WHERE apply_operation_id=?`,
				child.ID).Scan(ctx, &albumDelivery); err != nil {
				t.Fatal(err)
			}
			album, err := setup.ReadPublicationAutoAlbumDelivery(ctx, child.ID, albumDelivery)
			if err != nil || album == nil || len(album.Scope) != 2 {
				t.Fatalf("current artist album grant: %+v, %v", album, err)
			}
			for _, position := range album.Scope {
				if len(position.WorkIDs) != 1 || len(position.Sources) != 1 || position.Sources[0].WorkID != position.WorkIDs[0] {
					t.Fatalf("current artist publication position lacks its exact source: %+v", position)
				}
				source := position.Sources[0]
				selection := persistence.PublicationSourceSelection{WorkID: source.WorkID, LocationID: source.LocationID, MediaVariantID: source.MediaVariantID}
				if err := setup.VerifyAutomaticAlbumPrerequisites(ctx, *album, position.PositionID, selection); err != nil {
					t.Fatalf("validate current artist album without the captured group revision: %v", err)
				}
			}
		}
	}
	var releases []uuid.UUID
	if err := db.NewRaw(`SELECT id FROM local_release`).Scan(ctx, &releases); err != nil || len(releases) != 1 || releases[0] != local {
		t.Fatalf("expected only the competing release: %v, %v", releases, err)
	}
	var title string
	if err := db.NewRaw(`SELECT title FROM local_recording`).Scan(ctx, &title); err != nil || title != "D before apply" {
		t.Fatalf("expected live recording title rather than calculated title: %q, %v", title, err)
	}
}

func claimAcknowledgedMatchingApply(t *testing.T, db *bun.DB, setup *persistence.SetupManagerRepository, runID, groupID uuid.UUID) (uuid.UUID, int64, int64, int64) {
	t.Helper()
	ctx := t.Context()
	var id uuid.UUID
	var jobID, before int64
	var attempt int
	if err := db.NewRaw(`SELECT o.id,o.river_job_id,o.attempt,g.requested_generation
		FROM matching_apply_request r JOIN operation o ON o.id=r.apply_operation_id
		JOIN incoming_matching_generation g ON g.group_id=r.group_id
		WHERE r.parent_run_id=? AND r.group_id=? AND g.requested_generation=g.reconciled_generation
		AND NOT EXISTS (SELECT FROM matching_apply_receipt WHERE apply_operation_id=o.id)`,
		runID, groupID).Scan(ctx, &id, &jobID, &attempt, &before); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='running',attempt=1,attempted_at=now() WHERE id=?`, jobID); err != nil {
		t.Fatal(err)
	}
	epoch, claimed, err := setup.ClaimProviderOperationDelivery(ctx, id, attempt, jobID)
	if err != nil || !claimed {
		t.Fatalf("claim apply: claimed=%v err=%v", claimed, err)
	}
	return id, jobID, epoch, before
}

func checkArtistApplyThresholdDrift(t *testing.T, db *bun.DB, setup *persistence.SetupManagerRepository, client persistence.RiverInserter, runID, groupID uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	set := func(value string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `UPDATE app_setting SET setting_value=? WHERE setting_name='matching_pair_threshold'`, value); err != nil {
			t.Fatal(err)
		}
	}
	// The first change races the locked read. The second precedes Apply.
	// Finally change both the threshold and the discovery target.
	for i, threshold := range []float64{.7, .8, .7} {
		id, jobID, epoch, before := claimAcknowledgedMatchingApply(t, db, setup, runID, groupID)
		switch i {
		case 0:
			set("0.800")
		case 1:
			set("0.8000")
		case 2:
			set("0.7")
			if _, err := db.ExecContext(ctx, `UPDATE media_metadata_result SET observed_tags=observed_tags || '{"ALBUM":["other"]}'::jsonb`); err != nil {
				t.Fatal(err)
			}
		}
		calls := 0
		project := func(ctx context.Context, input persistence.CurrentArtistCalculationInput, header persistence.IncomingMatchEvaluationHeader) (string, error) {
			calls++
			key, err := service.MatchingApplyKey(ctx, input, header)
			if i == 0 && calls == 1 {
				var saved struct {
					Key string `json:"automatic_score_key"`
				}
				if err != nil || json.Unmarshal(header.EvaluationEvidence, &saved) != nil || saved.Key != key || input.PairThreshold != .8 {
					t.Fatalf("equivalent threshold changed projection: %v", err)
				}
				set("0.7")
			}
			return key, err
		}
		if i == 1 {
			// A failed handoff must not commit even the stale receipt.
			setup.SetRiverInserter(nil)
			if _, err := setup.ApplyMatchingOperation(ctx, id, jobID, epoch, project); err == nil {
				t.Fatal("lost cache-only handoff")
			}
			setup.SetRiverInserter(client)
			calls = 0
		}
		for _, wantChange := range []bool{true, false} {
			changed, err := setup.ApplyMatchingOperation(ctx, id, jobID, epoch, project)
			if err != nil || changed != wantChange || calls != 2-i {
				t.Fatalf("threshold drift %d: changed=%v want=%v projections=%d err=%v", i, changed, wantChange, calls, err)
			}
		}
		var outcome string
		var requested, reconciled, next int64
		var linked bool
		if err := db.NewRaw(`SELECT r.outcome,g.requested_generation,g.reconciled_generation,EXISTS(SELECT 1 FROM track_source),
			COALESCE(a.recheck_job_id,0)
			FROM matching_apply_receipt r JOIN incoming_matching_generation g USING(group_id)
			JOIN matching_apply_request a USING(apply_operation_id,group_id)
			WHERE r.apply_operation_id=? AND r.group_id=?`, id, groupID).Scan(ctx, &outcome, &requested, &reconciled, &linked, &next); err != nil {
			t.Fatal(err)
		}
		if outcome != "stale" || reconciled != before || linked || (i == 2) != (next == 0) {
			t.Fatalf("threshold drift: outcome=%q requested=%d reconciled=%d before=%d linked=%v next=%d", outcome, requested, reconciled, before, linked, next)
		}
		if i == 2 {
			if requested != before+1 {
				t.Fatal("changed target did not request exactly one new search")
			}
			if _, err := db.ExecContext(ctx, `UPDATE media_metadata_result SET observed_tags=observed_tags || '{"ALBUM":["Fixture Album"]}'::jsonb`); err != nil {
				t.Fatal(err)
			}
			return
		}
		if requested != before {
			t.Fatal("threshold-only drift admitted an external search")
		}
		if i == 0 {
			if _, err := db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, next); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := setup.RecoverMatchingRuntimeForTerminalJob(ctx, nil, next); err != nil {
					t.Fatal(err)
				}
			}
			var replacement int64
			if err := db.NewRaw(`SELECT recheck_job_id FROM matching_apply_request WHERE apply_operation_id=?`, id).Scan(ctx, &replacement); err != nil || replacement == next {
				t.Fatalf("missing recheck not recovered: %v", err)
			}
			next = replacement
		}
		var count int
		if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=? AND args->>'operation_id'=? AND state='available' AND max_attempts=1`,
			(persistence.CurrentArtistCalculationJobArgs{}).Kind(), id.String()).Scan(ctx, &count); err != nil || count != 1 {
			t.Fatalf("expected one cache-only calculation: %d %v", count, err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='running',attempt=1,attempted_at=now() WHERE id=?`, next); err != nil {
			t.Fatal(err)
		}
		scores := 0
		score := func(ctx context.Context, input persistence.CurrentArtistCalculationInput, header persistence.IncomingMatchEvaluationHeader) (json.RawMessage, error) {
			scores++
			if input.PairThreshold != threshold {
				t.Fatalf("recheck used stale threshold: %v", input.PairThreshold)
			}
			key, err := service.MatchingApplyKey(ctx, input, header)
			if err != nil || !errors.Is(setup.ReserveAutomaticScore(ctx, groupID, key, jobID), persistence.ErrAutomaticScoreBlocked) {
				t.Fatalf("competing admission crossed the score fence: %v", err)
			}
			if i == 0 {
				// Competing dispatchers share a durable veto even if the winner
				// exits without publishing. B must not evict failed A.
				other := input
				other.PairThreshold = .73
				a, err := service.MatchingApplyKey(ctx, other, header)
				if err != nil {
					t.Fatal(err)
				}
				start := make(chan struct{})
				results := make(chan error, 2)
				for _, owner := range []int64{next + 1000, next + 1001} {
					go func() {
						<-start
						results <- setup.ReserveAutomaticScore(ctx, groupID, a, owner)
					}()
				}
				close(start)
				first, second := <-results, <-results
				if first != nil {
					first, second = second, first
				}
				if first != nil || !errors.Is(second, persistence.ErrAutomaticScoreBlocked) {
					t.Fatalf("score reservation race: %v / %v", first, second)
				}
				other.PairThreshold = .74
				b, err := service.MatchingApplyKey(ctx, other, header)
				if err != nil || b == a {
					t.Fatalf("changed threshold: %v", err)
				}
				if err := setup.ReserveAutomaticScore(ctx, groupID, b, next+1002); err != nil {
					t.Fatal(err)
				}
				if err := setup.ReleaseAutomaticScore(ctx, groupID, next+1002); err != nil {
					t.Fatal(err)
				}
				other.PairThreshold = .73
				if _, err := service.ScoreAutomaticArtist(ctx, setup, jobID, other, 0); !errors.Is(err, persistence.ErrAutomaticScoreBlocked) {
					t.Fatalf("A after B was scored again: %v", err)
				}
			}
			evidence, err := service.ReevaluateCurrentMatching(ctx, input, header)
			if i == 0 && err == nil {
				setup.CheckRecheckPublicationForTest(t, id, next, input, header, evidence, service.MatchingApplyKey)
			}
			return evidence, err
		}
		for range 2 {
			if err := setup.ReevaluateMatching(ctx, id, next, 1, service.MatchingApplyKey, score); err != nil || scores != 1 {
				t.Fatalf("recheck: scores=%d err=%v", scores, err)
			}
		}
		if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='completed',finalized_at=now() WHERE id=?`, next); err != nil {
			t.Fatal(err)
		}
		if err := setup.RecoverMatchingRuntimeForTerminalJob(ctx, nil, next); err != nil {
			t.Fatal(err)
		}
	}
}
