//go:build integration

package persistence_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestArtistMatchingReviewUsesOwnedReceiptWithoutSharedCache(t *testing.T) {
	t.Parallel()
	accepted := json.RawMessage(`{"count":0,"offset":0,"created":"2025-01-01T00:00:00Z","artists":[]}`)
	run := prepareAutomaticArtistReviewDelivery(t, accepted)
	snapshot, found, err := run.repository.GetMatchingAcquisition(run.ctx, run.admission.OriginalRunID)
	if err != nil || !found || len(snapshot.Intent.InitialProviderInputs) != 1 {
		t.Fatalf("read accepted artist run: found=%t err=%v", found, err)
	}
	request := snapshot.Intent.InitialProviderInputs[0]
	var cached int
	if err := run.db.NewRaw(`SELECT count(*) FROM provider_response_cache WHERE provider_source_id=? AND cache_key=?`,
		run.source.source, request.CacheKey).Scan(run.ctx, &cached); err != nil || cached != 0 {
		t.Fatalf("discovery unexpectedly stored a shared response: count=%d err=%v", cached, err)
	}
	receipt, err := run.repository.GetMatchingArtistResponse(run.ctx, run.admission.OriginalRunID, request.OperationID)
	if err != nil || receipt == nil || !sameJSON(receipt.Payload, accepted) {
		t.Fatalf("accepted artist response missing: receipt=%+v err=%v", receipt, err)
	}
	foreign, err := run.repository.GetMatchingArtistResponse(run.ctx, uuid.New(), request.OperationID)
	if err != nil || foreign != nil {
		t.Fatalf("foreign owner read accepted response: receipt=%+v err=%v", foreign, err)
	}
	operation, err := run.repository.GetOperation(run.ctx, request.OperationID)
	if err != nil || operation == nil || operation.RiverJobID == nil ||
		operation.ProviderSourceID == nil || operation.ProviderConfigurationIdentity == nil {
		t.Fatalf("read settled artist search operation: operation=%+v err=%v", operation, err)
	}
	var providerID uuid.UUID
	if err := run.db.NewRaw(`SELECT provider_id FROM provider_source WHERE id=?`, *operation.ProviderSourceID).
		Scan(run.ctx, &providerID); err != nil {
		t.Fatal(err)
	}
	err = run.cache.ApplySuccessfulDiscovery(run.ctx, persistence.ProviderSuccessfulResponse{
		Ticket: persistence.ProviderRefreshTicket{
			ProviderSourceID: *operation.ProviderSourceID, ProviderID: providerID,
			CacheKey: request.CacheKey, ConfigurationIdentity: *operation.ProviderConfigurationIdentity,
		},
		FetchedAt: time.Now().UTC(), Revision: "artist-search-replacement",
		Payload: json.RawMessage(`{"count":1,"offset":0,"created":"2025-01-01T00:00:00Z","artists":[{"id":"11111111-1111-4111-8111-111111111111","name":"Replacement Artist"}]}`),
		Delivery: &persistence.ProviderDeliveryFence{
			OperationID: operation.ID, Attempt: operation.Attempt, RiverJobID: *operation.RiverJobID,
			ExecutionEpoch: operation.ProviderExecutionEpoch,
		},
	})
	if !errors.Is(err, persistence.ErrMandatoryArtistSearchStale) {
		t.Fatalf("settled artist search accepted a conflicting response: %v", err)
	}
	saved, err := run.repository.GetMatchingArtistResponse(run.ctx, run.admission.OriginalRunID, request.OperationID)
	if err != nil || !reflect.DeepEqual(saved, receipt) {
		t.Fatalf("conflicting delivery changed the owned receipt: before=%+v after=%+v err=%v", receipt, saved, err)
	}
	changed, acquired, err := run.acquisition.Advance(run.ctx, run.admission.OriginalRunID, 1, run.jobID, run.claim)
	if err != nil || !changed || !acquired {
		t.Fatalf("park owned empty search without cache: changed=%t acquired=%t err=%v", changed, acquired, err)
	}
	snapshot, found, err = run.repository.GetMatchingAcquisition(run.ctx, run.admission.OriginalRunID)
	if err != nil || !found || snapshot.Phase != "waiting_policy" {
		t.Fatalf("owned search did not park for review: phase=%q found=%t err=%v", snapshot.Phase, found, err)
	}
}

