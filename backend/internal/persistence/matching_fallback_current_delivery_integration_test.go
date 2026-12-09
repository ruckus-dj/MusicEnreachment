//go:build integration

package persistence_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/jobs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

func TestCurrentFallbackDispatchConsumesActualAcceptedEmptyStage(t *testing.T) {
	t.Parallel()
	f := seedFallbackSQLRun(t, true)
	ctx := f.ctx
	if _, err := f.db.NewRaw(`INSERT INTO app_setting(setting_name,setting_value)
		VALUES ('musicbrainz_mode','self_hosted'),('musicbrainz_base_url','https://musicbrainz.example')
		ON CONFLICT(setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	parent, err := f.repository.GetOperation(ctx, f.runID)
	if err != nil || parent == nil || parent.RiverJobID == nil {
		t.Fatalf("read parent delivery: %+v, %v", parent, err)
	}
	jobID := *parent.RiverJobID
	if _, err := f.db.NewRaw(`UPDATE river_job SET state='running',attempt=1 WHERE id=?`, jobID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	handled, claim, err := f.repository.ClaimCurrentFallbackWake(ctx, f.runID, jobID, 1)
	if err != nil || !handled || claim == nil {
		t.Fatalf("claim acquisition delivery: %v, %v, %v", handled, claim, err)
	}
	client := openScanEnqueueRiver(t, f.db)
	var missing persistence.CurrentFallbackInputMissing
	observed, err := f.repository.ReadCurrentFallbackReadiness(ctx, f.runID, service.RankCurrentFallbackReleases)
	if !errors.As(err, &missing) || !missing.Search {
		t.Fatalf("missing accepted search was not pending: %v", err)
	}
	if _, err := f.db.NewRaw(`UPDATE app_setting SET setting_value='removed-source-config' WHERE setting_name='musicbrainz_config_identity'`).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if changed, err := f.repository.WaitForCurrentFallbackInputs(ctx, client, f.runID, *claim, observed, missing, nil); changed || !errors.Is(err, persistence.ErrCurrentFallbackScopeChanged) {
		t.Fatalf("removed source did not retire wait scope: changed=%v err=%v", changed, err)
	}
	if _, err := f.db.NewRaw(`UPDATE app_setting SET setting_value=? WHERE setting_name='musicbrainz_config_identity'`, f.identity).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	operation, err := f.repository.GetOperation(ctx, f.requestID)
	if err != nil || operation == nil || operation.RiverJobID == nil {
		t.Fatalf("read provider delivery: %+v, %v", operation, err)
	}
	epoch, claimed, err := f.repository.ClaimProviderOperationDelivery(ctx, operation.ID, operation.Attempt, *operation.RiverJobID)
	if err != nil || !claimed {
		t.Fatalf("claim provider delivery: %v, %v", claimed, err)
	}
	if _, err := f.db.NewRaw(`UPDATE operation SET state='running',stage='fetching_provider',started_at=now() WHERE id=?`, operation.ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	var providerID uuid.UUID
	if err := f.db.NewRaw(`SELECT provider_id FROM provider_source WHERE id=?`, f.sourceID).Scan(ctx, &providerID); err != nil {
		t.Fatal(err)
	}
	fence := persistence.ProviderDeliveryFence{OperationID: operation.ID, Attempt: operation.Attempt, RiverJobID: *operation.RiverJobID, ExecutionEpoch: epoch}
	cache := persistence.NewProviderCacheRepository(f.db)
	if err := cache.ApplySuccessfulDiscovery(ctx, persistence.ProviderSuccessfulResponse{
		Ticket: persistence.ProviderRefreshTicket{ProviderSourceID: f.sourceID, ProviderID: providerID,
			CacheKey: f.cacheKey, ConfigurationIdentity: f.identity},
		Delivery: &fence, FetchedAt: time.Now().UTC(),
		Payload: json.RawMessage(`{"count":0,"offset":0,"recordings":[]}`),
	}); err != nil {
		t.Fatalf("accept explicit empty provider result: %v", err)
	}
	// The provider worker has not settled its operation. The accepted fact
	// alone is sufficient for an empty stage's scoring delivery.
	ready, err := f.repository.ReadCurrentFallbackReadiness(ctx, f.runID, service.RankCurrentFallbackReleases)
	if err != nil {
		t.Fatal(err)
	}
	dispatch := func() (bool, error) {
		return f.repository.DispatchCurrentFallbackCalculationForDelivery(ctx, client, f.runID, *claim, ready)
	}
	if changed, err := dispatch(); err != nil || !changed {
		t.Fatalf("dispatch accepted empty stage: changed=%v, error=%v", changed, err)
	}
	if changed, err := dispatch(); changed || err != nil {
		t.Fatalf("duplicate delivery changed state: changed=%v, error=%v", changed, err)
	}
	var jobs int
	if err := f.db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=? AND args=jsonb_build_object('operation_id',?::text)`,
		(persistence.CurrentFallbackCalculationJobArgs{}).Kind(), f.runID.String()).Scan(ctx, &jobs); err != nil || jobs != 1 {
		t.Fatalf("ID-only scoring deliveries=%d, error=%v", jobs, err)
	}
	start, err := f.repository.ReadCurrentFallbackCalculationStart(ctx, f.runID, service.RankCurrentFallbackReleases)
	if err != nil || start.Order < 1 || len(start.Stages) != 1 || start.Stages[0].Fact.Result.Hits == nil ||
		start.Stages[0].Fact.Result.ReleaseIDs == nil || len(start.Stages[0].Fact.Result.Hits) != 0 {
		t.Fatalf("scoring did not read an explicit empty stage: %+v, %v", start, err)
	}
	next := persistence.ProviderSource{
		ID: uuid.New(), ProviderID: providerID, Namespace: "fallback-source-switch", Endpoint: "https://different.example/ws/2",
		ConfigurationIdentity: "different-source-config",
	}
	if err := cache.CreateProviderSource(ctx, &next); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.NewRaw(`UPDATE app_setting SET setting_value=CASE setting_name
		WHEN 'musicbrainz_config_identity' THEN 'different-source-config' ELSE 'https://different.example' END
		WHERE setting_name IN ('musicbrainz_config_identity','musicbrainz_base_url')`).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	score := currentFallbackRunningJob(t, f)
	delivery, err := f.repository.ClaimCurrentFallbackCalculationDelivery(ctx, f.runID, score, 1)
	if err != nil || delivery == nil {
		t.Fatalf("claim source-switched scoring delivery: %+v, %v", delivery, err)
	}
	_, scopeErr := f.repository.ReadCurrentFallbackCalculationStart(ctx, f.runID, service.RankCurrentFallbackReleases)
	if !errors.Is(scopeErr, persistence.ErrCurrentFallbackScopeChanged) {
		t.Fatalf("retired provider source fact remained applicable: %v", scopeErr)
	}
	var before, after int64
	if err := f.db.NewRaw(`SELECT requested_generation FROM incoming_matching_generation WHERE group_id=?`, f.admission.GroupID).Scan(ctx, &before); err != nil {
		t.Fatal(err)
	}
	if changed, err := f.repository.ReconsiderCurrentFallbackDelivery(ctx, client, f.runID, *delivery, 0, scopeErr); !changed || err != nil {
		t.Fatalf("retire source-switched calculation: changed=%v err=%v", changed, err)
	}
	if err := f.db.NewRaw(`SELECT requested_generation FROM incoming_matching_generation WHERE group_id=?`, f.admission.GroupID).Scan(ctx, &after); err != nil || after != before+1 {
		t.Fatalf("source switch did not request exactly one fresh generation: %d → %d, %v", before, after, err)
	}
}

