//go:build integration

package persistence_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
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
	changed, acquired, err := run.acquisition.AdvanceDelivery(run.ctx, run.admission.OriginalRunID, 1, run.jobID, run.claim, 0)
	if err != nil || !changed || !acquired {
		t.Fatalf("park owned empty search without cache: changed=%t acquired=%t err=%v", changed, acquired, err)
	}
	finishEmptyRecovery(t, run)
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
	changed, acquired, err := run.acquisition.AdvanceDelivery(ctx, run.admission.OriginalRunID, 1, run.jobID, run.claim, 0)
	if err != nil || !changed || !acquired {
		t.Fatalf("park empty search: changed=%t acquired=%t err=%v", changed, acquired, err)
	}
	finishEmptyRecovery(t, run)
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

	recovered := prepareAutomaticArtistReviewDelivery(t, json.RawMessage(`{"count":0,"offset":0,"created":"2025-01-01T00:00:00Z","artists":[]}`))
	changed, acquired, err = recovered.acquisition.AdvanceDelivery(recovered.ctx, recovered.admission.OriginalRunID, 1, recovered.jobID, recovered.claim, 0)
	if err != nil || !changed || !acquired {
		t.Fatalf("park second empty search: changed=%t acquired=%t err=%v", changed, acquired, err)
	}
	if _, err := recovered.db.NewRaw(`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,fields,field_evidence,authority,fetch_order,complete,content_revision,last_successful_check_at)
		VALUES (?,?,'recording','dddddddd-dddd-4ddd-8ddd-dddddddddddd','Fixture Track',
		'{"title":"Fixture Track","artist-credit":[]}',
		'{"__direct_recording_lookup":{"authority":3,"fetch_order":2},"artist-credit":{"authority":3,"fetch_order":2},"name":{"authority":3,"fetch_order":2},"title":{"authority":3,"fetch_order":2}}',3,2,true,1,now())
		ON CONFLICT (provider_source_id,entity_kind,provider_key) DO UPDATE SET name=EXCLUDED.name,fields=EXCLUDED.fields,
		field_evidence=EXCLUDED.field_evidence,authority=EXCLUDED.authority,fetch_order=EXCLUDED.fetch_order,complete=true,content_revision=1,last_successful_check_at=now()`,
		recovered.source.source, recovered.source.provider).Exec(recovered.ctx); err != nil {
		t.Fatal(err)
	}
	finishEmptyRecovery(t, recovered, recovered.source.releaseKeys[0])
	var calculationJob int64
	if err := recovered.db.NewRaw(`UPDATE river_job SET state='running',attempt=1 WHERE id=(SELECT river_job_id FROM operation WHERE id=?) RETURNING id`,
		recovered.admission.OriginalRunID).Scan(recovered.ctx, &calculationJob); err != nil {
		t.Fatal(err)
	}
	delivery, err := recovered.repository.ClaimCurrentArtistCalculationDelivery(recovered.ctx, recovered.admission.OriginalRunID, calculationJob, 1)
	if err != nil || delivery == nil || delivery.RecoveryVersion != policy.RecoveryPlanVersion || len(delivery.ReleaseIDs) != 1 || delivery.ReleaseIDs[0] != recovered.source.releaseKeys[0] {
		t.Fatalf("claim recovery calculation: delivery=%+v err=%v", delivery, err)
	}
	start, err := recovered.repository.ReadCurrentArtistCalculationStart(recovered.ctx, uuid.Nil, delivery.GroupID, delivery.ReleaseIDs)
	if err != nil {
		t.Fatal(err)
	}
	result, err := service.CalculateArtistDeliveryResult(recovered.ctx, start.CurrentArtistCalculationInput, delivery.RecoveryVersion)
	if err != nil {
		t.Fatal(err)
	}
	published, err := recovered.repository.PublishCurrentArtistCalculationForDelivery(recovered.ctx, recovered.admission.OriginalRunID, delivery.Attempt, calculationJob, delivery.Claim, start, result)
	if err != nil || !published {
		t.Fatalf("publish recovery calculation: published=%t err=%v", published, err)
	}
	var recovery bool
	if err := recovered.db.NewRaw(`SELECT (current_artist_input->>'recovery')::boolean FROM incoming_match_evaluation WHERE group_id=?`, delivery.GroupID).Scan(recovered.ctx, &recovery); err != nil || !recovery {
		t.Fatalf("recovery tie rule missing from evaluation: %t, %v", recovery, err)
	}
}