func TestCanonicalArtistEmptySearchReviewHasExplicitEmptyDependencies(t *testing.T) {
	run := prepareAutomaticArtistReviewDelivery(t, json.RawMessage(`{"count":0,"offset":0,"created":"2025-01-01T00:00:00Z","artists":[]}`))
	stamp := deliverydiagnostic.ExecutionStamp{JobID: run.jobID, Attempt: run.claim.RiverAttempt}
	if err := run.db.NewRaw(`UPDATE river_job SET attempted_at=clock_timestamp() WHERE id=? RETURNING attempted_at`, run.jobID).
		Scan(run.ctx, &stamp.AttemptedAt); err != nil {
		t.Fatal(err)
	}
	ctx := deliverydiagnostic.WithExecutionStamp(run.ctx, stamp)
	changed, acquired, err := run.acquisition.Advance(ctx, run.admission.OriginalRunID, 1, run.jobID, run.claim)
	if err != nil || !changed || !acquired {
		t.Fatalf("park empty search: changed=%t acquired=%t err=%v", changed, acquired, err)
	}
	var hasDiagnostic bool
	if err := run.db.NewRaw(`SELECT EXISTS (SELECT 1 FROM operation_delivery_diagnostic WHERE operation_id=?)`,
		run.admission.OriginalRunID).Scan(ctx, &hasDiagnostic); err != nil || hasDiagnostic {
		t.Fatalf("policy review recorded a failure diagnostic: persisted=%t err=%v", hasDiagnostic, err)
	}
	var deps persistence.MatchingCanonicalDependencies
	var encoded []byte
	if err := run.db.NewRaw(`SELECT canonical_dependencies FROM incoming_match_evaluation WHERE group_id=?`, run.source.group.ID).Scan(run.ctx, &encoded); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(encoded, &deps); err != nil {
		t.Fatal(err)
	}
	if deps.SchemaVersion != persistence.MatchingCanonicalDependenciesSchemaVersion || deps.Scope.ProviderSourceID != run.source.source ||
		deps.Scope.ConfigurationIdentity == "" || deps.Entities == nil || len(deps.Entities) != 0 || deps.Discographies == nil || len(deps.Discographies) != 0 {
		t.Fatalf("empty search dependencies = %+v", deps)
	}
	var decision struct {
		Outcome         string          `json:"outcome"`
		SelectedRelease json.RawMessage `json:"selected_release"`
	}
	if err := run.db.NewRaw(`SELECT evaluation_evidence->'evaluation_decision' FROM incoming_match_evaluation WHERE group_id=?`, run.source.group.ID).Scan(run.ctx, &encoded); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(encoded, &decision); err != nil || decision.Outcome != "review" || string(decision.SelectedRelease) != "null" {
		t.Fatalf("empty search decision = %s, err=%v", encoded, err)
	}
}

