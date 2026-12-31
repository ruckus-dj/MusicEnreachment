//go:build integration

package persistence_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	localcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/local"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
	"github.com/ruckus/MusicEnreachment/backend/internal/providers/local"
	mbprovider "github.com/ruckus/MusicEnreachment/backend/internal/providers/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

func TestPublishCurrentFallbackTerminalResultPostgreSQL(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		withSearch bool
		completion string
		full       bool
		partial    bool
	}{
		{name: "accepted empty stages", withSearch: true, completion: "exhausted"},
		{name: "actual no-query plan", completion: "no_query"},
		{name: "full edition still requires later stages", withSearch: true, completion: "exhausted", full: true},
		{name: "partial edition after exhaustion", withSearch: true, completion: "exhausted", partial: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := seedFallbackSQLRun(t, tc.withSearch)
			ctx := f.ctx
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := f.db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec(`INSERT INTO app_setting(setting_name,setting_value)
				VALUES ('musicbrainz_mode','self-hosted'),('musicbrainz_base_url','https://musicbrainz.example')
				ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`)
			acquisition, exists, err := f.repository.GetMatchingAcquisition(ctx, f.runID)
			if err != nil || !exists {
				t.Fatalf("read fixture fallback plan: %v, %v", exists, err)
			}
			var plan policy.TypedFallbackQueryPlan
			if err := json.Unmarshal(acquisition.Intent.FallbackQueryPlan, &plan); err != nil {
				t.Fatal(err)
			}
			var stageIndex *int
			if count := len(plan.Stages); count > 0 {
				stageIndex = new(count - 1)
			}
			if tc.full && len(plan.Stages) < 2 {
				t.Fatal("fixture must leave another logical stage after the selected one")
			}
			selected := tc.full || tc.partial
			var inserter persistence.RiverInserter
			if selected {
				inserter = openScanEnqueueRiver(t, f.db)
				f.repository.SetRiverInserter(inserter)
			}
			phaseInput, err := json.Marshal(map[string]any{"stage_index": stageIndex})
			if err != nil {
				t.Fatal(err)
			}
			const revision = 2
			claimCalculation := func() *persistence.CurrentFallbackCalculationDelivery {
				t.Helper()
				phase := persistence.MatchingAcquisitionCurrentFallbackCalculation
				exec(`INSERT INTO matching_acquisition_phase(run_id,revision,phase,input,output,response_provenance)
					VALUES (?,?,?,?::jsonb,'{}','[]')`, f.runID, revision, phase, string(phaseInput))
				exec(`UPDATE matching_acquisition SET current_phase=?,revision=? WHERE run_id=?`, phase, revision, f.runID)
				jobKind := (persistence.CurrentFallbackCalculationJobArgs{}).Kind()
				var jobID int64
				if err := f.db.NewRaw(`INSERT INTO river_job(kind,queue,args,state,attempt)
					VALUES (?,?,jsonb_build_object('operation_id',?::text),'running',1) RETURNING id`,
					jobKind, persistence.MatchingLocalQueue, f.runID.String()).Scan(ctx, &jobID); err != nil {
					t.Fatal(err)
				}
				exec(`UPDATE operation SET state='queued',river_job_id=? WHERE id=?`, jobID, f.runID)
				exec(`UPDATE matching_run SET state='queued',current_river_job_id=? WHERE id=?`, jobID, f.runID)
				exec(`INSERT INTO matching_delivery(run_id,river_job_id,operation_attempt) SELECT id,?,attempt FROM operation WHERE id=?`, jobID, f.runID)
				delivery, err := f.repository.ClaimCurrentFallbackCalculationDelivery(ctx, f.runID, jobID, 1)
				if err != nil || delivery == nil {
					t.Fatalf("claim fallback scoring delivery: %+v, %v", delivery, err)
				}
				return delivery
			}
			delivery := claimCalculation()
			readStart := func() persistence.CurrentFallbackCalculationStart {
				t.Helper()
				start, err := f.repository.ReadCurrentFallbackCalculationStart(ctx, f.runID, service.RankCurrentFallbackReleases)
				if err != nil {
					t.Fatal(err)
				}
				return start
			}
			if tc.withSearch {
				_, err := f.repository.ReadCurrentFallbackCalculationStart(ctx, f.runID, service.RankCurrentFallbackReleases)
				var missing persistence.CurrentFallbackInputMissing
				if !errors.As(err, &missing) || !missing.Search {
					t.Fatalf("no accepted search is not an explicit empty stage: %v", err)
				}
			}
			const releaseID = "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee"
			const recordingID = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
			for index, stage := range plan.Stages {
				kind, _, known := policy.ProviderKindForFallbackStage(stage.Kind)
				if !known {
					t.Fatalf("unknown fixture stage: %+v", stage)
				}
				fact := persistence.MatchingFallbackStageFact{
					Stage: stage, Result: persistence.MatchingFallbackUniverse{
						Version: persistence.MatchingFallbackUniverseVersion, Kind: kind, Hits: []persistence.MatchingFallbackUniverseHit{}, ReleaseIDs: []string{},
					},
				}
				if selected {
					score := 100.0
					fact.Result.ReleaseIDs = []string{releaseID}
					hitID := recordingID
					if kind == "provider_release_search" {
						hitID = releaseID
					}
					fact.Result.Hits = []persistence.MatchingFallbackUniverseHit{
						{ID: hitID, Score: &score, ReleaseIDs: []string{releaseID}},
					}
				}
				raw, err := json.Marshal(fact)
				if err != nil {
					t.Fatal(err)
				}
				exec(`INSERT INTO matching_fallback_stage_fact(run_id,stage_index,fact) VALUES (?,?,?::jsonb)`, f.runID, index, string(raw))
			}
			var recordingChild, wrongStageChild uuid.UUID
			if selected {
				_, err := f.repository.ReadCurrentFallbackCalculationStart(ctx, f.runID, service.RankCurrentFallbackReleases)
				var missing persistence.CurrentFallbackInputMissing
				if !errors.As(err, &missing) || len(missing.Releases) != 1 {
					t.Fatalf("unhydrated release is not a terminal result: %v", err)
				}
				seedCurrentFallbackEdition(t, f, releaseID, recordingID, tc.partial)
				if tc.full {
					var lateFact string
					if err := f.db.NewRaw(`DELETE FROM matching_fallback_stage_fact WHERE run_id=? AND stage_index=?
						RETURNING fact::text`, f.runID, *stageIndex).Scan(ctx, &lateFact); err != nil {
						t.Fatal(err)
					}
					_, err := f.repository.ReadCurrentFallbackCalculationStart(ctx, f.runID, service.RankCurrentFallbackReleases)
					if !errors.As(err, &missing) || !missing.Search || missing.StageIndex != *stageIndex {
						t.Fatalf("early full edition bypassed an unresolved later stage: %+v, %v", missing, err)
					}
					exec(`INSERT INTO matching_fallback_stage_fact(run_id,stage_index,fact) VALUES (?,?,?::jsonb)`,
						f.runID, *stageIndex, lateFact)
				}
				for index, child := range []*uuid.UUID{&recordingChild, &wrongStageChild} {
					*child = uuid.New()
					key := "recording-lookup:" + recordingID
					exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,provider_source_id,
						provider_configuration_identity,provider_cache_key,finished_at,safe_error)
						VALUES (?,'provider_recording_lookup','failed','failed',
							jsonb_build_object('mbid',?::text),?,?,?,clock_timestamp(),'lookup failed')`,
						*child, recordingID, f.sourceID, f.identity, key)
					exec(`INSERT INTO matching_provider_dependency(parent_run_id,request_id,cache_key,terminal_outcome,settled_at)
						VALUES (?,?,?,'failed',clock_timestamp())`, f.runID, *child, key)
					exec(`INSERT INTO matching_acquisition_phase(run_id,revision,phase,input,output,response_provenance)
						VALUES (?,?,?,jsonb_build_object('stage_index',?::int),jsonb_build_object('stage_index',?::int,'recording_lookups',
							jsonb_build_array(jsonb_build_object('request_id',?::uuid,'recording_id',?::text))),'[]')`,
						f.runID, revision+1+index, persistence.MatchingAcquisitionCurrentFallbackWait,
						(1-index)*len(plan.Stages), index*len(plan.Stages), *child, recordingID)
				}
			}
			resultFor := func(start persistence.CurrentFallbackCalculationStart) persistence.CurrentFallbackCalculationResult {
				t.Helper()
				layout, err := service.CalculateCurrentFallbackLayout(ctx, start.CurrentFallbackCalculationInput)
				if err != nil {
					t.Fatal(err)
				}
				result, err := service.CurrentFallbackTerminalResult(start.CurrentFallbackCalculationInput, layout)
				if err != nil || result.Witness.Completion != tc.completion ||
					len(result.Witness.ScoredStages) != len(plan.Stages) ||
					(result.Witness.SelectedStageIndex != nil) != selected ||
					selected && *result.Witness.SelectedStageIndex != 0 {
					t.Fatalf("terminal calculation: %+v, %v", result.Witness, err)
				}
				return result
			}
			if tc.full {
				// A scorer may start after the acquisition cutoff. It must use the
				// current cards and still reject any subsequent change at commit.
				exec(`UPDATE operation SET started_at=clock_timestamp()-interval '31 minutes' WHERE id=?`, f.runID)
			}
			start := readStart()
			result := resultFor(start)
			if tc.full {
				// Compare the SQL projection with the full Artist graph.
				// The lookup explicitly supplied releases:[]; missing and empty
				// must remain distinguishable outside fallback scoring.
				full, err := f.repository.ReadCurrentArtistCalculationStart(ctx, uuid.Nil, start.Target.GroupID, []string{releaseID})
				if err != nil {
					t.Fatal(err)
				}
				stage := start.Stages[0]
				if len(full.Projection.Releases[0].RawSource) == 0 || len(stage.Projection.Releases[0].RawSource) != 0 ||
					stage.Witness.EffectiveGraphSHA256 != full.Witness.EffectiveGraphSHA256 ||
					!reflect.DeepEqual(stage.Target.Materializations[0].Tracks, full.Materializations[0].Tracks) ||
					!reflect.DeepEqual(stage.Target.Materializations[0].Release.Credits, full.Materializations[0].Release.Credits) {
					t.Fatal("fallback wire projection changed the accepted graph or materialized tracks")
				}
				// Score both actual projections before inspecting any transport differences.
				complete := start
				complete.Stages = append([]persistence.CurrentFallbackStageInput(nil), start.Stages...)
				complete.Stages[0].Projection = full.Projection
				complete.Stages[0].Target.Projection = full.Projection
				if other := resultFor(complete); !reflect.DeepEqual(other, result) {
					t.Fatal("fallback projection changed the final decision, score key or witness")
				}
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(full.Projection.ProjectionEntities[0].Fields, &fields); err != nil || string(fields["releases"]) != "[]" {
					t.Fatalf("full recording lost its release list: %v", err)
				}
				delete(fields, "releases")
				expected, err := json.Marshal(fields)
				if err != nil || string(stage.Projection.ProjectionEntities[0].Fields) != string(expected) {
					t.Fatalf("unexpected fallback recording projection: %v", err)
				}
				tampered := result
				tampered.Witness.SelectedStageIndex = stageIndex
				if changed, err := f.repository.PublishCurrentFallbackCalculationForDelivery(ctx, f.runID, *delivery, start, tampered); changed || err == nil {
					t.Fatalf("published later provenance for a release already seen in stage 0: changed=%v err=%v", changed, err)
				}
				exec(`UPDATE matching_fallback_stage_fact SET fact=jsonb_set(fact,'{result,hits,0,score}','99')
					WHERE run_id=? AND stage_index=?`, f.runID, *stageIndex)
				if changed, err := f.repository.PublishCurrentFallbackCalculationForDelivery(ctx, f.runID, *delivery, start, result); changed ||
					!errors.Is(err, persistence.ErrCurrentFallbackCalculationInputsChanged) {
					t.Fatalf("late stage mutation escaped the commit fence: changed=%v err=%v", changed, err)
				}
				start = readStart()
				result = resultFor(start)
			}
			exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('matching_pair_threshold','0.01')
				ON CONFLICT(setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`)
			publish := func(start persistence.CurrentFallbackCalculationStart, result persistence.CurrentFallbackCalculationResult, change bool, want error) {
				t.Helper()
				got, err := f.repository.PublishCurrentFallbackCalculationForDelivery(ctx, f.runID, *delivery, start, result)
				if got != change || !errors.Is(err, want) ||
					errors.Is(err, persistence.ErrCurrentFallbackCalculationInputsChanged) != (want == persistence.ErrCurrentFallbackCalculationInputsChanged) {
					t.Fatalf("publish at %d: changed=%v err=%v, want %v/%v", start.Order, got, err, change, want)
				}
			}
			publish(start, result, false, persistence.ErrCurrentFallbackCalculationInputsChanged)
			exec(`UPDATE incoming_matching_generation SET committed_current_artist_order=? WHERE group_id=?`, start.Order, start.Target.GroupID)
			publish(start, result, false, persistence.ErrIncomingMatchConflict)
			start = readStart()
			result = resultFor(start)
			if tc.withSearch {
				// Date affects the edition score even when the query and pairs stay unchanged.
				exec(`UPDATE media_metadata_result
					SET observed_tags=observed_tags || '{"DATE":["2001"]}'::jsonb,
						tag_encoding=jsonb_insert(tag_encoding,'{automatic,entries,-1}',
							'{"key":"DATE","index":0,"original":"2001","replacement":"2002"}'::jsonb,true)
					WHERE id=?`, f.metadataID)
				publish(start, result, false, persistence.ErrCurrentFallbackCalculationInputsChanged)
				start = readStart()
				result = resultFor(start)
			}
			exec(`UPDATE incoming_group SET revision=revision || '-refreshed' WHERE id=?`, start.Target.GroupID)
			if tc.full {
				// The lower-priority MB result must survive until Local finishes.
				exec(`UPDATE incoming_matching_generation SET requested_generation=1, reconciled_generation=0 WHERE group_id=?`, start.Target.GroupID)
				exec(`UPDATE matching_run_target SET reconciliation_generation=1 WHERE run_id=?`, f.runID)
				if err := f.repository.SetCatalogPolicy(ctx, "local", 5, true); err != nil {
					t.Fatal(err)
				}
			}
			publish(start, result, true, nil)
			publish(start, result, false, nil)
			if tc.full {
				groupID := start.Target.GroupID
				var queued bool
				if err := f.db.NewRaw(`SELECT EXISTS (SELECT 1 FROM matching_apply_request WHERE parent_run_id=?)`, f.runID).Scan(ctx, &queued); err != nil || queued {
					t.Fatalf("MB admitted before preferred Local: %v, %v", queued, err)
				}
				local := persistence.NewIncomingMatchCandidateRepository(f.db).WithRiverInserter(inserter)
				if err := local.ResolveCatalogSelection(ctx, groupID, 1); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
					t.Fatalf("acknowledged without a Local answer: %v", err)
				}
				target, err := local.CaptureMatchingLayoutTarget(ctx, groupID)
				if err != nil {
					t.Fatal(err)
				}
				catalog, err := persistence.NewMatchingLocalCatalogRepository(f.db).ReadMatchingLocalSelection(ctx,
					func([]catalogdb.MatchingLocalSelectionHeader) ([]uuid.UUID, error) { return nil, nil })
				if err != nil {
					t.Fatal(err)
				}
				evidence, err := json.Marshal(map[string]any{"evaluation_decision": service.MatchingEvaluationDecision{
					Version: persistence.MatchingDecisionVersion, GroupID: groupID, Outcome: service.MatchingDecisionOutcomeInfeasible,
				}})
				if err != nil {
					t.Fatal(err)
				}
				if err := local.SaveLocalCatalogResult(ctx, groupID, 1, persistence.LocalCatalogResult{
					LayoutTarget: target.Evidence, Evidence: evidence, HeaderDigest: catalog.HeaderDigest,
				}); err != nil {
					t.Fatal(err)
				}
				for range 2 {
					if err := local.ResolveCatalogSelection(ctx, groupID, 1); err != nil {
						t.Fatal(err)
					}
				}
			}
			assertCurrentFallbackPublished(t, f, start, selected)
			if tc.full {
				// Local changes after MB admission. Park under the generation
				// lock, then lose the old job before Local records a fresh miss.
				groupID := start.Target.GroupID
				id, old, epoch, generation := claimAcknowledgedMatchingApply(t, f.db, f.repository, f.runID, groupID)
				exec(`UPDATE incoming_matching_generation SET pending_local_editions=jsonb_build_object(?::text,?::text)
					WHERE group_id=?`, uuid.NewString(), uuid.NewString(), groupID)
				if changed, err := f.repository.ApplyMatchingOperation(ctx, id, old, epoch, service.MatchingApplyKey); err != nil || !changed {
					t.Fatalf("park late Local: changed=%v err=%v", changed, err)
				}
				exec(`UPDATE river_job SET state='completed', finalized_at=now() WHERE id=?`, old)
				if err := f.repository.RecoverMatchingApplyForTerminalJob(ctx, inserter, old); err != nil {
					t.Fatal(err)
				}
				exec(`DELETE FROM river_job WHERE id=?`, old)
				if err := f.repository.RecoverUndeliveredMatchingApplies(ctx, inserter); err != nil {
					t.Fatal(err)
				}
				// Repeat recovery with the same pending Local wait under a
				// returned composition. Restore the original evaluation before Apply.
				exec(`UPDATE incoming_group SET manual=true WHERE id=?`, groupID)
				exec(`INSERT INTO incoming_group_matching_authority(group_id,mode,revision) VALUES (?,'automatic',2)`, groupID)
				exec(`UPDATE incoming_match_evaluation SET matching_authority_revision=2 WHERE group_id=?`, groupID)
				if err := f.repository.RecoverUndeliveredMatchingApplies(ctx, inserter); err != nil {
					t.Fatal(err)
				}
				exec(`UPDATE incoming_match_evaluation SET matching_authority_revision=0 WHERE group_id=?`, groupID)
				exec(`DELETE FROM incoming_group_matching_authority WHERE group_id=?`, groupID)
				exec(`UPDATE incoming_group SET manual=false WHERE id=?`, groupID)
				parked, err := f.repository.GetOperation(ctx, id)
				if err != nil || parked.RiverJobID != nil || parked.ProviderDeliveryClaimedAt != nil ||
					parked.Stage != "waiting_local" || parked.ProviderExecutionEpoch <= epoch {
					t.Fatalf("premature recovery: %+v, %v", parked, err)
				}
				expectApply := func(status, display, stage string) {
					t.Helper()
					rows, _, _, err := f.repository.ListCurrentOperationsWithIssueCount(ctx, persistence.CurrentOperationsFilter{Kind: "matching", Status: status})
					if err != nil {
						t.Fatal(err)
					}
					for _, row := range rows {
						if row.ID != id {
							continue
						}
						if display == "" || row.DisplayState != display || row.Stage != stage || row.RetryScheduledAt != nil {
							t.Fatalf("apply under %s: display=%q stage=%q retry=%v", status, row.DisplayState, row.Stage, row.RetryScheduledAt)
						}
						if display == "waiting_dependency" && (row.State != "running" || row.RiverJobID != nil ||
							row.RiverAttempt != nil || row.DeliveryDiagnostic != nil || row.DeliveryReason != nil) {
							t.Fatal("parked Apply must have no delivery")
						}
						return
					}
					if display != "" {
						t.Fatalf("missing Apply under %s", status)
					}
				}
				expectApply("queued", "waiting_dependency", "waiting_local")
				expectApply("running", "", "")
				expectApply("attention", "", "")
				// Changing priority can release the wait before Local finishes.
				// A repeated signal must not create another delivery, even if
				// the original priority is restored before the new claim.
				if err := f.repository.SetCatalogPolicy(ctx, "local", 20, true); err != nil {
					t.Fatal(err)
				}
				inventory := persistence.NewSourceInventoryRepository(f.db)
				for range 2 {
					if err := inventory.DispatchNewMatchingReconciliations(ctx, inserter); err != nil {
						t.Fatal(err)
					}
				}
				if err := f.repository.SetCatalogPolicy(ctx, "local", 5, true); err != nil {
					t.Fatal(err)
				}
				expectApply("queued", "queued", "queued")
				nextID, next, nextEpoch, _ := claimAcknowledgedMatchingApply(t, f.db, f.repository, f.runID, groupID)
				expectApply("running", "running", "queued")
				if nextID != id || next == old || nextEpoch <= parked.ProviderExecutionEpoch {
					t.Fatalf("priority wake replaced the request or lost its fence: %v, %d, %d", nextID, next, nextEpoch)
				}
				if changed, err := f.repository.ApplyMatchingOperation(ctx, id, next, nextEpoch, service.MatchingApplyKey); err != nil || !changed {
					t.Fatalf("recheck restored priority: changed=%v err=%v", changed, err)
				}
				exec(`DELETE FROM river_job WHERE id=?`, next)
				local := persistence.NewIncomingMatchCandidateRepository(f.db)
				var raw string
				if err := f.db.NewRaw(`SELECT local_catalog_result::text FROM incoming_matching_generation WHERE group_id=?`, groupID).Scan(ctx, &raw); err != nil {
					t.Fatal(err)
				}
				var miss persistence.LocalCatalogResult
				if err := json.Unmarshal([]byte(raw), &miss); err != nil {
					t.Fatal(err)
				}
				miss.Changes, err = local.ReadLocalEditionChanges(ctx, groupID, generation, true)
				if err != nil || miss.Changes == nil || !miss.Changes.RefreshMiss {
					t.Fatalf("read late Local changes: %+v, %v", miss.Changes, err)
				}
				// Missing River inserter must roll back consumption of this batch.
				if err := local.SaveLocalCatalogResult(ctx, groupID, generation, miss); err == nil {
					t.Fatal("Local consumed its wake without a delivery")
				}
				local.WithRiverInserter(inserter)
				if err := local.SaveLocalCatalogResult(ctx, groupID, generation, miss); err != nil {
					t.Fatal(err)
				}
				if err := local.ResolveCatalogSelection(ctx, groupID, generation); err != nil {
					t.Fatal(err)
				}
				if changed, err := f.repository.ApplyMatchingOperation(ctx, id, old, epoch, service.MatchingApplyKey); err != nil || changed {
					t.Fatalf("superseded delivery: changed=%v err=%v", changed, err)
				}
				var resumed bool
				if err := f.db.NewRaw(`SELECT op.state='queued' AND op.attempt=? AND op.river_job_id<>?
					AND (SELECT count(*)=1 AND bool_and(j.id=op.river_job_id AND j.state='available')
						FROM river_job j WHERE j.kind=op.kind AND j.args->>'operation_id'=op.id::text)
					AND NOT EXISTS (SELECT FROM matching_apply_receipt WHERE apply_operation_id=op.id)
					FROM operation op WHERE op.id=?`, parked.Attempt, old, id).Scan(ctx, &resumed); err != nil || !resumed {
					t.Fatalf("expected one resumed delivery without receipt: %v, %v", resumed, err)
				}
			}
			if selected {
				var used, independent, truthful bool
				if err := f.db.NewRaw(`SELECT current_calculation_recording_used,
					NOT (SELECT current_calculation_recording_used FROM matching_provider_dependency WHERE request_id=?),
					terminal_outcome='failed' AND settled_at IS NOT NULL
					FROM matching_provider_dependency WHERE parent_run_id=? AND request_id=?`, wrongStageChild, f.runID,
					recordingChild).Scan(ctx, &used, &independent, &truthful); err != nil || !used || !independent || !truthful {
					t.Fatalf("fallback exact stage recording proof: used=%v independent=%v truthful=%v err=%v", used, independent, truthful, err)
				}
			}
			matches := persistence.NewIncomingMatchCandidateRepository(f.db)
			snapshot, err := matches.GetReviewSnapshot(ctx, start.Target.GroupID)
			if err != nil || snapshot == nil || snapshot.AutomaticHistory == nil {
				t.Fatalf("read fallback history: snapshot=%+v err=%v", snapshot, err)
			}
			history := snapshot.AutomaticHistory
			wantStatus, searches := "review", 0
			if tc.withSearch {
				wantStatus, searches = "no_results", *stageIndex+1
			}
			if selected {
				wantStatus = "unique"
			}
			wantStages := searches
			if selected {
				wantStages += 2 // releases and layout, but not the queued apply
			}
			if history.Status != wantStatus || len(history.Stages) != wantStages || history.Revision == "" {
				t.Fatalf("fallback history: %+v; want %s and %d stages", history, wantStatus, wantStages)
			}
			for index, saved := range history.Stages[:searches] {
				wantCount := 0
				if selected {
					wantCount = 1
				}
				if saved.Query != plan.Stages[index].Query || saved.Count == nil || *saved.Count != wantCount {
					t.Fatalf("fallback stage %d: %+v; want original query and count %d", index, saved, wantCount)
				}
			}
			if tc.withSearch && !selected {
				if err := f.repository.ValidateCatalogMissForTest(ctx, start.Target.GroupID, f.runID); err != nil {
					t.Fatalf("fresh fallback miss should permit Local: %v", err)
				}
				// A recording hit with no associated releases still produces the
				// same exhausted decision, but it is not an empty search.
				exec(`UPDATE matching_fallback_stage_fact
					SET fact=jsonb_set(fact,'{result,hits}',
						jsonb_build_array(jsonb_build_object('id',?::text,'score',null,'release_ids','[]'::jsonb)))
					WHERE run_id=? AND stage_index=0 AND fact->'result'->>'kind'='provider_recording_search'`, recordingID, f.runID)
				snapshot, err := matches.GetReviewSnapshot(ctx, start.Target.GroupID)
				if err != nil || snapshot == nil || snapshot.AutomaticHistory == nil {
					t.Fatalf("read candidate-less fallback history: snapshot=%+v err=%v", snapshot, err)
				}
				history := snapshot.AutomaticHistory
				if history.Status != "review" || len(history.Stages) != searches ||
					history.Stages[0].Reason != "no_candidates" || history.Stages[0].Count == nil || *history.Stages[0].Count != 1 {
					t.Fatalf("recording hit without releases: %+v", history)
				}
				if err := f.repository.ValidateCatalogMissForTest(ctx, start.Target.GroupID, f.runID); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
					t.Fatalf("changed stage fact must invalidate the miss before Local: %v", err)
				}
			}
			if selected {
				outcome, want := "applied", "applied"
				if tc.partial {
					outcome, want = "review_required", "apply_conflict"
				}
				exec(`INSERT INTO matching_apply_receipt(apply_operation_id,group_id,outcome)
					SELECT apply_operation_id,group_id,? FROM matching_apply_request WHERE parent_run_id=?`, outcome, f.runID)
				snapshot, err := matches.GetReviewSnapshot(ctx, start.Target.GroupID)
				if err != nil || snapshot == nil || snapshot.AutomaticHistory == nil {
					t.Fatalf("read fallback apply history: snapshot=%+v err=%v", snapshot, err)
				}
				history := snapshot.AutomaticHistory
				last := history.Stages[len(history.Stages)-1]
				if history.Status != want || last.Stage != "apply" || last.Reason != want || last.Count != nil {
					t.Fatalf("fallback apply history: %+v; want %s", history, want)
				}
				exec(`DELETE FROM matching_apply_receipt WHERE group_id=?`, start.Target.GroupID)
				if tc.full {
					// Deliver the queued fallback after Local has won and its
					// recheck and operation history are no longer available.
					exec(`UPDATE incoming_matching_generation SET requested_generation=1, reconciled_generation=1,
						catalog_apply_receipt=jsonb_build_object('generation',1,'code','local','digest','local',
							'local_release_id',?::uuid,'recheck_id',?::uuid) WHERE group_id=?`, uuid.New(), uuid.New(), start.Target.GroupID)
				} else {
					// ISRC changes only discovery. The queued decision, scoring
					// target and graph still agree, but a search stage is gone.
					exec(`UPDATE media_metadata_result SET observed_tags=observed_tags-'ISRC' WHERE id=?`, f.metadataID)
					live, err := f.repository.ReadCurrentArtistCalculationStart(ctx, uuid.Nil, start.Target.GroupID, []string{releaseID})
					if err != nil || live.Witness.TargetSHA256 != result.Witness.TargetSHA256 ||
						live.Witness.EffectiveGraphSHA256 != result.Witness.ScoredStages[0].EffectiveGraphSHA256 {
						t.Fatalf("plan drift also changed scoring inputs: %+v, %v", live.Witness, err)
					}
				}
				id, job, epoch, before := claimAcknowledgedMatchingApply(t, f.db, f.repository, f.runID, start.Target.GroupID)
				project := func(ctx context.Context, input persistence.CurrentArtistCalculationInput, header persistence.IncomingMatchEvaluationHeader) (string, error) {
					if tc.partial {
						t.Fatal("obsolete fallback plan reached scoring with the old candidates")
					}
					return service.MatchingApplyKey(ctx, input, header)
				}
				for _, wantChange := range []bool{true, false} {
					changed, err := f.repository.ApplyMatchingOperation(ctx, id, job, epoch, project)
					if err != nil || changed != wantChange {
						t.Fatalf("late fallback delivery changed=%v want=%v err=%v", changed, wantChange, err)
					}
				}
				if tc.partial {
					var stale bool
					if err := f.db.NewRaw(`SELECT r.outcome='stale' AND o.state='succeeded' AND o.stage='stale'
						AND g.requested_generation=? AND g.reconciled_generation=?
						AND NOT EXISTS (SELECT 1 FROM track_source)
						AND NOT EXISTS (SELECT 1 FROM local_release)
						AND NOT EXISTS (SELECT 1 FROM publication_automatic_album WHERE apply_operation_id=?)
						FROM matching_apply_receipt r JOIN incoming_matching_generation g USING(group_id)
						JOIN operation o ON o.id=r.apply_operation_id
						WHERE r.apply_operation_id=?`, before+1, before, id, id).Scan(ctx, &stale); err != nil || !stale {
						t.Fatalf("obsolete plan must request one new search without materializing: %v", err)
					}
				} else {
					var rejected bool
					if err := f.db.NewRaw(`SELECT r.outcome='stale' AND g.catalog_apply_receipt->>'code'='local'
						AND NOT EXISTS (SELECT 1 FROM publication_automatic_album WHERE apply_operation_id=?)
						FROM matching_apply_receipt r JOIN incoming_matching_generation g USING(group_id)
						WHERE r.apply_operation_id=?`, id, id).Scan(ctx, &rejected); err != nil || !rejected {
						t.Fatalf("late fallback did not preserve the Local winner: %v", err)
					}
				}
			}
			if !tc.full {
				return
			}

			// Admit the refreshed target for the opposite completion order.
			// Reuse the accepted stages and cached cards from the first run.
			groupID := start.Target.GroupID
			previous := f.runID
			f.runID = uuid.New()
			admission := f.admission
			admission.RequestGeneration = 2
			admission.ExpectedGroupRevision += "-refreshed"
			admission.Parent = &persistence.Operation{ID: f.runID, Kind: "matching_evaluation_v1", State: "queued", Stage: "queued", Attempt: 1}
			admission.ParentArgs = persistence.MatchingEvaluationWakeArgs{OperationID: f.runID}
			provider := *admission.Provider.Operation
			provider.ID, provider.RiverJobID = uuid.New(), nil
			admission.Provider = persistence.MatchingProviderRequest{Operation: &provider, Args: service.ProviderFetchOperationArgs{OperationID: provider.ID}}
			// The SQL fixture seeds the SHA step directly. Local preview also
			// needs the work identity normally recorded on analysis completion.
			exec(`INSERT INTO source_work_variant_identity(work_id,media_variant_id)
				SELECT l.work_id,s.success_sha_variant_id FROM incoming_group_location_execution l
				JOIN source_analysis_step s ON s.work_id=l.work_id AND s.step='sha256'
				WHERE l.group_id=?`, groupID)
			// A corrected group keeps its composition after a real return to
			// automatic. Only the new search can earn a first publication.
			exec(`UPDATE incoming_group SET manual=true WHERE id=?`, groupID)
			exec(`INSERT INTO incoming_group_matching_authority(group_id,mode,revision) VALUES (?,'manual',1)`, groupID)
			returned, err := matches.ReturnIncomingGroupMatchingToAutomatic(ctx, groupID, admission.ExpectedGroupRevision, 1, uuid.New())
			if err != nil || returned.RequestedGeneration != admission.RequestGeneration || returned.AuthorityRevision != 2 {
				t.Fatalf("return corrected group to automatic: %+v, %v", returned, err)
			}
			admitted, err := f.repository.AdmitAutomaticFallbackMatchingRun(ctx, inserter, admission)
			if err != nil || admitted.AlreadyAdmitted {
				t.Fatalf("admit second fallback: %+v, %v", admitted, err)
			}
			exec(`INSERT INTO matching_fallback_stage_fact(run_id,stage_index,fact)
				SELECT ?,stage_index,fact FROM matching_fallback_stage_fact WHERE run_id=?`, f.runID, previous)
			delivery = claimCalculation()
			exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('publication_auto_complete_albums','true')
				ON CONFLICT(setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`)
			applyPreferredLocalEdition(t, f, inserter, admission.RequestGeneration)
			var receipt, localResult string
			if err := f.db.NewRaw(`SELECT catalog_apply_receipt::text,local_catalog_result::text
				FROM incoming_matching_generation g JOIN publication_automatic_album a
					ON a.apply_operation_id=(g.catalog_apply_receipt->>'operation_id')::uuid
				WHERE g.group_id=? AND catalog_apply_receipt->>'code'='local'
				AND catalog_apply_receipt->>'generation'='2' AND local_catalog_result->>'generation'='2'
				AND local_catalog_result#>>'{evidence,evaluation_decision,outcome}'='unique'`, groupID).Scan(ctx, &receipt, &localResult); err != nil {
				t.Fatalf("Local did not win before fallback: %v", err)
			}
			var applyID, deliveryID uuid.UUID
			if err := f.db.NewRaw(`SELECT apply_operation_id,album_delivery FROM publication_automatic_album
				WHERE local_layout->>'authority_revision'='2' AND local_layout->>'group_id'=?`, groupID.String()).
				Scan(ctx, &applyID, &deliveryID); err != nil {
				t.Fatal(err)
			}
			checkGrant := func(want bool) {
				t.Helper()
				grant, err := f.repository.ReadPublicationAutoAlbumDelivery(ctx, applyID, deliveryID)
				if err != nil || (grant != nil) != want {
					t.Fatalf("ordinary Local grant current=%t want=%t: %v", grant != nil, want, err)
				}
			}
			checkGrant(true)
			start = readStart()
			result = resultFor(start)
			for _, changed := range []bool{true, false} {
				publish(start, result, changed, nil)
				var preserved bool
				if err := f.db.NewRaw(`SELECT g.catalog_apply_receipt=?::jsonb AND g.local_catalog_result=?::jsonb
					AND g.requested_generation=2 AND g.reconciled_generation=2
					AND e.result_kind=? AND e.calc_order=? AND e.current_fallback_input IS NOT NULL
					AND e.evaluation_evidence#>>'{evaluation_decision,outcome}'='unique'
					AND e.evaluation_evidence#>>'{evaluation_decision,selected_release,provider_release_key}'=?
					AND EXISTS (SELECT FROM metadata_edition d JOIN release_track r ON r.release_id=d.release_id
						JOIN provider_local_release b ON b.local_release_id=d.release_id AND b.provider_id=e.provider_id
						JOIN provider_local_track t ON t.local_track_id=r.track_id AND t.provider_id=b.provider_id
							AND t.binding_release_id=b.provider_release_id
						WHERE d.release_id=(g.catalog_apply_receipt->>'local_release_id')::uuid AND d.position_id IS NULL
						AND d.provider_release_id=(g.catalog_apply_receipt->>'provider_release_id')::uuid
						AND NOT d.pinned AND NOT d.admitted AND b.method='automatic' AND t.method='automatic'
						AND t.provider_track_id=(e.evaluation_evidence#>>'{evaluation_decision,assignments,0,provider_track_id}')::uuid)
					AND NOT EXISTS (SELECT FROM matching_apply_request WHERE parent_run_id=e.target_run_id)
					AND (SELECT count(*)=1 AND bool_and(apply_operation_id=(g.catalog_apply_receipt->>'operation_id')::uuid)
						FROM publication_automatic_album)
					FROM incoming_matching_generation g JOIN incoming_match_evaluation e USING(group_id)
					WHERE g.group_id=? AND g.current_run_id=? AND e.target_run_id=g.current_run_id`,
					receipt, localResult, persistence.MatchingFallbackCurrentResultKind, start.Order, releaseID, groupID, f.runID).
					Scan(ctx, &preserved); err != nil || !preserved {
					t.Fatalf("late fallback changed=%v must preserve both results and the sole Local publication: %v", changed, err)
				}
				checkGrant(true)
			}
			exec(`UPDATE incoming_group_matching_authority SET mode='manual',revision=3 WHERE group_id=?`, groupID)
			checkGrant(false)
			exec(`UPDATE incoming_group_matching_authority SET mode='automatic',revision=4 WHERE group_id=?`, groupID)
			checkGrant(false)
		})
	}
}