func finishEmptyRecovery(t *testing.T, recovery *automaticArtistReviewDelivery, releaseIDs ...string) {
	t.Helper()
	client := openScanEnqueueRiver(t, recovery.db)
	runID := recovery.admission.OriginalRunID
	snapshot, found, err := recovery.repository.GetMatchingAcquisition(recovery.ctx, runID)
	if err != nil || !found || len(snapshot.Intent.InitialProviderInputs) != 1 {
		t.Fatalf("read recovery acquisition: found=%t err=%v", found, err)
	}
	request := snapshot.Intent.InitialProviderInputs[0]
	receipt, err := recovery.repository.GetMatchingArtistResponse(recovery.ctx, runID, request.OperationID)
	if err != nil || receipt == nil {
		t.Fatalf("read initial receipt: %v", err)
	}
	digest := sha256.Sum256(receipt.Payload)
	provenance, err := json.Marshal([]map[string]any{{"request_id": request.OperationID, "cache_key": request.CacheKey, "payload_sha256": fmt.Sprintf("%x", digest)}})
	if err != nil {
		t.Fatal(err)
	}
	phase := persistence.MatchingAcquisitionPhase{
		Revision: snapshot.Revision + 1, Phase: "waiting_policy",
		Input: json.RawMessage(request.Input), Output: json.RawMessage(`{"state":"waiting_policy","reason":"artist_search_no_results"}`),
		ResponseProvenance: provenance,
	}
	var job struct {
		ID    int64           `bun:"id"`
		Queue string          `bun:"queue"`
		Args  json.RawMessage `bun:"args"`
	}
	if err := recovery.db.NewRaw(`SELECT id, queue, args FROM river_job WHERE args->>'operation_id'=? AND args->>'recovery_version'=? ORDER BY id DESC LIMIT 1`,
		runID.String(), fmt.Sprint(policy.RecoveryPlanVersion)).Scan(recovery.ctx, &job); err != nil {
		t.Fatalf("read recovery delivery: %v", err)
	}
	if job.ID == recovery.jobID || job.Queue != persistence.MusicBrainzFetchQueue {
		t.Fatalf("unexpected recovery delivery: %+v", job)
	}
	if _, err := recovery.db.NewRaw(`UPDATE river_job SET state='running',attempt=1 WHERE id=?`, job.ID).Exec(recovery.ctx); err != nil {
		t.Fatal(err)
	}
	claim, outcome, err := recovery.repository.ClaimMatchingDelivery(recovery.ctx, runID, 1, job.ID, 1)
	if err != nil || outcome != persistence.MatchingDeliveryClaimed {
		t.Fatalf("claim recovery delivery: claim=%+v outcome=%v err=%v", claim, outcome, err)
	}
	var identity string
	if err := recovery.db.NewRaw(`SELECT configuration_identity FROM provider_source WHERE id=?`, recovery.source.source).Scan(recovery.ctx, &identity); err != nil {
		t.Fatal(err)
	}
	result := &persistence.MatchingRecoveryResult{
		ReleaseIDs: []string{},
		Dependencies: persistence.MatchingCanonicalDependencies{
			SchemaVersion: persistence.MatchingCanonicalDependenciesSchemaVersion,
			Scope:         persistence.MatchingCanonicalScope{ProviderSourceID: recovery.source.source, ConfigurationIdentity: identity},
			Entities:      []persistence.MatchingCanonicalEntityRef{}, Discographies: []persistence.MatchingCanonicalDiscographyRef{},
		},
	}
	if len(releaseIDs) > 0 {
		projection, err := recovery.cache.GetCanonicalMusicBrainzMatchingSnapshot(recovery.ctx, "https://musicbrainz.example/ws/2", identity, releaseIDs, nil)
		if err != nil || projection.CanonicalDependencies == nil {
			t.Fatalf("read recovery projection: err=%v", err)
		}
		result.ReleaseIDs = releaseIDs
		result.Dependencies = *projection.CanonicalDependencies
	}
	stages := policy.PlanRecoverySearch(policy.RecoveryEmpty, []map[string][]string{{"ALBUM": {"Test Album"}}})
	result.Evidence, err = json.Marshal(map[string]any{
		"version": policy.RecoveryPlanVersion, "shortlist": result.ReleaseIDs,
		"receipts": []map[string]any{
			{"stage": "initial", "key": request.CacheKey, "digest": fmt.Sprintf("%x", digest), "count": 0},
			{"stage": stages[0].Key, "key": "release-search:0:10:Test Album", "digest": fmt.Sprintf("%x", sha256.Sum256([]byte("album response"))), "count": len(releaseIDs)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	changed, err := recovery.repository.RouteEmptyArtistRecovery(recovery.ctx, client, runID, 1, job.ID, claim, snapshot.Revision, phase, result)
	if err != nil || !changed {
		t.Fatalf("park empty recovery result: changed=%t err=%v", changed, err)
	}
	var evidence []byte
	recovery.jobID, recovery.claim = job.ID, claim
	phaseName := "waiting_policy"
	if len(releaseIDs) > 0 {
		phaseName = "artist_recovery"
	}
	if err := recovery.db.NewRaw(`SELECT output FROM matching_acquisition_phase WHERE run_id=? AND phase=?`, runID, phaseName).Scan(recovery.ctx, &evidence); err != nil {
		t.Fatalf("read recovery review evidence: %v", err)
	}
	if !json.Valid(evidence) || !bytes.Contains(evidence, []byte("recovery")) {
		t.Fatalf("missing recovery attempt evidence: %s", evidence)
	}
}

func TestArtistMatchingRejectsMissingCanonicalModeBeforePublication(t *testing.T) {
	t.Parallel()
	accepted := json.RawMessage(`{"count":1,"offset":0,"created":"2025-01-01T00:00:00Z","artists":[{"id":"11111111-1111-4111-8111-111111111111","name":"Completely Different Performer"}]}`)
	run := prepareAutomaticArtistReviewDelivery(t, accepted)
	// Corrupt the current admission after the request-owned response arrived.
	result, err := run.db.NewRaw(`UPDATE matching_acquisition_phase SET output=output - 'canonical_mode'
		WHERE run_id=? AND revision=0 AND output->>'canonical_mode'='canonical_artist_v1'`, run.admission.OriginalRunID).Exec(run.ctx)
	if err != nil {
		t.Fatalf("remove canonical mode: %v", err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("remove canonical mode: rows=%d err=%v", n, err)
	}
	changed, acquired, err := run.acquisition.AdvanceDelivery(run.ctx, run.admission.OriginalRunID, 1, run.jobID, run.claim, 0)
	if !errors.Is(err, persistence.ErrMatchingDiscoveryProvenanceMissing) || changed || acquired {
		t.Fatalf("missing canonical mode: changed=%t acquired=%t err=%v", changed, acquired, err)
	}
	var published bool
	if err := run.db.NewRaw(`SELECT EXISTS (SELECT FROM incoming_match_evaluation WHERE target_run_id=?)`,
		run.admission.OriginalRunID).Scan(run.ctx, &published); err != nil || published {
		t.Fatalf("review after missing admission evidence: published=%t err=%v", published, err)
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
	changed, acquired, err := run.acquisition.AdvanceDelivery(run.ctx, run.admission.OriginalRunID, 1, run.jobID, run.claim, 0)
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

	// Exercise the persisted ownership fence separately from delivery.
	// A returned correction can request ordinary matching but must
	// never inherit the separate outage-specific Local grant.
	checkOwner := func(query string, want uuid.UUID) {
		t.Helper()
		if _, err := run.db.ExecContext(run.ctx, query, groupID); err != nil {
			t.Fatal(err)
		}
		got, err := outages.CurrentMatchingMusicBrainzOutageFallback(run.ctx, groupID, admitted+1)
		if err != nil || got != want {
			t.Fatalf("outage owner=%s want=%s err=%v", got, want, err)
		}
	}
	checkOwner(`UPDATE incoming_group SET manual=true WHERE id=?`, uuid.Nil)
	checkOwner(`INSERT INTO incoming_group_matching_authority(group_id,mode,revision) VALUES (?,'automatic',2)`, uuid.Nil)
	checkOwner(`UPDATE matching_run_target SET authority_revision=2 WHERE group_id=?`, uuid.Nil)
	checkOwner(`UPDATE matching_run_target SET authority_revision=0 WHERE group_id=?`, uuid.Nil)
	checkOwner(`DELETE FROM incoming_group_matching_authority WHERE group_id=?`, uuid.Nil)
	checkOwner(`UPDATE incoming_group SET manual=false WHERE id=?`, outageRunID)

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

type artistReviewProvider struct{}

func (artistReviewProvider) PrepareOperation(context.Context, string, string, int, int, bool) (*persistence.Operation, error) {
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

	changed, acquired, err := run.acquisition.AdvanceDelivery(run.ctx, runID, 1, run.jobID, run.claim, 0)
	if err != nil || !changed || !acquired {
		t.Fatalf("park empty artist search: changed=%t acquired=%t err=%v", changed, acquired, err)
	}
	finishEmptyRecovery(t, run)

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
		WHERE group_id=? AND target_run_id=? AND result_kind=?`, run.source.group.ID, runID,
		persistence.MatchingProviderFencedResultKind).Scan(run.ctx, &evidence); err != nil {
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
		len(history.Stages) != 2 || history.Stages[0].Stage != "artist" ||
		history.Stages[1].Stage != "album" || history.Stages[1].Query != "Test Album" ||
		history.Stages[1].Count == nil || *history.Stages[1].Count != 0 ||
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
	rows, _, _, err := run.repository.ListCurrentOperationsWithIssueCount(run.ctx, persistence.CurrentOperationsFilter{Kind: "matching", Status: "all"})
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
	if err != nil || review.AutomaticHistory == nil || len(review.AutomaticHistory.Stages) != 2 {
		t.Fatalf("history without search attribution = %+v, err=%v", review.AutomaticHistory, err)
	}
	if stage := review.AutomaticHistory.Stages[0]; stage.Query != "" || stage.Count != nil {
		t.Fatalf("unattributed artist history guessed a query or count: %+v", stage)
	}
	var checked time.Time
	var source persistence.AutomaticFallbackProviderSource
	if err := run.db.NewRaw(`SELECT s.last_success_at,p.id,p.provider_id,p.endpoint,p.configuration_identity
		FROM catalog_search_schedule s JOIN provider_source p ON p.id=s.source_id
		WHERE s.group_id=? AND s.code='musicbrainz'`, run.source.group.ID).Scan(run.ctx, &checked, &source.ID, &source.ProviderID, &source.Endpoint, &source.ConfigurationIdentity); err != nil || checked.IsZero() {
		t.Fatalf("completed empty search not recorded: %v", err)
	}
	if _, err := run.db.NewRaw(`UPDATE incoming_matching_generation SET reconciled_generation=requested_generation WHERE group_id=?`, run.source.group.ID).Exec(run.ctx); err != nil {
		t.Fatal(err)
	}
	if err := run.cache.ScheduleIncomingCatalogSearch(run.ctx, "musicbrainz", &source, checked.Add(720*time.Hour)); err != nil {
		t.Fatal(err)
	}
	var scheduled bool
	if err := run.db.NewRaw(`SELECT delivery_id IS NOT NULL FROM catalog_search_schedule
		WHERE group_id=? AND code='musicbrainz'`, run.source.group.ID).Scan(run.ctx, &scheduled); err != nil || !scheduled {
		t.Fatalf("finished waiting_policy blocked rescheduling: %v", err)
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
	// This fixture exercises the artist-search route, which requires no album.
	if _, err := db.ExecContext(ctx, `UPDATE media_metadata_result SET observed_tags=observed_tags - 'ALBUM'`); err != nil {
		t.Fatal(err)
	}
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
		ArtistQueryPlanVersion: 1, QueryDescriptor: query,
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
			acquisition: service.NewMatchingAcquisitionService(repository, artistReviewProvider{}, client),
		},
		operation: providerOperation, client: client,
		fence: persistence.ProviderDeliveryFence{OperationID: providerOperation.ID, Attempt: 1, RiverJobID: providerJobID, ExecutionEpoch: providerEpoch},
	}
}

func markScheduledArtistRun(t *testing.T, run *automaticArtistReviewDelivery) int64 {
	t.Helper()
	var generation int64
	if err := run.db.NewRaw(`WITH ack AS (
		UPDATE incoming_matching_generation SET reconciled_generation=requested_generation
		WHERE current_run_id=? RETURNING group_id,current_run_id,requested_generation)
		INSERT INTO catalog_search_schedule(group_id,code,generation,run_id,source_id,configuration_identity,first_seen_at)
		SELECT group_id,'musicbrainz',requested_generation,current_run_id,r.provider_source_id,r.provider_configuration_identity,now()-interval '31 days'
		FROM ack JOIN matching_run r ON r.id=ack.current_run_id RETURNING generation`, run.admission.OriginalRunID).Scan(run.ctx, &generation); err != nil || generation < 1 {
		t.Fatalf("seed scheduled run: %v", err)
	}
	return generation
}