func TestArtistMatchingRejectsHistoricalUnmarkedAdmission(t *testing.T) {
	t.Parallel()
	accepted := json.RawMessage(`{"count":1,"offset":0,"created":"2025-01-01T00:00:00Z","artists":[{"id":"11111111-1111-4111-8111-111111111111","name":"Completely Different Performer"}]}`)
	run := prepareAutomaticArtistReviewDelivery(t, accepted)
	// Reproduce a retained admission from before the canonical artist marker:
	// new admissions must instead fetch the selected artist card before fit.
	result, err := run.db.NewRaw(`UPDATE matching_acquisition_phase SET output=output - 'canonical_mode'
		WHERE run_id=? AND revision=0 AND output->>'canonical_mode'='canonical_artist_v1'`, run.admission.OriginalRunID).Exec(run.ctx)
	if err != nil {
		t.Fatalf("prepare historical artist admission: %v", err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("mark historical artist phase: rows=%d err=%v", n, err)
	}
	snapshot, found, err := run.repository.GetMatchingAcquisition(run.ctx, run.admission.OriginalRunID)
	if err != nil || !found || len(snapshot.Intent.InitialProviderInputs) != 1 {
		t.Fatalf("read historical artist request: found=%t err=%v", found, err)
	}
	request := snapshot.Intent.InitialProviderInputs[0]
	var cached int
	if err := run.db.NewRaw(`SELECT count(*) FROM provider_response_cache WHERE provider_source_id=? AND cache_key=?`,
		run.source.source, request.CacheKey).Scan(run.ctx, &cached); err != nil || cached != 0 {
		t.Fatalf("historical search has shared cache response: count=%d err=%v", cached, err)
	}
	changed, acquired, err := run.acquisition.Advance(run.ctx, run.admission.OriginalRunID, 1, run.jobID, run.claim)
	if err == nil || changed || !acquired {
		t.Fatalf("historical artist admission accepted: changed=%t acquired=%t err=%v", changed, acquired, err)
	}
}

func TestArtistMatchingReviewRejectsChangedRequestAuthority(t *testing.T) {
	t.Parallel()
	run := prepareAutomaticArtistReviewDelivery(t, json.RawMessage(`{"count":0,"offset":0,"created":"2025-01-01T00:00:00Z","artists":[]}`))
	snapshot, found, err := run.repository.GetMatchingAcquisition(run.ctx, run.admission.OriginalRunID)
	if err != nil || !found || len(snapshot.Intent.InitialProviderInputs) != 1 {
		t.Fatalf("read acquisition: found=%t err=%v", found, err)
	}
	request := snapshot.Intent.InitialProviderInputs[0]
	if _, err := run.db.NewRaw(`UPDATE operation SET input_snapshot=?::jsonb WHERE id=?`,
		`{"schema_version":1,"query":"Other Artist","offset":0,"limit":10}`, request.OperationID).Exec(run.ctx); err != nil {
		t.Fatalf("change request authority: %v", err)
	}
	changed, acquired, err := run.acquisition.Advance(run.ctx, run.admission.OriginalRunID, 1, run.jobID, run.claim)
	if err == nil || changed || !acquired {
		t.Fatalf("changed request authority accepted: changed=%t acquired=%t err=%v", changed, acquired, err)
	}
	var count int
	if err := run.db.NewRaw(`SELECT count(*) FROM incoming_match_evaluation WHERE target_run_id=?`,
		run.admission.OriginalRunID).Scan(run.ctx, &count); err != nil || count != 0 {
		t.Fatalf("invalid authority published review: count=%d err=%v", count, err)
	}
}

// TestAutomaticArtistTerminalOutageWakesOnlyAdmittedGeneration proves that a
// terminal provider outage issues exactly one new reconciliation obligation for
// the run's admitted generation and that a later independent request cannot
// consume that stale outage.
func TestAutomaticArtistTerminalOutageWakesOnlyAdmittedGeneration(t *testing.T) {
	t.Parallel()
	run := prepareAutomaticArtistOutageDelivery(t)
	groupID := run.source.group.ID
	var admitted int64
	if err := run.db.NewRaw(`SELECT reconciliation_generation FROM matching_run_target WHERE run_id=? AND group_id=?`,
		run.admission.OriginalRunID, groupID).Scan(run.ctx, &admitted); err != nil || admitted < 1 {
		t.Fatalf("read admitted target generation: generation=%d err=%v", admitted, err)
	}
	var requested int64
	if err := run.db.NewRaw(`SELECT requested_generation FROM incoming_matching_generation WHERE group_id=?`, groupID).Scan(run.ctx, &requested); err != nil {
		t.Fatalf("read admitted request generation: %v", err)
	}
	if requested != admitted {
		t.Fatalf("fixture request generation = %d, admitted target generation = %d", requested, admitted)
	}
	var pendingBefore int
	if err := run.db.NewRaw(`SELECT count(*) FROM incoming_matching_reconcile_event WHERE reason='current' AND state='pending'`).Scan(run.ctx, &pendingBefore); err != nil {
		t.Fatalf("count pending current wakes before outage: %v", err)
	}
	if pendingBefore != 0 {
		t.Fatalf("fixture already had %d pending current wakes before the outage", pendingBefore)
	}

	changed, err := run.repository.FailMatchingDelivery(run.ctx, run.admission.OriginalRunID, 1, run.jobID, run.claim,
		"MusicBrainz is temporarily unavailable.", deliverydiagnostic.Facts{})
	if err != nil || !changed {
		t.Fatalf("fail terminal artist delivery: changed=%t err=%v", changed, err)
	}

	state := struct {
		Requested int64   `bun:"requested_generation"`
		State     string  `bun:"state"`
		Stage     string  `bun:"stage"`
		SafeError *string `bun:"safe_error"`
	}{}
	if err := run.db.NewRaw(`SELECT generation.requested_generation,parent.state,parent.stage,parent.safe_error
		FROM incoming_matching_generation generation
		JOIN operation parent ON parent.id=?
		WHERE generation.group_id=?`, run.admission.OriginalRunID, groupID).Scan(run.ctx, &state); err != nil {
		t.Fatalf("read terminal outage state: %v", err)
	}
	if state.Requested != admitted+1 {
		t.Fatalf("terminal outage moved request generation to %d, want %d", state.Requested, admitted+1)
	}
	if state.State != "failed" || state.Stage != "local_fallback_pending" || state.SafeError == nil || *state.SafeError == "" {
		t.Fatalf("terminal outage parent = state %q stage %q safe_error %v", state.State, state.Stage, state.SafeError)
	}
	review, err := service.NewMatchingReviewService(persistence.NewIncomingMatchCandidateRepository(run.db)).Get(run.ctx, groupID)
	if err != nil || review.Evaluated || review.AutomaticHistory == nil ||
		review.AutomaticHistory.Revision != run.source.group.Revision || review.AutomaticHistory.Status != "provider_unavailable" {
		t.Fatalf("outage history without evaluation = %+v, evaluated=%t, err=%v",
			review.AutomaticHistory, review.Evaluated, err)
	}
	if stages := review.AutomaticHistory.Stages; len(stages) != 1 || stages[0].Stage != "artist" ||
		stages[0].Query == "" || stages[0].Count != nil || stages[0].Reason != "provider_unavailable" {
		t.Fatalf("outage artist stage should have a saved query but no count: %+v", stages)
	}
	var pendingAfter int
	if err := run.db.NewRaw(`SELECT count(*) FROM incoming_matching_reconcile_event WHERE reason='current' AND state='pending'`).Scan(run.ctx, &pendingAfter); err != nil {
		t.Fatalf("count pending current wakes after outage: %v", err)
	}
	if pendingAfter != 1 {
		t.Fatalf("terminal outage pending current wakes = %d, want 1", pendingAfter)
	}

	outages := persistence.NewIncomingMatchCandidateRepository(run.db)
	outageRunID, err := outages.CurrentMatchingMusicBrainzOutage(run.ctx, groupID)
	if err != nil || outageRunID != run.admission.OriginalRunID {
		t.Fatalf("outage evidence = %s err=%v, want %s", outageRunID, err, run.admission.OriginalRunID)
	}
	fallbackRunID, err := outages.CurrentMatchingMusicBrainzOutageFallback(run.ctx, groupID, admitted+1)
	if err != nil || fallbackRunID != run.admission.OriginalRunID {
		t.Fatalf("admitted fallback generation run = %s err=%v, want %s", fallbackRunID, err, run.admission.OriginalRunID)
	}

	// A later independent request advances beyond the dedicated fallback
	// generation without consuming or refreshing the original outage.
	if err := run.db.RunInTx(run.ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return persistence.RequestIncomingMatchingReconciliationWith(ctx, tx, []uuid.UUID{groupID})
	}); err != nil {
		t.Fatalf("request later reconciliation generation: %v", err)
	}
	var later int64
	if err := run.db.NewRaw(`SELECT requested_generation FROM incoming_matching_generation WHERE group_id=?`, groupID).Scan(run.ctx, &later); err != nil {
		t.Fatalf("read later request generation: %v", err)
	}
	if later != admitted+2 {
		t.Fatalf("later request generation = %d, want %d", later, admitted+2)
	}
	fallbackRunID, err = outages.CurrentMatchingMusicBrainzOutageFallback(run.ctx, groupID, later)
	if err != nil || fallbackRunID != uuid.Nil {
		t.Fatalf("later request consumed stale outage: run=%s err=%v", fallbackRunID, err)
	}
	outageRunID, err = outages.CurrentMatchingMusicBrainzOutage(run.ctx, groupID)
	if err != nil || outageRunID != run.admission.OriginalRunID {
		t.Fatalf("later request changed outage evidence: run=%s err=%v", outageRunID, err)
	}
}