func applyPreferredLocalEdition(t *testing.T, f fallbackSQLRun, inserter persistence.RiverInserter, generation int64) {
	t.Helper()
	ctx, groupID := f.ctx, f.admission.GroupID
	catalog := service.NewLocalProviderCatalog(persistence.NewLocalProviderRepository(f.db,
		local.NewRepository(f.db), mbprovider.NewRecordingRepository(f.db, persistence.CatalogMusicBrainzSource)), nil)
	artist, err := catalog.Create(ctx, "artist", service.LocalProviderItem{Name: "Local Artist"})
	if err != nil {
		t.Fatal(err)
	}
	credits := []service.LocalProviderCredit{{ArtistID: artist.ID, Name: artist.Name}}
	recording, err := catalog.Create(ctx, "recording", service.LocalProviderItem{Title: "Fallback Track", Credits: credits})
	if err != nil {
		t.Fatal(err)
	}
	edition, err := catalog.Create(ctx, "release", service.LocalProviderItem{
		Title: "Fixture Album", ReleaseGroupTitle: "Fixture Album", Credits: credits,
		Tracks: []service.LocalProviderTrack{{RecordingID: recording.ID}},
	})
	if err != nil {
		t.Fatal(err)
	}
	matches := persistence.NewIncomingMatchCandidateRepository(f.db).WithRiverInserter(inserter).
		WithAutomaticAlbumPublicationScorer(service.ScorePublicationMatchingLayoutCapture)
	// Creating the edition during an admitted search registers it for this
	// generation. Consume that exact change together with the Local result.
	changes, err := matches.ReadLocalEditionChanges(ctx, groupID, generation, false)
	if err != nil || changes == nil || len(changes.IDs) != 1 || changes.IDs[0] != edition.ID || changes.Unpublishable[edition.ID] {
		t.Fatalf("expected the new Local edition in the pending search: %v", err)
	}
	target, err := matches.CaptureMatchingLayoutTarget(ctx, groupID)
	if err != nil {
		t.Fatal(err)
	}
	calculator := service.NewMatchingLocalCatalogSnapshotService(localcatalog.Catalog{
		Repository: persistence.NewMatchingLocalCatalogRepository(f.db),
	})
	layout, err := calculator.CalculateLayout(ctx, target.Captures, target.Threshold, nil)
	if err != nil || layout.Stage.ProviderReleaseID == nil || *layout.Stage.ProviderReleaseID != edition.ID || len(layout.Assignments) != 1 {
		t.Fatalf("Local layout: %+v, %v", layout.Stage, err)
	}
	evidence, err := json.Marshal(map[string]any{"evaluation_decision": service.MatchingEvaluationDecision{
		Version: persistence.MatchingDecisionVersion, GroupID: groupID, Outcome: service.MatchingDecisionOutcomeUnique,
		SelectedRelease: &service.MatchingDecisionSelectedRelease{ProviderReleaseID: edition.ID, ProviderReleaseKey: layout.Stage.Decision.ReleaseID},
		Assignments:     layout.Assignments,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := matches.SaveLocalCatalogResult(ctx, groupID, generation, persistence.LocalCatalogResult{
		Changes: changes, LayoutTarget: target.Evidence, Evidence: evidence, HeaderDigest: layout.HeaderDigest,
		ReleaseIDs: layout.ReleaseIDs, LayoutDigest: layout.LayoutDigest,
	}); err != nil {
		t.Fatal(err)
	}
	if err := matches.ResolveCatalogSelection(ctx, groupID, generation); err != nil {
		t.Fatal(err)
	}
}

func seedCurrentFallbackEdition(t *testing.T, f fallbackSQLRun, releaseID, recordingID string, partial bool) {
	t.Helper()
	cache := persistence.NewProviderCacheRepository(f.db)
	save := func(key string, raw json.RawMessage, graph persistence.ProviderGraph) {
		t.Helper()
		ticket, err := cache.BeginRefresh(f.ctx, f.sourceID, key, f.identity)
		if err != nil {
			t.Fatal(err)
		}
		if err := cache.ApplySuccessfulResponse(f.ctx, persistence.ProviderSuccessfulResponse{
			Ticket: ticket, FetchedAt: time.Now().UTC(), Payload: raw, Graph: graph,
		}); err != nil {
			t.Fatal(err)
		}
	}
	tracks := `{"id":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","position":1,"title":"Fallback Track","number":"1",
			 "recording":{"id":"` + recordingID + `","title":"Fallback Track"}}`
	trackCount := "1"
	if partial {
		tracks += `,{"id":"aaaaaaaa-bbbb-4bbb-8bbb-bbbbbbbbbbbb","position":2,"title":"Unrelated","number":"2",
			 "recording":{"id":"` + recordingID + `","title":"Fallback Track"}}`
		trackCount = "2"
	}
	release := json.RawMessage(`{"id":"` + releaseID + `","title":"Fixture Album",
		"release-group":{"id":"eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeef","primary-type":"Album"},
		"artist-credit":[{"name":"Fixture Artist","artist":{"id":"cccccccc-cccc-4ccc-8ccc-cccccccccccc","name":"Fixture Artist"}}],
		"media":[{"position":1,"track-count":` + trackCount + `,"track-offset":0,"tracks":[` + tracks + `]}]}`)
	graph, err := service.NormalizeMusicBrainzReleaseLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: release}})
	if err != nil {
		t.Fatal(err)
	}
	save("release-lookup:"+releaseID, release, graph)
	recording := json.RawMessage(`{"id":"` + recordingID + `","title":"Fallback Track","artist-credit":[],"releases":[]}`)
	graph, err = service.NormalizeMusicBrainzRecordingLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: recording}})
	if err != nil {
		t.Fatal(err)
	}
	save("recording-lookup:"+recordingID, recording, graph)
}