type currentFallbackProviderFixture struct {
	sourceID, providerID uuid.UUID
	identity             string
}

func (provider currentFallbackProviderFixture) PrepareOperation(_ context.Context, kind, query string, offset, limit int, refresh bool) (*persistence.Operation, error) {
	input := map[string]any{"schema_version": 1, "query": query, "offset": offset, "limit": limit}
	cacheKey := fmt.Sprintf("%s:%d:%d:%s", strings.ReplaceAll(kind, "_", "-"), offset, limit, query)
	if strings.HasSuffix(kind, "_lookup") {
		input = map[string]any{"schema_version": 1, "mbid": query}
		cacheKey = strings.ReplaceAll(kind, "_", "-") + ":" + query
	}
	encoded, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	return &persistence.Operation{ID: uuid.New(), Kind: "provider_" + kind, State: "queued", Stage: "queued", Attempt: 1,
		InputSnapshot: encoded, ProviderSourceID: &provider.sourceID, ProviderID: &provider.providerID, ProviderCacheKey: &cacheKey,
		ProviderConfigurationIdentity: &provider.identity, ProviderEndpoint: "https://musicbrainz.example/ws/2",
		ProviderExplicitRefresh: refresh}, nil
}

func TestCurrentFallbackDispatchWaitsForDirectRecordingsThenStopsAtFullEdition(t *testing.T) {
	t.Parallel()
	f := seedFallbackSQLRun(t, true)
	ctx := f.ctx
	if _, err := f.db.NewRaw(`INSERT INTO app_setting(setting_name,setting_value)
		VALUES ('musicbrainz_mode','self-hosted'),('musicbrainz_base_url','https://musicbrainz.example')
		ON CONFLICT(setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	var providerID uuid.UUID
	if err := f.db.NewRaw(`SELECT provider_id FROM provider_source WHERE id=?`, f.sourceID).Scan(ctx, &providerID); err != nil {
		t.Fatal(err)
	}
	provider := currentFallbackProviderFixture{sourceID: f.sourceID, identity: f.identity, providerID: providerID}
	client := openScanEnqueueRiver(t, f.db)
	f.repository.SetRiverInserter(client)
	acquisition := service.NewMatchingAcquisitionService(f.repository, provider, client)
	cache := persistence.NewProviderCacheRepository(f.db)
	child, err := f.repository.GetOperation(ctx, f.requestID)
	if err != nil || child == nil || child.RiverJobID == nil {
		t.Fatalf("read first search: %+v, %v", child, err)
	}
	epoch, claimed, err := f.repository.ClaimProviderOperationDelivery(ctx, child.ID, child.Attempt, *child.RiverJobID)
	if err != nil || !claimed {
		t.Fatalf("claim first search: %v, %v", claimed, err)
	}
	if _, err := f.db.NewRaw(`UPDATE operation SET state='running',stage='fetching_provider',started_at=now() WHERE id=?`, child.ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	releaseID, trackID, recordingID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	fence := persistence.ProviderDeliveryFence{OperationID: child.ID, Attempt: child.Attempt, RiverJobID: *child.RiverJobID, ExecutionEpoch: epoch}
	payload := json.RawMessage(fmt.Sprintf(`{"count":1,"offset":0,"recordings":[{"id":%q,"score":100,"releases":[{"id":%q}]}]}`, recordingID, releaseID))
	if err := cache.ApplySuccessfulDiscovery(ctx, persistence.ProviderSuccessfulResponse{
		Ticket:   persistence.ProviderRefreshTicket{ProviderSourceID: f.sourceID, ProviderID: providerID, CacheKey: f.cacheKey, ConfigurationIdentity: f.identity},
		Delivery: &fence, FetchedAt: time.Now().UTC(), Payload: payload,
	}); err != nil {
		t.Fatal(err)
	}
	wake := func() {
		t.Helper()
		if handled, changed, err := acquisition.ContinueCurrentFallbackWake(ctx, f.runID, currentFallbackRunningJob(t, f), 1); err != nil || !handled || !changed {
			t.Fatalf("continue current fallback: %v, %v, %v", handled, changed, err)
		}
	}
	countScorers := func(want int) {
		t.Helper()
		var count int
		if err := f.db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=? AND args=jsonb_build_object('operation_id',?::text)`,
			(persistence.CurrentFallbackCalculationJobArgs{}).Kind(), f.runID.String()).Scan(ctx, &count); err != nil || count != want {
			t.Fatalf("scoring job count=%d, want %d: %v", count, want, err)
		}
	}
	saveCard := func(key string, raw json.RawMessage, graph persistence.ProviderGraph) {
		t.Helper()
		ticket, err := cache.BeginRefresh(ctx, f.sourceID, key, f.identity)
		if err != nil {
			t.Fatal(err)
		}
		if err := cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{
			Ticket: ticket, FetchedAt: time.Now().UTC(), Payload: raw, Graph: graph,
		}); err != nil {
			t.Fatal(err)
		}
	}
	wake()
	countScorers(0)
	release := json.RawMessage(fmt.Sprintf(`{"id":%q,"title":"Fixture Album","artist-credit":[],"media":[{"position":1,
		"track-count":1,"track-offset":0,"tracks":[{"id":%q,"position":1,"number":"1","title":"Fallback Track",
		"recording":{"id":%q,"title":"Fallback Track"}}]}]}`, releaseID, trackID, recordingID))
	graph, err := service.NormalizeMusicBrainzReleaseLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: release}})
	if err != nil {
		t.Fatal(err)
	}
	saveCard("release-lookup:"+releaseID, release, graph)
	wake()
	countScorers(0)
	wake() // Repeated pending delivery must not duplicate the recording fetch.
	countScorers(0)
	var requests int
	if err := f.db.NewRaw(`SELECT count(*) FROM matching_provider_dependency WHERE parent_run_id=? AND cache_key=?`,
		f.runID, "recording-lookup:"+recordingID).Scan(ctx, &requests); err != nil || requests != 1 {
		t.Fatalf("recording hydration requests=%d, %v", requests, err)
	}
	handled, claim, err := f.repository.ClaimCurrentFallbackWake(ctx, f.runID, currentFallbackRunningJob(t, f), 1)
	if err != nil || !handled || claim == nil {
		t.Fatalf("claim recording wait: %v, %v, %v", handled, claim, err)
	}
	observed, err := f.repository.ReadCurrentFallbackReadiness(ctx, f.runID, service.RankCurrentFallbackReleases)
	var missing persistence.CurrentFallbackInputMissing
	if !errors.As(err, &missing) || len(missing.Recordings) != 1 || missing.Recordings[0] != recordingID {
		t.Fatalf("read missing recording: %+v, %v", missing, err)
	}
	if _, err := f.db.NewRaw(`UPDATE matching_provider_dependency SET terminal_outcome='failed',settled_at=now()
		WHERE parent_run_id=? AND cache_key=?`, f.runID, "recording-lookup:"+recordingID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	card := json.RawMessage(fmt.Sprintf(`{"id":%q,"title":"Fallback Track","artist-credit":[],"releases":[]}`, recordingID))
	graph, err = service.NormalizeMusicBrainzRecordingLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: card}})
	if err != nil {
		t.Fatal(err)
	}
	saveCard("recording-lookup:"+recordingID, card, graph)
	request, err := provider.PrepareOperation(ctx, "recording_lookup", recordingID, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	staleChildren := []persistence.MatchingProviderRequest{{Operation: request, Args: service.ProviderFetchOperationArgs{OperationID: request.ID}}}
	if changed, err := f.repository.WaitForCurrentFallbackInputs(ctx, client, f.runID, *claim, observed, missing, staleChildren); changed || !errors.Is(err, persistence.ErrCurrentFallbackCalculationInputsChanged) {
		t.Fatalf("a stale failed lookup vetoed a newly accepted card: changed=%v err=%v", changed, err)
	}
	if changed, err := f.repository.ReconsiderCurrentFallbackDelivery(ctx, client, f.runID, *claim, 0, persistence.ErrCurrentFallbackCalculationInputsChanged); !changed || err != nil {
		t.Fatalf("recheck fresh recording card: changed=%v err=%v", changed, err)
	}
	wake()
	countScorers(1)
	score := currentFallbackRunningJob(t, f)
	worker := jobs.NewCurrentFallbackCalculationWorker(acquisition, f.repository, service.NewOperations(f.repository))
	if err := worker.Work(ctx, &river.Job[persistence.CurrentFallbackCalculationJobArgs]{
		JobRow: &rivertype.JobRow{ID: score, Attempt: 1}, Args: persistence.CurrentFallbackCalculationJobArgs{OperationID: f.runID},
	}); err != nil {
		t.Fatal(err)
	}
	var completed struct {
		Completion string
		Searches   int
		AppliedUse int `bun:"recording_use"`
	}
	if err := f.db.NewRaw(`SELECT evaluation.current_fallback_input->>'completion' AS completion,
		(SELECT count(*) FROM matching_fallback_request_registration WHERE run_id=? AND role='search') AS searches,
		(SELECT count(*) FROM matching_provider_dependency WHERE parent_run_id=? AND current_calculation_recording_used
			AND terminal_outcome='failed' AND parent_failure_at IS NULL) AS recording_use
		FROM incoming_match_evaluation evaluation WHERE evaluation.target_run_id=?`, f.runID, f.runID, f.runID).Scan(ctx, &completed); err != nil {
		t.Fatal(err)
	}
	if completed.Completion != "full_edition" || completed.Searches != 1 || completed.AppliedUse != 1 {
		t.Fatalf("full edition did not stop retrieval and record actual recording use: %+v", completed)
	}
}