// This provider exposes only a previously accepted cache response. In
// particular, acquisition never makes a provider request while advancing.
type artistReviewCachedProvider struct {
	cache    *persistence.ProviderCacheRepository
	sourceID uuid.UUID
}

func (provider artistReviewCachedProvider) CachedResponse(ctx context.Context, key string) (*persistence.ProviderCachedResponse, error) {
	return nil, fmt.Errorf("unexpected mutable cache read for %s", key)
}

func (artistReviewCachedProvider) PrepareOperation(context.Context, string, string, int, int, bool) (*persistence.Operation, error) {
	return nil, fmt.Errorf("unexpected provider browse preparation")
}

type automaticArtistReviewDelivery struct {
	ctx         context.Context
	db          *bun.DB
	source      *incomingMatchFixture
	repository  *persistence.SetupManagerRepository
	cache       *persistence.ProviderCacheRepository
	admission   persistence.AutomaticArtistMatchingAdmissionResult
	jobID       int64
	claim       persistence.MatchingDeliveryClaim
	acquisition *service.MatchingAcquisitionService
}

func prepareAutomaticArtistReviewDelivery(t *testing.T, payload json.RawMessage) *automaticArtistReviewDelivery {
	t.Helper()
	return prepareAutomaticArtistDelivery(t, payload, false)
}