func assertCurrentFallbackPublished(t *testing.T, f fallbackSQLRun, start persistence.CurrentFallbackCalculationStart, selected bool) {
	t.Helper()
	var stored struct {
		Kind      string    `bun:"result_kind"`
		Owner     uuid.UUID `bun:"target_run_id"`
		Order     int64     `bun:"calc_order"`
		Clean     bool      `bun:"clean"`
		Applies   int       `bun:"applies"`
		Reviews   int       `bun:"reviews"`
		Committed int64     `bun:"committed"`
	}
	applies, reviews := 0, 1
	if selected {
		applies, reviews = 1, 0
	}
	if err := f.db.NewRaw(`SELECT result_kind,target_run_id,calc_order,
		(current_artist_input IS NULL AND current_fallback_input IS NOT NULL AND fence_version=3
		 AND target_capture IS NULL AND provider_fences IS NULL AND canonical_dependencies IS NULL) AS clean,
		(SELECT count(*) FROM matching_apply_request request JOIN operation child ON child.id=request.apply_operation_id
		 WHERE request.parent_run_id=evaluation.target_run_id AND request.schema_version=3
		 AND request.evaluation_revision=evaluation.evaluation_revision AND child.input_snapshot->>'mode'=evaluation.result_kind) AS applies,
		(SELECT count(*) FROM scan_pipeline_match_review WHERE run_id=evaluation.target_run_id) AS reviews,
		(SELECT committed_current_artist_order FROM incoming_matching_generation WHERE group_id=evaluation.group_id) AS committed
		FROM incoming_match_evaluation evaluation WHERE group_id=?`, start.Target.GroupID).Scan(f.ctx, &stored); err != nil ||
		stored.Kind != persistence.MatchingFallbackCurrentResultKind || stored.Owner != f.runID || stored.Order != start.Order ||
		stored.Committed != start.Order || !stored.Clean || stored.Applies != applies || stored.Reviews != reviews {
		t.Fatalf("published fallback result: %+v, %v", stored, err)
	}
}