func TestCurrentFallbackRegisteredWorkerExhaustsExactStages(t *testing.T) {
	t.Parallel()
	f := seedFallbackSQLRun(t, true)
	ctx := f.ctx
	if _, err := f.db.NewRaw(`INSERT INTO app_setting(setting_name,setting_value)
		VALUES ('musicbrainz_mode','self_hosted'),('musicbrainz_base_url','https://musicbrainz.example')
		ON CONFLICT(setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	snapshot, ok, err := f.repository.GetMatchingAcquisition(ctx, f.runID)
	if err != nil || !ok {
		t.Fatalf("read current acquisition: %v, %v", ok, err)
	}
	var plan policy.TypedFallbackQueryPlan
	if err := json.Unmarshal(snapshot.Intent.FallbackQueryPlan, &plan); err != nil || len(plan.Stages) < 2 {
		t.Fatalf("read finite fallback plan: %+v, %v", plan, err)
	}
	provider := currentFallbackProviderFixture{sourceID: f.sourceID, identity: f.identity, providerID: snapshot.Intent.FallbackProviderSource.ProviderID}
	client := openScanEnqueueRiver(t, f.db)
	acquisition := service.NewMatchingAcquisitionService(f.repository, provider, client)
	worker := jobs.NewCurrentFallbackCalculationWorker(acquisition, f.repository, service.NewOperations(f.repository))
	cache := persistence.NewProviderCacheRepository(f.db)
	for index, stage := range plan.Stages {
		var childID uuid.UUID
		if err := f.db.NewRaw(`SELECT request_id FROM matching_fallback_request_registration
			WHERE run_id=? AND role='search' AND stage_index=?`, f.runID, index).Scan(ctx, &childID); err != nil {
			t.Fatalf("read stage %d provider request: %v", index, err)
		}
		child, err := f.repository.GetOperation(ctx, childID)
		if err != nil || child == nil || child.RiverJobID == nil || child.ProviderCacheKey == nil {
			t.Fatalf("read stage %d provider operation: %+v, %v", index, child, err)
		}
		var saved policy.TypedFallbackQueryStage
		if err := json.Unmarshal(child.InputSnapshot, &saved); err != nil || saved.Query != stage.Query || saved.Offset != stage.Offset || saved.Limit != stage.Limit {
			t.Fatalf("stage %d admitted wrong query: %+v, %v", index, saved, err)
		}
		epoch, claimed, err := f.repository.ClaimProviderOperationDelivery(ctx, childID, child.Attempt, *child.RiverJobID)
		if err != nil || !claimed {
			t.Fatalf("claim stage %d provider delivery: %v, %v", index, claimed, err)
		}
		if _, err := f.db.NewRaw(`UPDATE operation SET state='running',stage='fetching_provider',started_at=now() WHERE id=?`, childID).Exec(ctx); err != nil {
			t.Fatal(err)
		}
		payload := json.RawMessage(`{"count":0,"offset":0,"recordings":[]}`)
		if child.Kind == "provider_release_search" {
			payload = json.RawMessage(`{"count":0,"offset":0,"releases":[]}`)
		}
		fence := persistence.ProviderDeliveryFence{OperationID: childID, Attempt: child.Attempt, RiverJobID: *child.RiverJobID, ExecutionEpoch: epoch}
		if err := cache.ApplySuccessfulDiscovery(ctx, persistence.ProviderSuccessfulResponse{
			Ticket: persistence.ProviderRefreshTicket{ProviderSourceID: f.sourceID, ProviderID: provider.providerID,
				CacheKey: *child.ProviderCacheKey, ConfigurationIdentity: f.identity},
			Delivery: &fence, FetchedAt: time.Now().UTC(), Payload: payload,
		}); err != nil {
			t.Fatalf("accept stage %d search result: %v", index, err)
		}
		// No provider child is settled in this fixture. Accepted facts alone
		// allow the registered wake to dispatch its exact scoring delivery.
		wake := currentFallbackRunningJob(t, f)
		if handled, changed, err := acquisition.ContinueCurrentFallbackWake(ctx, f.runID, wake, 1); err != nil || !handled || !changed {
			t.Fatalf("dispatch stage %d: handled=%v changed=%v err=%v", index, handled, changed, err)
		}
		score := currentFallbackRunningJob(t, f)
		job := &river.Job[persistence.CurrentFallbackCalculationJobArgs]{
			JobRow: &rivertype.JobRow{ID: score, Attempt: 1}, Args: persistence.CurrentFallbackCalculationJobArgs{OperationID: f.runID},
		}
		if err := worker.Work(ctx, job); err != nil {
			t.Fatalf("score stage %d: %v", index, err)
		}
		var results int
		if err := f.db.NewRaw(`SELECT count(*) FROM incoming_match_evaluation WHERE target_run_id=?`, f.runID).Scan(ctx, &results); err != nil {
			t.Fatal(err)
		}
		if index+1 < len(plan.Stages) && results != 0 {
			t.Fatalf("stage %d wrote a premature result", index)
		}
		if index+1 == len(plan.Stages) && results != 1 {
			t.Fatalf("exhausted fallback did not publish via shared owner: %d results", results)
		}
	}
	var witnessText string
	if err := f.db.NewRaw(`SELECT current_fallback_input::text FROM incoming_match_evaluation WHERE target_run_id=?`,
		f.runID).Scan(ctx, &witnessText); err != nil {
		t.Fatal(err)
	}
	var witness persistence.CurrentFallbackInputV1
	if err := json.Unmarshal([]byte(witnessText), &witness); err != nil || witness.Completion != "exhausted" ||
		len(witness.ScoredStages) != len(plan.Stages) || witness.SelectedStageIndex != nil || witness.TerminalInventory == nil ||
		witness.TerminalInventory.StageIndex != len(plan.Stages)-1 || witness.TerminalInventory.ReleaseIDs == nil || len(witness.TerminalInventory.ReleaseIDs) != 0 {
		t.Fatalf("unexpected exhausted witness: %+v, %v", witness, err)
	}
}

func currentFallbackRunningJob(t *testing.T, f fallbackSQLRun) int64 {
	t.Helper()
	op, err := f.repository.GetOperation(f.ctx, f.runID)
	if err != nil || op == nil || op.RiverJobID == nil {
		t.Fatalf("read current fallback delivery: %+v, %v", op, err)
	}
	if _, err := f.db.NewRaw(`UPDATE river_job SET state='running',attempt=1 WHERE id=?`, *op.RiverJobID).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	return *op.RiverJobID
}

func TestCurrentFallbackAdmissionReplaysWithOneRegisteredDelivery(t *testing.T) {
	t.Parallel()
	f := seedFallbackSQLRun(t, false)
	ctx := f.ctx
	client := openScanEnqueueRiver(t, f.db)
	admission := f.admission
	replayID := uuid.New()
	admission.Parent = &persistence.Operation{ID: replayID, Kind: "matching_evaluation_v1", State: "queued", Stage: "queued", Attempt: 1}
	admission.ParentArgs = persistence.MatchingEvaluationWakeArgs{OperationID: replayID}
	replayed, err := f.repository.AdmitAutomaticFallbackMatchingRun(ctx, client, admission)
	if err != nil || !replayed.AlreadyAdmitted || replayed.OriginalRunID != f.runID {
		t.Fatalf("current admission was not stable: %+v, %v", replayed, err)
	}
	var owners []uuid.UUID
	if err := f.db.NewRaw(`SELECT target.run_id FROM incoming_matching_generation generation
		JOIN matching_run_target target ON target.group_id=generation.group_id AND target.target_generation=generation.high_water
		WHERE generation.group_id=?`, admission.GroupID).Scan(ctx, &owners); err != nil || len(owners) != 1 || owners[0] != f.runID {
		t.Fatalf("expected one current owner %s, got %v, %v", f.runID, owners, err)
	}
	if _, err := f.db.NewRaw(`INSERT INTO app_setting(setting_name,setting_value)
		VALUES ('musicbrainz_mode','self_hosted'),('musicbrainz_base_url','https://musicbrainz.example')
		ON CONFLICT(setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	provider := currentFallbackProviderFixture{sourceID: f.sourceID, identity: f.identity, providerID: admission.Source.ProviderID}
	acquisition := service.NewMatchingAcquisitionService(f.repository, provider, client)
	wake := currentFallbackRunningJob(t, f)
	if handled, changed, err := acquisition.ContinueCurrentFallbackWake(ctx, f.runID, wake, 1); err != nil || !handled || !changed {
		t.Fatalf("initial no-query wake did not dispatch: handled=%v changed=%v err=%v", handled, changed, err)
	}
	score := currentFallbackRunningJob(t, f)
	worker := jobs.NewCurrentFallbackCalculationWorker(acquisition, f.repository, service.NewOperations(f.repository))
	if err := worker.Work(ctx, &river.Job[persistence.CurrentFallbackCalculationJobArgs]{
		JobRow: &rivertype.JobRow{ID: score, Attempt: 1}, Args: persistence.CurrentFallbackCalculationJobArgs{OperationID: f.runID},
	}); err != nil {
		t.Fatal(err)
	}
	var result string
	if err := f.db.NewRaw(`SELECT current_fallback_input->>'completion' FROM incoming_match_evaluation
		WHERE group_id=? AND target_run_id=?`, admission.GroupID, f.runID).Scan(ctx, &result); err != nil || result != "no_query" {
		t.Fatalf("no-query publication completion=%q err=%v", result, err)
	}
}