// TestAutomaticArtistManualReviewParkCompletesOperation proves that the
// acquisition park is a durable handoff: the operation ends successfully with
// its review evidence, while the matching run keeps waiting for policy. It also
// checks the startup ownership proof and the current-operations projection do
// not treat the finished operation as pending background work.
func TestAutomaticArtistManualReviewParkCompletesOperation(t *testing.T) {
	t.Parallel()
	accepted := json.RawMessage(`{"count":0,"offset":0,"created":"2025-01-01T00:00:00Z","artists":[]}`)
	run := prepareAutomaticArtistReviewDelivery(t, accepted)
	runID := run.admission.OriginalRunID

	changed, acquired, err := run.acquisition.Advance(run.ctx, runID, 1, run.jobID, run.claim)
	if err != nil || !changed || !acquired {
		t.Fatalf("park empty artist search: changed=%t acquired=%t err=%v", changed, acquired, err)
	}

	operation, err := run.repository.GetOperation(run.ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if operation.State != "succeeded" || operation.Stage != "manual_review" ||
		operation.FinishedAt == nil || operation.SafeError != nil {
		t.Fatalf("parked operation state/stage/finished/safe_error=%s/%s/%v/%v; want succeeded/manual_review with finish time and no error",
			operation.State, operation.Stage, operation.FinishedAt, operation.SafeError)
	}

	var matchingRun struct {
		State    string     `bun:"state"`
		Current  *int64     `bun:"current_river_job_id"`
		Active   *int64     `bun:"active_river_job_id"`
		Attempt  *int       `bun:"active_river_attempt"`
		Epoch    *int64     `bun:"active_execution_epoch"`
		Quiesced *time.Time `bun:"quiesced_at"`
	}
	if err := run.db.NewRaw(`SELECT state,current_river_job_id,active_river_job_id,
			active_river_attempt,active_execution_epoch,quiesced_at
		FROM matching_run WHERE id=?`, runID).Scan(run.ctx, &matchingRun.State, &matchingRun.Current,
		&matchingRun.Active, &matchingRun.Attempt, &matchingRun.Epoch, &matchingRun.Quiesced); err != nil {
		t.Fatal(err)
	}
	if matchingRun.State != "waiting_policy" || matchingRun.Quiesced != nil || matchingRun.Active != nil || matchingRun.Attempt != nil || matchingRun.Epoch != nil ||
		matchingRun.Current == nil || *matchingRun.Current != run.jobID {
		t.Fatalf("parked run = %+v; want waiting_policy retaining the consumed delivery job %d and no active execution", matchingRun, run.jobID)
	}

	snapshot, exists, err := run.repository.GetMatchingAcquisition(run.ctx, runID)
	if err != nil || !exists || snapshot.Phase != "waiting_policy" {
		t.Fatalf("parked acquisition phase=%q exists=%t err=%v; want waiting_policy", snapshot.Phase, exists, err)
	}
	var disposition struct {
		State  string `json:"state"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(snapshot.Output, &disposition); err != nil ||
		disposition.State != "waiting_policy" || disposition.Reason != "artist_search_no_results" {
		t.Fatalf("parked acquisition output=%s err=%v; want waiting_policy/artist_search_no_results", snapshot.Output, err)
	}

	// The review is the durable handoff evidence. It stays readable after the
	// operation completes and carries the accepted empty-search receipt.
	var evidence []byte
	if err := run.db.NewRaw(`SELECT evaluation_evidence FROM incoming_match_evaluation
		WHERE group_id=? AND target_run_id=?`, run.source.group.ID, runID).Scan(run.ctx, &evidence); err != nil {
		t.Fatalf("read persisted artist review evidence: %v", err)
	}
	var reviewEvidence struct {
		Proposal json.RawMessage `json:"review_proposal"`
		Accepted struct {
			RequestID uuid.UUID `json:"request_id"`
			CacheKey  string    `json:"cache_key"`
		} `json:"accepted_artist_search"`
	}
	if err := json.Unmarshal(evidence, &reviewEvidence); err != nil || len(reviewEvidence.Proposal) == 0 ||
		reviewEvidence.Accepted.RequestID == uuid.Nil || reviewEvidence.Accepted.CacheKey == "" {
		t.Fatalf("persisted artist review evidence is incomplete: %s err=%v", evidence, err)
	}
	// Another accepted dependency is not the search proved by the acquisition.
	unrelatedRequest := uuid.New()
	const unrelatedCacheKey = `artist-search:0:10:artist:"Unrelated Artist"`
	if _, err := run.db.NewRaw(`INSERT INTO operation(id,kind,state,stage,input_snapshot,provider_cache_key,
		provider_source_id,provider_configuration_identity,finished_at)
		SELECT ?,'provider_artist_search','succeeded','complete','{"query":"artist:\"Unrelated Artist\""}',?,
			provider_source_id,provider_configuration_identity,now()
		FROM operation WHERE id=?`, unrelatedRequest, unrelatedCacheKey, reviewEvidence.Accepted.RequestID).Exec(run.ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := run.db.NewRaw(`INSERT INTO matching_provider_dependency
		(parent_run_id,request_id,cache_key,terminal_outcome,settled_at,accepted_artist_response)
		VALUES (?,?,?,'succeeded',now(),jsonb_build_object('kind','provider_artist_search','cache_key',?::text,
			'payload','{"artists":[{"name":"Unrelated Artist"}]}'::jsonb))`,
		runID, unrelatedRequest, unrelatedCacheKey, unrelatedCacheKey).Exec(run.ctx); err != nil {
		t.Fatal(err)
	}
	reviews := service.NewMatchingReviewService(persistence.NewIncomingMatchCandidateRepository(run.db))
	review, err := reviews.Get(run.ctx, run.source.group.ID)
	if err != nil || !review.Evaluated || !review.ProposalAvailable {
		t.Fatalf("read completed artist review: evaluated=%t proposal=%t err=%v", review.Evaluated, review.ProposalAvailable, err)
	}
	history := review.AutomaticHistory
	if history == nil || history.Status != "no_results" || history.Revision != review.EvaluationRevision ||
		len(history.Stages) != 1 || history.Stages[0].Stage != "artist" ||
		history.Stages[0].Query != `(artist:"Fixture Artist" OR artist:"fixture artist")` ||
		history.Stages[0].Count == nil || *history.Stages[0].Count != 0 ||
		history.Stages[0].Reason != "artist_search_no_results" {
		t.Fatalf("empty artist search history = %+v; evaluation revision = %q", history, review.EvaluationRevision)
	}

	// The handoff has no live background work, so the startup ownership proof
	// must still recognize the durable review wait even though the operation is
	// terminal, and the current-operations projection must not list it.
	owned, err := run.repository.IsMatchingRuntimeScannerOwnedOperation(run.ctx, runID)
	if err != nil || !owned {
		t.Fatalf("parked review ownership=%t err=%v; want the durable review wait to be recognized", owned, err)
	}
	rows, _, err := run.repository.ListCurrentOperations(run.ctx, persistence.CurrentOperationsFilter{Kind: "matching", Status: "all"})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.ID == runID {
			t.Fatalf("completed manual-review handoff is still listed as a current operation: %+v", row.Operation)
		}
	}
	var consumed bool
	if err := run.db.NewRaw(`SELECT consumed_at IS NOT NULL FROM matching_delivery
		WHERE run_id=? AND river_job_id=?`, runID, run.jobID).Scan(run.ctx, &consumed); err != nil || !consumed {
		t.Fatalf("parked review delivery consumed=%t err=%v; want the claimed handoff consumed", consumed, err)
	}
	if _, err := run.db.NewRaw(`UPDATE matching_acquisition_phase SET response_provenance='[]' WHERE run_id=?`,
		runID).Exec(run.ctx); err != nil {
		t.Fatal(err)
	}
	review, err = reviews.Get(run.ctx, run.source.group.ID)
	if err != nil || review.AutomaticHistory == nil || len(review.AutomaticHistory.Stages) != 1 {
		t.Fatalf("history without search attribution = %+v, err=%v", review.AutomaticHistory, err)
	}
	if stage := review.AutomaticHistory.Stages[0]; stage.Query != "" || stage.Count != nil {
		t.Fatalf("unattributed artist history guessed a query or count: %+v", stage)
	}
}

func prepareAutomaticArtistOutageDelivery(t *testing.T) *automaticArtistReviewDelivery {
	t.Helper()
	return prepareAutomaticArtistDelivery(t, nil, true)
}

func prepareAutomaticArtistDelivery(t *testing.T, payload json.RawMessage, outage bool) *automaticArtistReviewDelivery {
	return prepareAutomaticArtistDeliveryWithSetup(t, payload, outage, nil)
}

func prepareAutomaticArtistDeliveryWithSetup(t *testing.T, payload json.RawMessage, outage bool, setup func(context.Context, *bun.DB, *incomingMatchFixture)) *automaticArtistReviewDelivery {
	t.Helper()
	pending := preparePendingAutomaticArtistDelivery(t, setup)
	run := pending.automaticArtistReviewDelivery
	ctx, db, repository, cache, client := run.ctx, run.db, run.repository, run.cache, pending.client
	admission, providerOperation, fence := run.admission, pending.operation, pending.fence
	providerJobID, providerEpoch, cacheKey := fence.RiverJobID, fence.ExecutionEpoch, *providerOperation.ProviderCacheKey
	if outage {
		if changed, err := repository.TransitionProviderOperationForDeliveryWithMatchingWake(ctx, providerOperation.ID, 1, providerJobID, providerEpoch, client, func(operation *persistence.Operation) error {
			message := "MusicBrainz is temporarily unavailable."
			operation.State, operation.Stage, operation.SafeError = "failed", persistence.MusicBrainzUnavailableStage, &message
			finished := time.Now().UTC()
			operation.FinishedAt = &finished
			return nil
		}); err != nil || !changed {
			t.Fatalf("settle provider outage and wake matching: changed=%v err=%v", changed, err)
		}
	} else {
		pending.exec(t, `INSERT INTO app_setting(setting_name,setting_value)
			VALUES ('musicbrainz_mode','self-hosted'),('musicbrainz_base_url','https://musicbrainz.example')
			ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`)
		if _, err := cache.ReserveMandatoryArtistSearchAttempt(ctx, fence); err != nil {
			t.Fatalf("reserve accepted artist-search response: %v", err)
		}
		if err := cache.ApplySuccessfulDiscovery(ctx, persistence.ProviderSuccessfulResponse{
			Ticket: persistence.ProviderRefreshTicket{
				ProviderSourceID: *providerOperation.ProviderSourceID, ProviderID: *providerOperation.ProviderID,
				CacheKey: cacheKey, ConfigurationIdentity: *providerOperation.ProviderConfigurationIdentity,
			},
			FetchedAt: time.Now().UTC(), Revision: "artist-search-r1", Payload: payload,
			Delivery: &fence,
		}); err != nil {
			t.Fatalf("persist accepted artist-search response: %v", err)
		}
		if changed, err := cache.SettleAcceptedMandatoryArtistSearch(ctx, fence, client, "complete"); err != nil || !changed {
			t.Fatalf("settle accepted provider delivery and wake matching: changed=%v err=%v", changed, err)
		}
		accepted, err := repository.GetMatchingArtistResponse(ctx, admission.OriginalRunID, providerOperation.ID)
		if err != nil || accepted == nil || accepted.Kind != "provider_artist_search" ||
			accepted.CacheKey != cacheKey || !sameJSON(accepted.Payload, payload) ||
			accepted.Revision == nil || *accepted.Revision != "artist-search-r1" {
			t.Fatalf("read accepted artist response: receipt=%+v err=%v", accepted, err)
		}
	}
	if _, err := db.NewRaw(`UPDATE river_job SET state='running',attempt=1 WHERE id=?`, run.jobID).Exec(ctx); err != nil {
		t.Fatalf("prepare registered matching River delivery: %v", err)
	}
	claim, outcome, err := repository.ClaimMatchingDelivery(ctx, admission.OriginalRunID, 1, run.jobID, 1)
	if err != nil || outcome != persistence.MatchingDeliveryClaimed {
		t.Fatalf("claim admitted evaluation delivery: claim=%+v outcome=%v err=%v", claim, outcome, err)
	}
	run.claim = claim
	return run
}

type pendingAutomaticArtistDelivery struct {
	*automaticArtistReviewDelivery
	operation *persistence.Operation
	fence     persistence.ProviderDeliveryFence
	client    persistence.RiverInserter
}

func preparePendingAutomaticArtistDelivery(t *testing.T, setup func(context.Context, *bun.DB, *incomingMatchFixture)) pendingAutomaticArtistDelivery {
	t.Helper()
	ctx := context.Background()
	db := testpostgres.OpenMigratedWithRiver(t)
	sourceFixture := newIncomingMatchFixture(t, ctx, db)
	if setup != nil {
		setup(ctx, db, sourceFixture)
	}
	repository := persistence.NewSetupManagerRepository(db)
	inventory := persistence.NewSourceInventoryRepository(db)
	client := openScanEnqueueRiver(t, db)

	var event persistence.IncomingMatchingReconcileEvent
	if err := db.NewSelect().Model(&event).Where("reason = ?", "analysis_success").Order("created_at ASC").Order("id ASC").Limit(1).Scan(ctx); err != nil {
		t.Fatalf("read analysis-success reconciliation event: %v", err)
	}
	if err := inventory.DispatchPendingMatchingReconciliations(ctx, client); err != nil {
		t.Fatalf("dispatch reconciliation event: %v", err)
	}
	requests, err := inventory.ReadPendingCurrentRequests(ctx)
	if err != nil {
		t.Fatalf("read observed current matching requests: %v", err)
	}
	var requestGeneration int64
	for _, request := range requests {
		if request.GroupID == sourceFixture.group.ID {
			requestGeneration = request.RequestedGeneration
			break
		}
	}
	if requestGeneration < 1 {
		t.Fatalf("fixture current request generation = %d, want an observed positive generation", requestGeneration)
	}
	dispatched, err := inventory.GetIncomingMatchingReconciliationEvent(ctx, event.ID)
	if err != nil || dispatched.RegisteredJobID == nil {
		t.Fatalf("read dispatched reconciliation event: event=%+v err=%v", dispatched, err)
	}
	epoch, claimed, err := inventory.ClaimIncomingMatchingReconciliationDelivery(ctx, event.ID, *dispatched.RegisteredJobID, 1)
	if err != nil || !claimed {
		t.Fatalf("claim reconciliation delivery: epoch=%d claimed=%v err=%v", epoch, claimed, err)
	}
	var source struct {
		ProviderID uuid.UUID `bun:"provider_id"`
		Endpoint   string    `bun:"endpoint"`
		Identity   string    `bun:"configuration_identity"`
	}
	if err := db.NewRaw(`SELECT provider_id,endpoint,configuration_identity FROM provider_source WHERE id=?`, sourceFixture.source).Scan(ctx, &source); err != nil {
		t.Fatalf("read provider source fence: %v", err)
	}
	query := json.RawMessage(`{"schema_version":1,"query":"(artist:\"Fixture Artist\" OR artist:\"fixture artist\")","offset":0,"limit":10}`)
	cacheKey := `artist-search:0:10:(artist:"Fixture Artist" OR artist:"fixture artist")`
	parent := &persistence.Operation{ID: uuid.New(), Kind: "matching_evaluation_v1", State: "queued", Stage: "waiting_provider", InputSnapshot: json.RawMessage(`{}`), Attempt: 1}
	providerOperation := &persistence.Operation{
		ID: uuid.New(), Kind: "provider_artist_search", State: "queued", Stage: "queued", InputSnapshot: query,
		ProviderSourceID: &sourceFixture.source, ProviderID: &source.ProviderID,
		ProviderConfigurationIdentity: &source.Identity, ProviderEndpoint: source.Endpoint,
		ProviderCacheKey: &cacheKey, Attempt: 1,
	}
	admission, err := repository.AdmitAutomaticArtistMatchingRun(ctx, client, persistence.AutomaticArtistMatchingAdmission{
		Parent: parent, ParentArgs: persistence.MatchingEvaluationWakeArgs{OperationID: parent.ID},
		Provider: persistence.MatchingProviderRequest{Operation: providerOperation, Args: service.ProviderFetchOperationArgs{OperationID: providerOperation.ID}},
		GroupID:  sourceFixture.group.ID, ExpectedGroupRevision: sourceFixture.group.Revision,
		PolicyVersion: "matching-rapidfuzz-v1", ArtistQueryPlanVersion: 1, QueryDescriptor: query,
		EventID: event.ID, EventRiverJobID: *dispatched.RegisteredJobID, EventRiverAttempt: 1, EventDeliveryEpoch: epoch,
		RequestGeneration: requestGeneration,
	})
	if err != nil {
		t.Fatalf("admit real automatic artist matching run: %v", err)
	}
	if admission.Operation == nil || admission.Operation.RiverJobID == nil || providerOperation.RiverJobID == nil {
		t.Fatal("automatic admission did not return registered operations")
	}
	providerJobID := *providerOperation.RiverJobID
	if _, err := db.NewRaw(`UPDATE river_job SET state='running',attempt=1 WHERE id=?`, providerJobID).Exec(ctx); err != nil {
		t.Fatalf("prepare provider River delivery: %v", err)
	}
	providerEpoch, providerClaimed, err := repository.ClaimProviderOperationDelivery(ctx, providerOperation.ID, 1, providerJobID)
	if err != nil || !providerClaimed {
		t.Fatalf("claim provider operation delivery: epoch=%d claimed=%v err=%v", providerEpoch, providerClaimed, err)
	}
	if changed, err := repository.TransitionProviderOperationForDelivery(ctx, providerOperation.ID, 1, providerJobID, providerEpoch, func(operation *persistence.Operation) error {
		operation.State, operation.Stage = "running", "fetching"
		return nil
	}); err != nil || !changed {
		t.Fatalf("start provider operation delivery: changed=%v err=%v", changed, err)
	}
	cache := persistence.NewProviderCacheRepository(db)
	return pendingAutomaticArtistDelivery{
		automaticArtistReviewDelivery: &automaticArtistReviewDelivery{
			ctx: ctx, db: db, source: sourceFixture, repository: repository, cache: cache,
			admission: admission, jobID: *admission.Operation.RiverJobID,
			acquisition: service.NewMatchingAcquisitionService(repository, artistReviewCachedProvider{cache: cache, sourceID: sourceFixture.source}, client),
		},
		operation: providerOperation, client: client,
		fence: persistence.ProviderDeliveryFence{OperationID: providerOperation.ID, Attempt: 1, RiverJobID: providerJobID, ExecutionEpoch: providerEpoch},
	}
}
