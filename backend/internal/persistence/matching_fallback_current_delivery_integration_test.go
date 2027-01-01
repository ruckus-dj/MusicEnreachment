//go:build integration

package persistence_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver"
	"github.com/riverqueue/river/rivertype"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/jobs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestCurrentFallbackDispatchConsumesActualAcceptedEmptyStage(t *testing.T) {
	t.Parallel()
	f := seedFallbackSQLRun(t, true)
	ctx := f.ctx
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
	if _, err := f.db.NewRaw(`UPDATE app_setting SET setting_value=? WHERE setting_name='musicbrainz_config_identity'`, uuid.NewString()).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if changed, err := f.repository.WaitForCurrentFallbackInputs(ctx, client, f.runID, *claim, observed, missing, nil); changed || !errors.Is(err, persistence.ErrCurrentFallbackScopeChanged) {
		t.Fatalf("removed source did not retire wait scope: changed=%v err=%v", changed, err)
	}
	if _, err := f.db.NewRaw(`UPDATE app_setting SET setting_value=? WHERE setting_name='musicbrainz_config_identity'`, f.identity).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	cache := persistence.NewProviderCacheRepository(f.db)
	providerID := f.admission.Source.ProviderID
	provider := currentFallbackProviderFixture{sourceID: f.sourceID, identity: f.identity, providerID: providerID}
	plan := readFallbackFixturePlan(t, f)
	var ready persistence.CurrentFallbackCalculationStart
	var order int64
	for index := range plan.Stages {
		// A real empty receipt suffices even while its provider operation is running.
		acceptFallbackFixtureSearch(t, f, cache, index, "", "")
		ready, err = f.repository.ReadCurrentFallbackReadiness(ctx, f.runID, service.RankCurrentFallbackReleases)
		if err != nil {
			t.Fatal(err)
		}
		if index+1 == len(plan.Stages) {
			break
		}
		if ready.Exhausted || ready.NextStage == nil || ready.Order <= order || len(ready.Stages) != 1 || ready.Stages[0].Index != index {
			t.Fatalf("unexpected stage %d after order %d: %+v", index, order, ready)
		}
		order = ready.Order
		if changed, err := f.repository.DispatchCurrentFallbackCalculationForDelivery(ctx, client, f.runID, *claim, ready); changed ||
			!errors.Is(err, persistence.ErrCurrentFallbackCalculationInputsChanged) {
			t.Fatalf("premature calculation: changed=%v err=%v", changed, err)
		}
		op, err := mbcatalog.PrepareStage(ctx, provider, *ready.NextStage)
		if err != nil {
			t.Fatal(err)
		}
		child := persistence.MatchingProviderRequest{Operation: op, Args: service.ProviderFetchOperationArgs{OperationID: op.ID}}
		advance := func() (bool, error) {
			return f.repository.AdvanceCurrentFallbackSearchForDelivery(ctx, client, f.runID, *claim, ready, child)
		}
		if index == 0 {
			// A commit between readiness and admission fences only the old read.
			if _, err := f.db.NewRaw(`UPDATE incoming_matching_generation SET committed_current_artist_order=? WHERE group_id=?`,
				order, f.admission.GroupID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			if changed, err := advance(); changed || !errors.Is(err, persistence.ErrIncomingMatchConflict) {
				t.Fatalf("superseded order advanced: changed=%v err=%v", changed, err)
			}
			ready, err = f.repository.ReadCurrentFallbackReadiness(ctx, f.runID, service.RankCurrentFallbackReleases)
			if err != nil || ready.Order <= order {
				t.Fatalf("fresh order=%d after %d: %v", ready.Order, order, err)
			}
			order = ready.Order
		}
		if changed, err := advance(); !changed || err != nil {
			t.Fatalf("advance stage %d: changed=%v err=%v", index, changed, err)
		}
		if changed, err := advance(); changed || err != nil {
			t.Fatalf("replayed stage %d: changed=%v err=%v", index, changed, err)
		}
		handled, claim, err = f.repository.ClaimCurrentFallbackWake(ctx, f.runID, currentFallbackRunningJob(t, f), 1)
		if err != nil || !handled || claim == nil {
			t.Fatalf("claim next wake: %t %+v %v", handled, claim, err)
		}
	}
	if order == 0 || !ready.Exhausted || ready.Order != 0 {
		t.Fatalf("expected exhausted plan awaiting its calculation order: %+v", ready)
	}
	// Recreate a pending last receipt. READ COMMITTED must see the real
	// commit on a second connection between reading the prefix and the gap.
	last := len(plan.Stages) - 1
	var pending string
	if err := f.db.NewRaw(`DELETE FROM matching_fallback_stage_fact WHERE run_id=? AND stage_index=?
		RETURNING fact::text`, f.runID, last).Scan(ctx, &pending); err != nil {
		t.Fatal(err)
	}
	var gap persistence.CurrentFallbackInputMissing
	if _, err := f.repository.ReadCurrentFallbackReadiness(ctx, f.runID, service.RankCurrentFallbackReleases); !errors.As(err, &gap) || !gap.Search || gap.StageIndex != last {
		t.Fatalf("missing final fact treated as accepted: %+v %v", gap, err)
	}
	calls := 0
	late, err := f.repository.ReadCurrentFallbackReadiness(ctx, f.runID, func(captures []persistence.IncomingGroupingCapture, releases []catalogdb.MatchingRelease) ([]string, error) {
		calls++
		if calls == 1 {
			if _, err := f.db.ExecContext(ctx, `INSERT INTO matching_fallback_stage_fact (run_id,stage_index,fact)
				VALUES (?,?,?::jsonb)`, f.runID, last, pending); err != nil {
				return nil, err
			}
		}
		return service.RankCurrentFallbackReleases(captures, releases)
	})
	if err != nil || calls != len(plan.Stages) || !reflect.DeepEqual(late.Stages, ready.Stages) {
		t.Fatalf("late accepted stage changed the exhausted projection: calls=%d err=%v", calls, err)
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
	if err != nil || start.Order <= order || len(start.Stages) != len(plan.Stages) || start.Stages[0].Fact.Result.Hits == nil ||
		start.Stages[0].Fact.Result.ReleaseIDs == nil || len(start.Stages[0].Fact.Result.Hits) != 0 {
		t.Fatalf("scoring did not read an explicit empty stage: %+v, %v", start, err)
	}
	var correction string
	if err := f.db.NewRaw(`SELECT tag_encoding::text FROM media_metadata_result WHERE id=?`, f.metadataID).Scan(ctx, &correction); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.NewRaw(`UPDATE media_metadata_result SET tag_encoding=NULL WHERE id=?`, f.metadataID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.repository.ReadCurrentFallbackCalculationStart(ctx, f.runID, service.RankCurrentFallbackReleases); !errors.Is(err, persistence.ErrCurrentFallbackScopeChanged) {
		t.Fatalf("fallback search fact survived a changed effective query: %v", err)
	}
	if _, err := f.db.NewRaw(`UPDATE media_metadata_result SET tag_encoding=?::jsonb WHERE id=?`, correction, f.metadataID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	// Switch only the source here. The scoring delivery must request the new generation.
	const nextURL = "https://different.example"
	endpoint := musicbrainz.APIEndpoint(nextURL)
	next := persistence.ProviderSource{
		ID: uuid.New(), ProviderID: providerID, Endpoint: endpoint,
		Namespace:             fmt.Sprintf("musicbrainz:%x", sha256.Sum256([]byte(endpoint))),
		ConfigurationIdentity: uuid.NewString(),
	}
	if err := cache.CreateProviderSource(ctx, &next); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.NewRaw(`UPDATE app_setting SET setting_value=CASE setting_name
		WHEN 'musicbrainz_config_identity' THEN ? ELSE ? END
		WHERE setting_name IN ('musicbrainz_config_identity','musicbrainz_base_url')`, next.ConfigurationIdentity, nextURL).Exec(ctx); err != nil {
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
		ProviderConfigurationIdentity: &provider.identity, ProviderEndpoint: musicbrainz.APIEndpoint(fallbackMusicBrainzURL),
		ProviderExplicitRefresh: refresh}, nil
}

func TestCurrentFallbackDispatchWaitsForDirectRecordingsAndAllSearches(t *testing.T) {
	for _, scenario := range []string{"complete", "post-score sibling", "post-score recovery", "post-score threshold", "post-score restored", "post-score manual",
		"post-score successor", "post-score blocked", "post-score active owner", "post-score lost owner",
		"two cache settlements before run CAS", "browse complete", "browse partial", "browse probe replay",
		"browse probe superseded", "browse probe restart", "browse page redelivery", "browse unauthorized",
		"last recording", "incomplete search", "manual decision",
		"new generation", "startup superseded", "unrelated late recording", "late recording after failure"} {
		t.Run(scenario, func(t *testing.T) { runCurrentFallbackRecording(t, scenario) })
	}
}

func TestCurrentFallbackRecordingOutageAfterAck(t *testing.T) {
	for _, scenario := range []string{"recording outage", "late release success"} {
		t.Run(scenario, func(t *testing.T) { runCurrentFallbackRecording(t, scenario) })
	}
}

func runCurrentFallbackRecording(t *testing.T, scenario string) {
	t.Parallel()
	postScore := strings.HasPrefix(scenario, "post-score ")
	f := seedFallbackRun(t, true, postScore)
	ctx := f.ctx
	var providerID uuid.UUID
	if err := f.db.NewRaw(`SELECT provider_id FROM provider_source WHERE id=?`, f.sourceID).Scan(ctx, &providerID); err != nil {
		t.Fatal(err)
	}
	provider := currentFallbackProviderFixture{sourceID: f.sourceID, identity: f.identity, providerID: providerID}
	client := openScanEnqueueRiver(t, f.db)
	f.repository.SetRiverInserter(client)
	acquisition := service.NewMatchingAcquisitionService(f.repository, provider, client)
	cache := persistence.NewProviderCacheRepository(f.db)
	plan := readFallbackFixturePlan(t, f)
	if len(plan.Stages) < 2 {
		t.Fatal("fixture requires another query after the first full edition")
	}
	releaseID, trackID, recordingID := uuid.NewString(), uuid.NewString(), uuid.NewString()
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
	operations := service.NewOperationsWithRiver(f.repository, client)
	scorer := jobs.NewCurrentFallbackCalculationWorker(acquisition, f.repository, operations)
	score := func(jobID int64) {
		t.Helper()
		if err := scorer.Work(ctx, &river.Job[persistence.CurrentFallbackCalculationJobArgs]{
			JobRow: &rivertype.JobRow{ID: jobID, Attempt: 1},
			Args:   persistence.CurrentFallbackCalculationJobArgs{OperationID: f.runID},
		}); err != nil {
			t.Fatal(err)
		}
	}
	saveCard := func(key string, raw json.RawMessage, graph persistence.ProviderGraph, delivery *persistence.ProviderDeliveryFence) {
		t.Helper()
		ticket, err := cache.BeginRefresh(ctx, f.sourceID, key, f.identity)
		if err != nil {
			t.Fatal(err)
		}
		applyCtx := ctx
		if delivery != nil {
			bounded, parent := holdProviderReceiptParent(t, f.db, f.runID)
			defer func() { _ = parent.Rollback() }()
			applyCtx = bounded
		}
		if err := cache.ApplySuccessfulResponse(applyCtx, persistence.ProviderSuccessfulResponse{
			Ticket: ticket, FetchedAt: time.Now().UTC(), Payload: raw, Graph: graph, Delivery: delivery,
		}); err != nil {
			t.Fatal(err)
		}
	}
	settlementRace := scenario == "two cache settlements before run CAS"
	browse := strings.HasPrefix(scenario, "browse ")
	if strings.HasPrefix(scenario, "browse probe ") {
		recordingID = "00000000-0000-4000-8000-000000000001"
	}
	fullPlan := scenario == "complete" || postScore || browse
	if !settlementRace && !fullPlan && scenario != "startup superseded" {
		ackFallbackGeneration(t, f)
	}
	deadlineCase := !settlementRace && !fullPlan && scenario != "recording outage"
	expiry := scenario == "late release success"
	unrelated := scenario == "unrelated late recording"
	stage := 0
	if deadlineCase && !expiry && scenario != "incomplete search" {
		// Reach the last mandatory query through accepted empty stages.
		for stage < len(plan.Stages)-1 {
			acceptFallbackFixtureSearch(t, f, cache, stage, "", "")
			wake()
			countScorers(0)
			stage++
		}
	}
	search := acceptFallbackFixtureSearch(t, f, cache, stage, releaseID, recordingID)
	if deadlineCase {
		if _, err := f.db.NewRaw(`UPDATE operation SET created_at=created_at-interval '29 minutes',
			started_at=now()-interval '29 minutes' WHERE id=?`, f.runID).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	wake()
	countScorers(0)
	release := json.RawMessage(fmt.Sprintf(`{"id":%q,"title":"Fixture Album","artist-credit":[],"media":[{"position":1,
		"track-count":1,"track-offset":0,"tracks":[{"id":%q,"position":1,"number":"1","title":"Fallback Track",
		"recording":{"id":%q,"title":"Fallback Track"}}]}]}`, releaseID, trackID, recordingID))
	var secondID string
	if settlementRace || browse {
		secondID = uuid.NewString()
		if strings.HasPrefix(scenario, "browse probe ") {
			// The one-shot probe selects the first missing MBID in sorted order.
			secondID = "ffffffff-ffff-4fff-bfff-ffffffffffff"
		}
		release = json.RawMessage(fmt.Sprintf(`{"id":%q,"title":"Fixture Album","artist-credit":[],"media":[{"position":1,
			"track-count":2,"track-offset":0,"tracks":[
			{"id":%q,"position":1,"number":"1","title":"Fallback Track","recording":{"id":%q,"title":"Fallback Track"}},
			{"id":%q,"position":2,"number":"2","title":"Second","recording":{"id":%q,"title":"Second"}}]}]}`,
			releaseID, trackID, recordingID, uuid.NewString(), secondID))
	}
	graph, err := service.NormalizeMusicBrainzReleaseLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: release}})
	if err != nil {
		t.Fatal(err)
	}
	releaseKey := "release-lookup:" + releaseID
	claimLookup := func(key string) (*persistence.Operation, persistence.ProviderDeliveryFence) {
		t.Helper()
		var id uuid.UUID
		if err := f.db.NewRaw(`SELECT request_id FROM matching_provider_dependency WHERE parent_run_id=? AND cache_key=?`,
			f.runID, key).Scan(ctx, &id); err != nil {
			t.Fatal(err)
		}
		op, err := f.repository.GetOperation(ctx, id)
		if err != nil || op == nil || op.RiverJobID == nil {
			t.Fatalf("read lookup: %+v, %v", op, err)
		}
		epoch, claimed, err := f.repository.ClaimProviderOperationDelivery(ctx, id, op.Attempt, *op.RiverJobID)
		if err != nil || !claimed {
			t.Fatalf("claim lookup: %t, %v", claimed, err)
		}
		if err := operations.RunningForProviderDelivery(ctx, op, epoch, "fetching_provider"); err != nil {
			t.Fatal(err)
		}
		return op, persistence.ProviderDeliveryFence{OperationID: id, Attempt: op.Attempt, RiverJobID: *op.RiverJobID, ExecutionEpoch: epoch}
	}
	hydration, hydrationFence := claimLookup(releaseKey)
	recordingKey := "recording-lookup:" + recordingID
	card := json.RawMessage(fmt.Sprintf(`{"id":%q,"title":"Fallback Track","artist-credit":[],"releases":[]}`, recordingID))
	recordingGraph, err := service.NormalizeMusicBrainzRecordingLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: card}})
	if err != nil {
		t.Fatal(err)
	}
	if deadlineCase {
		key, raw := releaseKey, release
		if !expiry {
			saveCard(releaseKey, release, graph, &hydrationFence)
		}
		if !expiry && !unrelated {
			wake()
			hydration, hydrationFence = claimLookup(recordingKey)
			key, raw, graph = recordingKey, card, recordingGraph
		}
		// Shift the actual admissions, search receipts and current release version
		// together. Keep the active lookup lease and any later card on real time.
		advance := func(minutes int) {
			t.Helper()
			shift := fmt.Sprintf("%d minutes", minutes)
			if _, err := f.db.NewRaw(`UPDATE operation SET created_at=created_at-?::interval,
				started_at=CASE WHEN id=? AND NOT ? THEN started_at ELSE started_at-?::interval END
				WHERE id=? OR id IN (SELECT request_id FROM matching_provider_dependency WHERE parent_run_id=?);
				UPDATE matching_fallback_search_receipt SET accepted_at=accepted_at-?::interval WHERE run_id=?;
				UPDATE provider_source_entity_change c SET changed_at=c.changed_at-?::interval
				FROM provider_source_entity e WHERE e.provider_source_id=? AND e.entity_kind='release' AND e.provider_key=?
				AND (c.provider_source_id,c.entity_kind,c.provider_key,c.content_revision)=
					(e.provider_source_id,e.entity_kind,e.provider_key,e.content_revision)`,
				shift, hydration.ID, unrelated, shift, f.runID, f.runID, shift, f.runID,
				shift, f.sourceID, releaseID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
		}
		advance(2)
		var first int64
		var deadline time.Time
		if err := f.db.NewRaw(`SELECT parent.river_job_id,child.created_at+interval '10 minutes'
			FROM operation parent JOIN operation child ON child.id=? WHERE parent.id=? AND parent.stage='waiting_provider'`,
			hydration.ID, f.runID).Scan(ctx, &first, &deadline); err != nil {
			t.Fatal(err)
		}
		worker := jobs.NewMatchingEvaluationWorker(f.repository, &service.MatchingEvaluationService{}, operations).WithAcquisition(acquisition)
		deliver := func(jobID int64) time.Time {
			t.Helper()
			stamp := deliverydiagnostic.ExecutionStamp{JobID: jobID, Attempt: 1}
			if err := f.db.NewRaw(`UPDATE river_job SET state='running',attempt=1,attempted_at=now()
				WHERE id=? AND kind='matching_evaluation_v1' AND queue=? AND args->>'operation_id'=? RETURNING attempted_at`,
				jobID, persistence.MatchingLocalQueue, f.runID.String()).Scan(ctx, &stamp.AttemptedAt); err != nil {
				t.Fatal(err)
			}
			if err := worker.Work(deliverydiagnostic.WithExecutionStamp(ctx, stamp), &river.Job[service.MatchingEvaluationOperationArgs]{
				JobRow: &rivertype.JobRow{ID: jobID, Attempt: 1, Queue: persistence.MatchingLocalQueue, AttemptedAt: &stamp.AttemptedAt},
				Args:   service.MatchingEvaluationOperationArgs{OperationID: f.runID},
			}); err != nil {
				t.Fatal(err)
			}
			return stamp.AttemptedAt
		}
		// A provider settlement can take over the parked delivery. Only the
		// replacement registration may remain open, at the original cutoff.
		wantRequests := stage + 2 // Searches through this stage and one release.
		if !expiry && !unrelated {
			wantRequests++ // The direct recording lookup.
		}
		assertRequests := func() {
			t.Helper()
			var exact bool
			if err := f.db.NewRaw(`SELECT (SELECT count(*) FROM matching_provider_dependency WHERE parent_run_id=?)=?
				AND (SELECT count(*) FROM matching_fallback_request_registration WHERE run_id=?)=?
				AND (SELECT count(*) FROM operation WHERE provider_source_id=? AND kind LIKE 'provider_%')=?
				AND (SELECT count(*) FROM river_job WHERE kind='provider_fetch_v1')=?`,
				f.runID, wantRequests, f.runID, stage+1, f.sourceID, wantRequests, wantRequests).Scan(ctx, &exact); err != nil || !exact {
				t.Fatalf("expected only the %d admitted provider requests: %v", wantRequests, err)
			}
		}
		candidates := persistence.NewIncomingMatchCandidateRepository(f.db)
		inventory := persistence.NewSourceInventoryRepository(f.db)
		assertNoFallback := func() {
			t.Helper()
			if outage, err := candidates.CurrentMatchingMusicBrainzOutageFallback(ctx, f.admission.GroupID, 2); err != nil || outage != uuid.Nil {
				t.Fatalf("unexpected Local authorization: %s, %v", outage, err)
			}
			if pending, err := inventory.ReadPendingCurrentRequests(ctx); err != nil || len(pending) != 0 {
				t.Fatalf("unexpected reconciliation before retry: %+v, %v", pending, err)
			}
		}
		if unrelated || scenario == "late recording after failure" {
			// A separate writer fills the last gap after cutoff. The parent's
			// recording lookup was either never admitted or already failed.
			if !unrelated {
				stamp := deliverydiagnostic.ExecutionStamp{JobID: hydrationFence.RiverJobID, Attempt: 3}
				if err := f.db.NewRaw(`UPDATE river_job SET state='running',attempt=?,attempted_at=now()
					WHERE id=? RETURNING attempted_at`, stamp.Attempt, stamp.JobID).Scan(ctx, &stamp.AttemptedAt); err != nil {
					t.Fatal(err)
				}
				if err := operations.FailForProviderDelivery(deliverydiagnostic.WithExecutionStamp(ctx, stamp),
					hydration, hydrationFence.ExecutionEpoch, persistence.MusicBrainzUnavailableStage,
					"Provider is unavailable.", deliverydiagnostic.NewOutcome("provider_unavailable", 0)); err != nil {
					t.Fatal(err)
				}
				var failed bool
				if err := f.db.NewRaw(`SELECT terminal_outcome='failed' AND settled_at IS NOT NULL
					FROM matching_provider_dependency WHERE parent_run_id=? AND request_id=?`,
					f.runID, hydration.ID).Scan(ctx, &failed); err != nil || !failed {
					t.Fatalf("recording failure not settled: %t, %v", failed, err)
				}
			}
			saveCard(recordingKey, card, recordingGraph, nil)
			ready, err := f.repository.ReadCurrentFallbackReadiness(ctx, f.runID, service.RankCurrentFallbackReleases)
			if err != nil || !ready.Exhausted {
				t.Fatalf("expected complete snapshot: %+v, %v", ready, err)
			}
			at := deliver(first)
			assertMatchingTerminalDiagnostic(t, ctx, f.db, f.runID, first, at, "retry_window_expired")
			countScorers(0)
			assertRequests()
			assertNoFallback()
			return
		}
		accepted, err := f.repository.GetOperation(ctx, search.ID)
		if err != nil {
			t.Fatal(err)
		}
		settleSearch := func(ctx context.Context) error {
			return operations.SucceedForProviderDelivery(ctx, accepted, accepted.ProviderExecutionEpoch, "provider_response_saved")
		}
		park := func(jobID int64) int64 {
			t.Helper()
			race := scenario == "incomplete search" && jobID == first
			if race {
				// Stage zero ranks once per snapshot. Settle on a second connection
				// after observing the wake generation, before the run CAS.
				bounded, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				handled, claim, err := f.repository.ClaimCurrentFallbackWake(bounded, f.runID, currentFallbackRunningJob(t, f), 1)
				if err != nil || !handled || claim == nil {
					t.Fatalf("claim racing wake: %t %+v %v", handled, claim, err)
				}
				reads := 0
				changed, err := f.repository.FinishCurrentFallbackWake(bounded, client, f.runID, *claim,
					func(captures []persistence.IncomingGroupingCapture, releases []catalogdb.MatchingRelease) ([]string, error) {
						reads++
						if reads == 1 {
							if err := settleSearch(bounded); err != nil {
								return nil, err
							}
						}
						return service.RankCurrentFallbackReleases(captures, releases)
					})
				if err != nil || !changed || reads != 2 {
					t.Fatalf("wake generation recheck: changed=%t reads=%d err=%v", changed, reads, err)
				}
			} else {
				deliver(jobID)
			}
			var timer int64
			if err := f.db.NewRaw(`SELECT max(j.id) FROM matching_delivery d JOIN river_job j ON j.id=d.river_job_id
				JOIN matching_run r ON r.id=d.run_id JOIN operation op ON op.id=r.operation_id
				WHERE d.run_id=? AND d.operation_attempt=1 AND d.consumed_at IS NULL
					AND (NOT ? OR j.state='scheduled')
				HAVING count(*)=1 AND bool_and(r.state='waiting_provider' AND r.current_river_job_id=j.id
					AND op.river_job_id=j.id AND j.state='scheduled' AND j.scheduled_at=? AND j.id<>?
					AND 'fallback_current_wait'=ANY(j.tags))`,
				f.runID, race, deadline, jobID).Scan(ctx, &timer); err != nil {
				t.Fatalf("expected one timer at %v: %v", deadline, err)
			}
			countScorers(0)
			assertRequests()
			return timer
		}
		timer := park(first)
		if scenario != "incomplete search" {
			if err := settleSearch(ctx); err != nil {
				t.Fatal(err)
			}
		}
		var competing int64
		if err := f.db.NewRaw(`SELECT max(d.river_job_id) FROM matching_delivery d LEFT JOIN river_job j ON j.id=d.river_job_id
			WHERE d.run_id=? AND d.operation_attempt=1 AND d.consumed_at IS NULL AND d.river_job_id<>?
			HAVING count(*)=1 AND bool_and('fallback_current_wait'=ANY(j.tags))`, f.runID, timer).Scan(ctx, &competing); err != nil {
			t.Fatal(err)
		}
		timeout := park(competing)
		if timeout == timer {
			t.Fatal("competing wake did not replace the parked registration")
		}
		assertNoFallback()
		var at time.Time
		if expiry {
			// Advance the fixture by nine minutes without aging the delivery lease.
			advance(9)
			if _, err := f.db.NewRaw(`UPDATE river_job SET scheduled_at=scheduled_at-interval '9 minutes' WHERE id=?`,
				timeout).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			at = deliver(timeout)
			assertMatchingTerminalDiagnostic(t, ctx, f.db, f.runID, timeout, at, "retry_window_expired")
			assertNoFallback()
			assertRequests()
		}
		var running bool
		if err := f.db.NewRaw(`SELECT child.state='running' AND child.attempt=? AND child.river_job_id=?
			AND child.provider_execution_epoch=? AND child.provider_delivery_claimed_at IS NOT NULL
			AND dep.terminal_outcome IS NULL AND dep.settled_at IS NULL
			FROM matching_provider_dependency dep JOIN operation child ON child.id=dep.request_id
			WHERE dep.parent_run_id=? AND dep.request_id=?`, hydrationFence.Attempt, hydrationFence.RiverJobID,
			hydrationFence.ExecutionEpoch, f.runID, hydration.ID).Scan(ctx, &running); err != nil || !running {
			t.Fatalf("%s still pending before settlement: %t, %v", key, running, err)
		}
		saveCard(key, raw, graph, &hydrationFence)
		var previous int64
		if err := f.db.NewRaw(`SELECT max(id) FROM matching_delivery WHERE run_id=? AND operation_attempt=1
			HAVING bool_and((consumed_at IS NULL)=(NOT ? AND river_job_id=?))`, f.runID, expiry, timeout).Scan(ctx, &previous); err != nil {
			t.Fatalf("unexpected open wake before settlement: %v", err)
		}
		if err := operations.SucceedForProviderDelivery(ctx, hydration, hydrationFence.ExecutionEpoch, "provider_response_saved"); err != nil {
			t.Fatal(err)
		}
		var late int64
		if err := f.db.NewRaw(`SELECT max(d.river_job_id) FROM matching_delivery d
			JOIN matching_provider_dependency dep ON dep.parent_run_id=d.run_id AND dep.request_id=?
			WHERE d.run_id=? AND d.operation_attempt=1 AND d.id>? AND dep.terminal_outcome='succeeded'
			HAVING count(*)=1 AND bool_and(d.consumed_at IS NULL AND d.claimed_execution_epoch IS NULL)`,
			hydration.ID, f.runID, previous).Scan(ctx, &late); err != nil {
			t.Fatalf("%s settlement wake: %v", key, err)
		}
		lateAt := deliver(late)
		assertRequests()
		if scenario == "incomplete search" {
			assertMatchingTerminalDiagnostic(t, ctx, f.db, f.runID, late, lateAt, "retry_window_expired")
			countScorers(0)
			assertNoFallback()
			return
		}
		if !expiry {
			countScorers(1)
			switch scenario {
			case "manual decision":
				_, err = f.db.NewRaw(`INSERT INTO incoming_group_matching_authority(group_id,mode,revision) VALUES (?,'manual',1)`,
					f.admission.GroupID).Exec(ctx)
			case "new generation", "startup superseded":
				err = f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
					return persistence.RequestIncomingMatchingReconciliationWith(ctx, tx, []uuid.UUID{f.admission.GroupID})
				})
			}
			if err != nil {
				t.Fatal(err)
			}
			deliver(timeout) // The displaced timer cannot take over scoring.
			job := currentFallbackRunningJob(t, f)
			score(job)
			done := readQuiescedMatchingGraph(t, f)
			if done.OperationState != "succeeded" || done.RunState != "succeeded" {
				t.Fatalf("terminal calculation: %+v", done)
			}
			score(job)
			countScorers(1)
			assertRequests()
			if replay := readQuiescedMatchingGraph(t, f); replay.ExecutionEpoch != done.ExecutionEpoch ||
				replay.Evaluations != done.Evaluations || replay.ApplyRequests != done.ApplyRequests {
				t.Fatalf("replayed scoring delivery changed result: before=%+v after=%+v", done, replay)
			}
			if scenario != "last recording" {
				if done.Evaluations != 0 || done.ApplyRequests != 0 || done.OperationStage != "stale" {
					t.Fatalf("superseded calculation published: %+v", done)
				}
				if scenario == "startup superseded" {
					var pending bool
					if err := f.db.NewRaw(`SELECT t.reconciliation_generation IS NULL AND g.requested_generation=1
						AND g.reconciled_generation=0 FROM matching_run_target t
						JOIN incoming_matching_generation g ON g.group_id=t.group_id WHERE t.run_id=?`,
						f.runID).Scan(ctx, &pending); err != nil || !pending {
						t.Fatalf("startup run must leave the first request pending: %t, %v", pending, err)
					}
				}
				return
			}
			var complete bool
			if err := f.db.NewRaw(`SELECT current_fallback_input->>'completion'='exhausted'
				AND jsonb_array_length(current_fallback_input->'scored_stages')=?
				AND EXISTS (SELECT 1 FROM matching_provider_dependency WHERE parent_run_id=? AND request_id=?
					AND current_calculation_recording_used)
				FROM incoming_match_evaluation WHERE target_run_id=?`, len(plan.Stages), f.runID, hydration.ID, f.runID).
				Scan(ctx, &complete); err != nil || !complete || done.Evaluations != 1 || done.ApplyRequests > 1 {
				t.Fatalf("expected one complete evaluation using the final recording: %+v, %v", done, err)
			}
			return
		}
		var untouched bool
		if err := f.db.NewRaw(`SELECT claimed_execution_epoch IS NULL AND claimed_attempted_at IS NULL AND consumed_at IS NULL
			FROM matching_delivery WHERE run_id=? AND operation_attempt=1 AND river_job_id=?`,
			f.runID, late).Scan(ctx, &untouched); err != nil || !untouched {
			t.Fatalf("late wake %d untouched: %t, %v", late, untouched, err)
		}
		assertMatchingTerminalDiagnostic(t, ctx, f.db, f.runID, timeout, at, "retry_window_expired")
		countScorers(0)
		assertNoFallback()
		retry, err := f.repository.RetryMatchingEvaluationOperationAndEnqueue(ctx, f.runID, client,
			persistence.MatchingEvaluationWakeArgs{OperationID: f.runID}, nil)
		if err != nil || retry == nil || retry.Attempt != 2 || retry.RiverJobID == nil {
			t.Fatalf("explicit fallback retry: %+v, %v", retry, err)
		}
		deliver(*retry.RiverJobID)
		assertRequests()
		pending, err := inventory.ReadPendingCurrentRequests(ctx)
		if err != nil || len(pending) != 1 || pending[0].GroupID != f.admission.GroupID ||
			pending[0].RequestedGeneration != 2 || pending[0].ReconciledGeneration != 1 || pending[0].LocalOnly || pending[0].ResumeLocal {
			t.Fatalf("expected fresh reconciliation after retry: %+v, %v", pending, err)
		}
		return
	}
	saveCard(releaseKey, release, graph, &hydrationFence)
	if receipt, direct, err := cache.ReplayAutomaticFallbackSearchReceipt(ctx, hydrationFence); err != nil || receipt != nil || direct {
		t.Fatalf("release hydration is not a fallback retrieval stage: receipt=%+v direct=%t err=%v", receipt, direct, err)
	}
	if browse {
		// Exercise the persisted queue handoff and the real browse journal.
		// Only the HTTP transport and River scheduling are controlled here.
		probe := strings.HasPrefix(scenario, "browse probe ")
		partial := scenario == "browse partial"
		pages := scenario == "browse page redelivery"
		refused := scenario == "browse unauthorized"
		title := "Second"
		if partial {
			title = "" // Invalid item, but the first recording is still usable.
		}
		calls, probes := 0, 0
		fetch := fallbackFetch(f, client, func(req *http.Request) (*http.Response, error) {
			if probe && req.URL.Path == "/ws/2/recording/"+recordingID {
				probes++
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(card)))}, nil
			}
			calls++
			want := url.Values{
				"release": {releaseID}, "limit": {"100"}, "offset": {"0"},
				"inc": {"artist-credits isrcs genres work-level-rels work-rels artist-rels"},
			}
			if pages && calls == 2 {
				want.Set("offset", "1")
			}
			if req.Method != http.MethodGet || req.URL.Path != "/ws/2/recording" || req.URL.Query().Encode() != want.Encode() {
				return nil, errors.New("unexpected fallback recording request")
			}
			if probe {
				return nil, syscall.ECONNRESET
			}
			if refused {
				return &http.Response{StatusCode: http.StatusUnauthorized, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("private"))}, nil
			}
			body := fmt.Sprintf(`{"recording-count":2,"recording-offset":0,"recordings":[
				{"id":%q,"title":"Fallback Track","length":null,"artist-credit":[],"genres":[],"isrcs":[],"relations":[]},
				{"id":%q,"title":%q,"length":null,"artist-credit":[],"genres":[],"isrcs":[],"relations":[]}]}`, recordingID, secondID, title)
			if pages {
				id := recordingID
				if calls == 2 {
					id = secondID
				}
				body = fmt.Sprintf(`{"recording-count":2,"recording-offset":%d,"recordings":[
					{"id":%q,"title":"Track","length":null,"artist-credit":[],"genres":[],"isrcs":[],"relations":[]}]}`, calls-1, id)
			}
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		worker := jobs.NewMatchingEvaluationWorker(f.repository, &service.MatchingEvaluationService{}, operations).
			WithAcquisition(service.NewMatchingAcquisitionService(f.repository, fetch, client))
		deliver := func(jobID int64, queue string, budget time.Duration) error {
			t.Helper()
			if _, err := f.db.ExecContext(ctx, `UPDATE river_job SET state='running',attempt=1,attempted_at=clock_timestamp() WHERE id=?`, jobID); err != nil {
				t.Fatal(err)
			}
			row, err := client.JobGet(ctx, jobID)
			if err != nil || row.Queue != queue || row.Kind != "matching_evaluation_v1" {
				t.Fatalf("expected %s wake, got %+v: %v", queue, row, err)
			}
			job := &river.Job[service.MatchingEvaluationOperationArgs]{JobRow: row, Args: service.MatchingEvaluationOperationArgs{OperationID: f.runID}}
			if got := worker.Timeout(job); got != budget {
				t.Fatalf("wake budget %v, want %v", got, budget)
			}
			delivery, err := jobs.WithMusicBrainzDelivery(ctx, f.db, client, row)
			if err != nil {
				t.Fatal(err)
			}
			return worker.Work(delivery, job)
		}
		before, err := f.repository.GetOperation(ctx, f.runID)
		if err != nil || before.StartedAt == nil || before.RiverJobID == nil {
			t.Fatalf("missing active fallback: %v", err)
		}
		if err := deliver(*before.RiverJobID, persistence.MatchingLocalQueue, 3*time.Minute); err != nil {
			t.Fatal(err)
		}
		countScorers(0)
		saveSecond := func(delivery *persistence.ProviderDeliveryFence) {
			t.Helper()
			second := json.RawMessage(fmt.Sprintf(`{"id":%q,"title":"Second","artist-credit":[],"releases":[]}`, secondID))
			secondGraph, err := service.NormalizeMusicBrainzRecordingLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: second}})
			if err != nil {
				t.Fatal(err)
			}
			saveCard("recording-lookup:"+secondID, second, secondGraph, delivery)
		}
		checkDirect := func(want int) {
			var direct int
			t.Helper()
			if err := f.db.NewRaw(`SELECT count(*) FROM matching_provider_dependency WHERE parent_run_id=? AND starts_with(cache_key,'recording-lookup:')`,
				f.runID).Scan(ctx, &direct); err != nil || direct != want {
				t.Fatalf("direct recording lookups %d, want %d: %v", direct, want, err)
			}
		}
		checkDirect(0)
		jobID := currentFallbackRunningJob(t, f)
		deliverExtra := func() error {
			t.Helper()
			var extra int64
			if err := f.db.NewRaw(`SELECT d.river_job_id FROM matching_delivery d JOIN operation o ON o.id=d.run_id
				WHERE d.run_id=? AND d.consumed_at IS NULL AND d.river_job_id<>o.river_job_id`, f.runID).Scan(ctx, &extra); err != nil {
				t.Fatal(err)
			}
			return deliver(extra, persistence.MatchingLocalQueue, 3*time.Minute)
		}
		var probeJob int64
		work := func() error { return deliver(jobID, persistence.MusicBrainzFetchQueue, 30*time.Minute) }
		continuation := func() {
			t.Helper()
			if err := f.db.NewRaw(`SELECT j.id FROM river_job old JOIN river_job j ON j.id=(old.metadata->>'mb_successor')::bigint
				JOIN provider_musicbrainz_delivery d ON d.job_id=j.id AND d.state='pending' AND d.attempts=0 AND d.reason='continuation'
				WHERE old.id=? AND old.state='completed' AND j.scheduled_at<=clock_timestamp() AND d.scheduled_at<=clock_timestamp()`,
				jobID).Scan(ctx, &jobID); err != nil {
				t.Fatal(err)
			}
		}
		if pages {
			// Lose the handoff after page zero is durable. The same River
			// ID must replay and hand off without sending page one itself.
			if _, err := f.db.ExecContext(ctx, `ALTER TABLE provider_musicbrainz_delivery
				ADD CONSTRAINT reject_page CHECK (reason <> 'continuation') NOT VALID`); err != nil {
				t.Fatal(err)
			}
			var failure *pgconn.PgError
			if err := work(); !errors.As(err, &failure) || failure.Code != "23514" || failure.ConstraintName != "reject_page" || calls != 1 {
				t.Fatalf("page continuation rollback: calls=%d err=%v", calls, err)
			}
			if _, err := f.db.ExecContext(ctx, `ALTER TABLE provider_musicbrainz_delivery DROP CONSTRAINT reject_page`); err != nil {
				t.Fatal(err)
			}
			if err := work(); !errors.Is(err, musicbrainz.ErrDeliveryDeferred) || calls != 1 {
				t.Fatalf("redelivery must only hand off: calls=%d err=%v", calls, err)
			}
			continuation()
		}
		if probe {
			for send := 1; send <= 3; send++ {
				if err := work(); !errors.Is(err, musicbrainz.ErrDeliveryDeferred) || calls != send || probes != 0 {
					t.Fatalf("browse send %d: calls=%d probes=%d err=%v", send, calls, probes, err)
				}
				if send < 3 {
					jobID = dueFallbackRetry(t, f, jobID, send)
				} else {
					continuation()
				}
			}
			if _, err := f.db.ExecContext(ctx, `ALTER TABLE matching_delivery ADD CONSTRAINT reject_probe CHECK (NOT recording_probe_accepted) NOT VALID`); err != nil {
				t.Fatal(err)
			}
			rejectAcceptance := func() {
				t.Helper()
				var failure *pgconn.PgError
				if err := work(); !errors.As(err, &failure) || failure.Code != "23514" || failure.ConstraintName != "reject_probe" || probes != 1 || calls != 3 {
					t.Fatalf("expected rollback of probe acceptance: probes=%d calls=%d err=%v", probes, calls, err)
				}
			}
			rejectAcceptance()
			// A separate writer fills the other card. With just one gap the
			// economic plan is empty, but the original probe still needs replay.
			saveSecond(nil)
			if scenario == "browse probe superseded" {
				if _, err := cache.BeginRefresh(ctx, f.sourceID, recordingKey, f.identity); err != nil {
					t.Fatal(err)
				}
				if err := work(); !errors.Is(err, persistence.ErrMatchingCanonicalDependenciesStale) || probes != 1 || calls != 3 {
					t.Fatalf("reservation alone must not settle probe: probes=%d calls=%d err=%v", probes, calls, err)
				}
				newer := json.RawMessage(strings.Replace(string(card), "Fallback Track", "Independent", 1))
				newGraph, err := service.NormalizeMusicBrainzRecordingLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: newer}})
				if err != nil {
					t.Fatal(err)
				}
				saveCard(recordingKey, newer, newGraph, nil)
				from := uuid.NewString()
				ticket, err := cache.BeginRefresh(ctx, f.sourceID, "recording-lookup:"+from, f.identity)
				if err != nil {
					t.Fatal(err)
				}
				issue := persistence.MusicBrainzLookupIssue{Status: persistence.MusicBrainzLookupReplacementPending, ReplacementMBID: recordingID, ObservedAt: time.Now().UTC()}
				if err := cache.RecordMusicBrainzLookupIssue(ctx, ticket, nil, issue); err != nil {
					t.Fatal(err)
				}
				if err := work(); !errors.Is(err, persistence.ErrMatchingCanonicalDependenciesStale) || probes != 1 || calls != 3 {
					t.Fatalf("incoming redirect must block probe: probes=%d calls=%d err=%v", probes, calls, err)
				}
				if _, err := f.db.ExecContext(ctx, `DELETE FROM musicbrainz_lookup_issue
					WHERE provider_source_id=? AND entity_kind='recording' AND mbid=?::uuid`, f.sourceID, from); err != nil {
					t.Fatal(err)
				}
			}
			rejectAcceptance()
			checkDirect(0)
			if _, err := f.db.ExecContext(ctx, `ALTER TABLE matching_delivery DROP CONSTRAINT reject_probe`); err != nil {
				t.Fatal(err)
			}
			probeJob = jobID
			if scenario != "browse probe replay" {
				// Only the job disappears. The accepted HTTP response and the
				// probe registration must survive both recovery entry points.
				if _, err := f.db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, probeJob); err != nil {
					t.Fatal(err)
				}
				if scenario == "browse probe restart" {
					if err := f.repository.RecoverMatchingRuntime(ctx, client); err != nil {
						t.Fatal(err)
					}
				} else if err := f.repository.RecoverMatchingRuntimeForTerminalJob(ctx, client, probeJob); err != nil {
					t.Fatal(err)
				}
				parked, err := f.repository.GetOperation(ctx, f.runID)
				if err != nil || parked == nil || parked.RiverJobID == nil {
					t.Fatalf("missing replacement timer: %v", err)
				}
				timer := *parked.RiverJobID
				if scenario == "browse probe superseded" {
					// A late settlement can beat the timer even when both
					// recordings are already present.
					accepted, err := f.repository.GetOperation(ctx, search.ID)
					if err != nil || accepted == nil {
						t.Fatalf("missing accepted search: %v", err)
					}
					if err := operations.SucceedForProviderDelivery(ctx, accepted, accepted.ProviderExecutionEpoch, "provider_response_saved"); err != nil {
						t.Fatal(err)
					}
					if err := deliverExtra(); err != nil {
						t.Fatal(err)
					}
				} else if err := deliver(timer, persistence.MatchingLocalQueue, 3*time.Minute); err != nil {
					t.Fatal(err)
				}
				jobID = currentFallbackRunningJob(t, f)
				if timer == probeJob || jobID == timer || jobID == probeJob || calls != 3 || probes != 1 {
					t.Fatalf("lost probe handoff: original=%d timer=%d replay=%d browse=%d probes=%d", probeJob, timer, jobID, calls, probes)
				}
				checkDirect(0)
			}
		}
		if err := work(); err != nil {
			t.Fatal(err)
		}
		if refused {
			row, err := client.JobGet(ctx, jobID)
			if err != nil || row.AttemptedAt == nil || calls != 1 || probes != 0 {
				t.Fatalf("unexpected refused delivery: calls=%d probes=%d err=%v", calls, probes, err)
			}
			assertMatchingTerminalDiagnostic(t, ctx, f.db, f.runID, jobID, *row.AttemptedAt, "http_status")
			var exact bool
			if err := f.db.NewRaw(`SELECT d.facts->>'delivery_http_status'='401' AND o.safe_error='MusicBrainz returned HTTP 401.'
				FROM operation_delivery_diagnostic d JOIN operation o ON o.id=d.operation_id
				WHERE d.operation_id=? AND d.river_job_id=?`, f.runID, jobID).Scan(ctx, &exact); err != nil || !exact {
				t.Fatalf("lost refusal: exact=%t err=%v", exact, err)
			}
			checkDirect(0)
			countScorers(0)
			return
		}
		if scenario == "browse probe superseded" {
			var kept bool
			if err := f.db.NewRaw(`SELECT e.name='Independent' AND c.payload=e.raw_source
				FROM provider_source_entity e JOIN provider_response_cache c ON c.provider_source_id=e.provider_source_id
				WHERE e.provider_source_id=? AND e.entity_kind='recording' AND e.provider_key=? AND c.cache_key=?`,
				f.sourceID, recordingID, recordingKey).Scan(ctx, &kept); err != nil || !kept {
				t.Fatalf("independent recording displaced: kept=%t err=%v", kept, err)
			}
		}
		if probe {
			var accepted bool
			if err := f.db.NewRaw(`SELECT recording_probe_accepted AND recording_probe_mbid=? AND consumed_at IS NOT NULL
				FROM matching_delivery WHERE run_id=? AND river_job_id=?`, recordingID, f.runID, probeJob).Scan(ctx, &accepted); err != nil || !accepted || probes != 1 || calls != 3 {
				t.Fatalf("probe replay accepted=%t probes=%d browse=%d err=%v", accepted, probes, calls, err)
			}
		}
		if partial {
			checkDirect(1)
			child, fence := claimLookup("recording-lookup:" + secondID)
			saveSecond(&fence)
			if err := operations.SucceedForProviderDelivery(ctx, child, fence.ExecutionEpoch, "provider_response_saved"); err != nil {
				t.Fatal(err)
			}
			if err := deliverExtra(); err != nil {
				t.Fatal(err)
			}
		} else {
			checkDirect(0)
		}
		var advanced bool
		if err := f.db.NewRaw(`SELECT EXISTS (SELECT 1 FROM operation o JOIN matching_delivery d ON d.run_id=o.id AND d.river_job_id=o.river_job_id
			JOIN river_job j ON j.id=d.river_job_id WHERE o.id=? AND o.started_at=? AND o.attempt=? AND d.consumed_at IS NULL
			AND o.state='queued' AND o.stage='waiting_provider' AND j.state IN ('available','scheduled')
			AND j.queue=? AND j.kind='matching_evaluation_v1' AND EXISTS (SELECT 1 FROM matching_fallback_request_registration
				WHERE run_id=o.id AND role='search' AND stage_index=1))`, f.runID, *before.StartedAt, before.Attempt, persistence.MatchingLocalQueue).
			Scan(ctx, &advanced); err != nil || !advanced || (!probe && !pages && calls != 1) || (pages && calls != 2) {
			t.Fatalf("fallback advanced=%t browse calls=%d: %v", advanced, calls, err)
		}
		if receipt, err := f.repository.GetMatchingFallbackSearchReceipt(ctx, f.runID, search.ID); err != nil || receipt == nil || receipt.StageIndex != 0 {
			t.Fatalf("lost initial search receipt: %v", err)
		}
		countScorers(0)
		return
	}
	if postScore {
		saveCard(recordingKey, card, recordingGraph, nil)
		wake()
		for index := 1; index < len(plan.Stages); index++ {
			acceptFallbackFixtureSearch(t, f, cache, index, "", "")
			wake()
		}
		countScorers(1)
		observer := &fallbackScoreObserver{SetupManagerRepository: f.repository, t: t, fixture: f, client: client, analysis: scenario == "post-score recovery", sibling: scenario == "post-score sibling"}
		acquisition = service.NewMatchingAcquisitionService(observer, observer, client)
		scorer = jobs.NewCurrentFallbackCalculationWorker(acquisition, observer, operations)
		observer.run(scenario, search.ID, releaseID, recordingID, wake, score)
		return
	}
	if settlementRace {
		// Admit the two direct lookups using the actual missing-input witness.
		// The separate browse planner is not part of this writer-order test.
		_, claim, err := f.repository.ClaimCurrentFallbackWake(ctx, f.runID, currentFallbackRunningJob(t, f), 1)
		if err != nil || claim == nil {
			t.Fatalf("claim recording admission: %v", err)
		}
		input, err := f.repository.ReadCurrentFallbackReadiness(ctx, f.runID, service.RankCurrentFallbackReleases)
		var missing persistence.CurrentFallbackInputMissing
		if !errors.As(err, &missing) || len(missing.Recordings) != 2 {
			t.Fatalf("expected two missing recordings: %v", err)
		}
		lookups, err := mbcatalog.PrepareHydration(ctx, provider, nil, missing.Recordings)
		if err != nil {
			t.Fatal(err)
		}
		var children []persistence.MatchingProviderRequest
		for _, op := range lookups {
			children = append(children, persistence.MatchingProviderRequest{Operation: op, Args: service.ProviderFetchOperationArgs{OperationID: op.ID}})
		}
		if changed, err := f.repository.WaitForCurrentFallbackInputs(ctx, client, f.runID, *claim, input, missing, children); err != nil || !changed {
			t.Fatalf("admit recording lookups: changed=%t err=%v", changed, err)
		}
		saveCard(recordingKey, card, recordingGraph, nil)
		second := json.RawMessage(fmt.Sprintf(`{"id":%q,"title":"Second","artist-credit":[],"releases":[]}`, secondID))
		secondGraph, err := service.NormalizeMusicBrainzRecordingLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: second}})
		if err != nil {
			t.Fatal(err)
		}
		saveCard("recording-lookup:"+secondID, second, secondGraph, nil)
		countScorers(0)
		raceFallbackRecordingSettlements(t, f, client, provider, lookups)
		countScorers(0)
		return
	}
	if scenario == "recording outage" {
		wake() // Admit D through the current stage's recording manifest.
		failCurrentFallbackRecording(t, f, operations, client, recordingID)
		wake()
		countScorers(0)
		groupID := f.admission.GroupID
		pending, err := persistence.NewSourceInventoryRepository(f.db).ReadPendingCurrentRequests(ctx)
		if err != nil || len(pending) != 1 || pending[0].GroupID != groupID ||
			pending[0].ReconciledGeneration != 1 || pending[0].RequestedGeneration != 2 {
			t.Fatalf("expected one request after ACK 1: %+v, %v", pending, err)
		}
		candidates := persistence.NewIncomingMatchCandidateRepository(f.db)
		outage, err := candidates.CurrentMatchingMusicBrainzOutageFallback(ctx, groupID, 2)
		if err != nil || outage != f.runID {
			t.Fatalf("required recording outage owner=%s, want %s: %v", outage, f.runID, err)
		}
		// At exhaustion the last cursor can require a new lookup for stage zero.
		if _, err := f.db.ExecContext(ctx, `UPDATE matching_acquisition_phase p SET input=jsonb_set(p.input,'{stage_index}',to_jsonb(?::int))
			FROM matching_acquisition a WHERE a.run_id=? AND p.run_id=a.run_id AND p.revision=a.revision`, len(plan.Stages)-1, f.runID); err != nil {
			t.Fatal(err)
		}
		if outage, err := candidates.CurrentMatchingMusicBrainzOutageFallback(ctx, groupID, 2); err != nil || outage != f.runID {
			t.Fatalf("earlier recording stage at final cursor: owner=%s, err=%v", outage, err)
		}
		// Keep the real River claim intact. Only the wire count proves exhaustion.
		var id uuid.UUID
		if err := f.db.NewRaw(`UPDATE operation_delivery_diagnostic diag SET musicbrainz_attempts=2
			FROM operation child JOIN matching_provider_dependency d ON d.request_id=child.id
			WHERE d.parent_run_id=? AND d.terminal_outcome='failed' AND child.kind='provider_recording_lookup'
			AND child.state='failed' AND child.stage=? AND diag.operation_id=child.id
			AND diag.operation_attempt=child.attempt AND diag.provider_execution_epoch=child.provider_execution_epoch
			AND diag.river_job_id=child.river_job_id AND diag.river_attempt=1 AND diag.musicbrainz_attempts=3
			AND diag.facts->>'delivery_http_status'='503' AND diag.business_failed AND diag.terminal_failure
			RETURNING child.id`, f.runID, persistence.MusicBrainzUnavailableStage).Scan(ctx, &id); err != nil {
			t.Fatalf("missing confirmed third send: %v", err)
		}
		if outage, err := candidates.CurrentMatchingMusicBrainzOutageFallback(ctx, groupID, 2); err != nil || outage != uuid.Nil {
			t.Fatalf("second send of %s authorized fallback: %s, %v", id, outage, err)
		}
		if _, err := f.db.ExecContext(ctx, `UPDATE operation_delivery_diagnostic SET musicbrainz_attempts=3,
			facts=jsonb_set(facts,'{delivery_reason}','"http_deadline"') WHERE operation_id=?`, id); err != nil {
			t.Fatal(err)
		}
		if outage, err := candidates.CurrentMatchingMusicBrainzOutageFallback(ctx, groupID, 2); err != nil || outage != uuid.Nil {
			t.Fatalf("local HTTP timeout authorized fallback: %s, %v", outage, err)
		}
		if _, err := f.db.ExecContext(ctx, `UPDATE operation_delivery_diagnostic
			SET facts=facts || '{"delivery_reason":"http_status","delivery_http_status":429}'::jsonb WHERE operation_id=?`, id); err != nil {
			t.Fatal(err)
		}
		if outage, err := candidates.CurrentMatchingMusicBrainzOutageFallback(ctx, groupID, 2); err != nil || outage != uuid.Nil {
			t.Fatalf("rate limit authorized fallback: %s, %v", outage, err)
		}
		return
	}
	// Lose the last registration write after the missing recording has
	// already provisionally acquired its operation, dependency and job.
	{
		job := currentFallbackRunningJob(t, f)
		handled, claim, err := f.repository.ClaimCurrentFallbackWake(ctx, f.runID, job, 1)
		if err != nil || !handled || claim == nil {
			t.Fatalf("claim recording admission: %t %+v %v", handled, claim, err)
		}
		observed, err := f.repository.ReadCurrentFallbackReadiness(ctx, f.runID, service.RankCurrentFallbackReleases)
		var missing persistence.CurrentFallbackInputMissing
		if !errors.As(err, &missing) || len(missing.Recordings) != 1 {
			t.Fatalf("read recording admission: %+v %v", missing, err)
		}
		request, err := provider.PrepareOperation(ctx, "recording_lookup", recordingID, 0, 0, false)
		if err != nil {
			t.Fatal(err)
		}
		children := []persistence.MatchingProviderRequest{{Operation: request, Args: service.ProviderFetchOperationArgs{OperationID: request.ID}}}
		if _, err := f.db.ExecContext(ctx, `CREATE FUNCTION refuse_registration_consumption() RETURNS trigger
			LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END $$`); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.ExecContext(ctx, `CREATE TRIGGER refuse_registration_consumption BEFORE UPDATE OF consumed_at
			ON matching_delivery FOR EACH ROW EXECUTE FUNCTION refuse_registration_consumption()`); err != nil {
			t.Fatal(err)
		}
		if changed, err := f.repository.WaitForCurrentFallbackInputs(ctx, client, f.runID, *claim, observed, missing, children); changed || err != nil {
			t.Fatalf("lost consumption: changed=%t err=%v", changed, err)
		}
		var clean bool
		if err := f.db.NewRaw(`SELECT NOT EXISTS(SELECT 1 FROM operation WHERE id=?)
			AND NOT EXISTS(SELECT 1 FROM matching_provider_dependency WHERE request_id=?)
			AND NOT EXISTS(SELECT 1 FROM river_job WHERE args->>'operation_id'=?)
			AND EXISTS(SELECT 1 FROM matching_delivery WHERE river_job_id=? AND consumed_at IS NULL)
			AND EXISTS(SELECT 1 FROM matching_acquisition WHERE run_id=? AND revision=?)`,
			request.ID, request.ID, request.ID.String(), job, f.runID, claim.Revision).Scan(ctx, &clean); err != nil || !clean {
			t.Fatalf("lost registration retained provisional admission: clean=%t err=%v", clean, err)
		}
		if _, err := f.db.ExecContext(ctx, `DROP TRIGGER refuse_registration_consumption ON matching_delivery`); err != nil {
			t.Fatal(err)
		}
		request, err = provider.PrepareOperation(ctx, "recording_lookup", recordingID, 0, 0, false)
		if err != nil {
			t.Fatal(err)
		}
		children[0] = persistence.MatchingProviderRequest{Operation: request, Args: service.ProviderFetchOperationArgs{OperationID: request.ID}}
		if changed, err := f.repository.WaitForCurrentFallbackInputs(ctx, client, f.runID, *claim, observed, missing, children); !changed || err != nil {
			t.Fatalf("retry recording admission: changed=%t err=%v", changed, err)
		}
	}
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
	saveCard(recordingKey, card, recordingGraph, nil)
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
	for index := range plan.Stages {
		if index > 0 {
			acceptFallbackFixtureSearch(t, f, cache, index, "", "")
		}
		wake()
		if index+1 < len(plan.Stages) {
			countScorers(0)
			var advanced bool
			if err := f.db.NewRaw(`SELECT NOT EXISTS(SELECT FROM incoming_match_evaluation WHERE target_run_id=?)
				AND EXISTS(SELECT FROM matching_provider_dependency WHERE parent_run_id=? AND cache_key=?
					AND current_calculation_recording_used)`, f.runID, f.runID, recordingKey).Scan(ctx, &advanced); err != nil || !advanced {
				t.Fatalf("stage %d must record use without publishing: %v", index, err)
			}
		}
	}
	countScorers(1)
	score(currentFallbackRunningJob(t, f))
	var completed struct {
		Completion string
		Searches   int
		Scored     int
		Selected   *int
		AppliedUse int `bun:"recording_use"`
	}
	if err := f.db.NewRaw(`SELECT evaluation.current_fallback_input->>'completion' AS completion,
		jsonb_array_length(evaluation.current_fallback_input->'scored_stages') AS scored,
		(evaluation.current_fallback_input->>'selected_stage_index')::int AS selected,
		(SELECT count(*) FROM matching_fallback_request_registration WHERE run_id=? AND role='search') AS searches,
		(SELECT count(*) FROM matching_provider_dependency WHERE parent_run_id=? AND current_calculation_recording_used
			AND terminal_outcome='failed' AND parent_failure_at IS NULL) AS recording_use
		FROM incoming_match_evaluation evaluation WHERE evaluation.target_run_id=?`, f.runID, f.runID, f.runID).Scan(ctx, &completed); err != nil {
		t.Fatal(err)
	}
	if completed.Completion != "exhausted" || completed.Searches != len(plan.Stages) ||
		completed.Scored != len(plan.Stages) || completed.Selected == nil || *completed.Selected != 0 || completed.AppliedUse != 1 {
		t.Fatalf("full edition did not finish all queries with first-stage provenance and recording proof: %+v", completed)
	}
}

// The first worker has finished its layout when an unrelated folder commits
// inventory or a SHA. Only the real publisher and dispatcher decide what survives that race.
type fallbackScoreObserver struct {
	*persistence.SetupManagerRepository
	t                  *testing.T
	fixture            fallbackSQLRun
	client             *river.Client[*sql.Tx]
	analysis           bool
	sibling            bool
	key                string
	job                int64
	start              persistence.CurrentFallbackCalculationStart
	reserved, scored   int
	resumed, published int
	onReserved         func()
}

func (o *fallbackScoreObserver) PrepareOperation(context.Context, string, string, int, int, bool) (*persistence.Operation, error) {
	return nil, errors.New("unexpected provider request after exhausted fallback")
}

func (o *fallbackScoreObserver) ReleaseAutomaticScore(context.Context, uuid.UUID, int64) error {
	return errors.New("released the fallback reservation outside settlement")
}

func (o *fallbackScoreObserver) ReserveAutomaticScore(ctx context.Context, group uuid.UUID, key string, job int64) error {
	if group != o.fixture.admission.GroupID || key == "" || key == o.key || job == o.job || o.reserved != o.scored {
		o.t.Fatal("duplicate or misdirected fallback reservation")
	}
	if err := o.SetupManagerRepository.ReserveAutomaticScore(ctx, group, key, job); err != nil {
		return err
	}
	o.key, o.job = key, job
	o.reserved++
	if o.onReserved != nil {
		o.onReserved()
	}
	return nil
}

func (o *fallbackScoreObserver) ReconsiderCurrentFallbackDelivery(ctx context.Context, client persistence.RiverInserter,
	runID uuid.UUID, delivery persistence.CurrentFallbackCalculationDelivery, order int64, cause error,
) (bool, error) {
	if delivery.JobID == o.job {
		want := persistence.ErrMatchingTargetNeedsRefresh
		if o.onReserved != nil {
			want = persistence.ErrIncomingMatchConflict
		}
		if delivery.Scored == nil || delivery.Scored.Key != o.key || order != o.start.Order || !errors.Is(cause, want) {
			o.t.Fatal("lost the scored fallback decision before parking")
		}
	} else if delivery.Scored != nil {
		o.t.Fatal("a later delivery claimed a new score without reserving it")
	}
	return o.SetupManagerRepository.ReconsiderCurrentFallbackDelivery(ctx, client, runID, delivery, order, cause)
}

func (o *fallbackScoreObserver) PublishCurrentFallbackCalculationForDelivery(ctx context.Context, runID uuid.UUID,
	delivery persistence.CurrentFallbackCalculationDelivery, start persistence.CurrentFallbackCalculationStart,
	result persistence.CurrentFallbackCalculationResult,
) (bool, error) {
	if result.Scored != nil {
		if start.Pending != nil || start.Order <= o.start.Order || result.Scored.Key != o.key || delivery.JobID != o.job ||
			o.reserved != o.scored+1 || result.Scored.Outcome != "unique" {
			o.t.Fatal("unexpected fallback score or reservation")
		}
		o.start = start
		o.scored++
		if o.scored == 1 && o.onReserved == nil {
			o.invalidateOtherFolder()
		}
	} else {
		if start.Pending == nil || start.Pending.Key != o.key || delivery.JobID == o.job || start.Order != o.start.Order {
			o.t.Fatal("fallback resume lost its original decision")
		}
		o.resumed++
	}
	changed, err := o.SetupManagerRepository.PublishCurrentFallbackCalculationForDelivery(ctx, runID, delivery, start, result)
	if o.onReserved != nil {
		if changed || !errors.Is(err, persistence.ErrIncomingMatchConflict) {
			o.t.Fatalf("obsolete worker published: changed=%t err=%v", changed, err)
		}
	} else if result.Scored != nil && o.scored == 1 && (changed || !errors.Is(err, persistence.ErrMatchingTargetNeedsRefresh)) {
		o.t.Fatalf("expected a post-score dirty conflict: changed=%t err=%v", changed, err)
	}
	if changed {
		o.published++
	}
	return changed, err
}

func (o *fallbackScoreObserver) invalidateOtherFolder() {
	t, f := o.t, o.fixture
	inventory := persistence.NewSourceInventoryRepository(f.db)
	roots, err := inventory.ListSourceRoots(f.ctx)
	if err != nil || len(roots) != 1 {
		t.Fatalf("read fixture root: %v", err)
	}
	root := &roots[0]
	if !o.analysis {
		path := "other/b.flac"
		if o.sibling {
			path = "album/b.flac"
		}
		scan := newSourceScanOperation(t, f.ctx, f.db, root, "running")
		a := readLocation(t, f.ctx, f.db, root.ID, "album/track-1.flac")
		files := []persistence.SourceScanCandidateInput{
			enumerationCandidate(a.RelativePath, a.SizeBytes, a.Mtime),
			enumerationCandidate(path, 2048, probeMtime()),
		}
		if err := inventory.AppendSourceScanCandidatesForDelivery(f.ctx, scan.ID, scan.Attempt, *scan.RiverJobID, files); err != nil {
			t.Fatal(err)
		}
		if err := inventory.ApplySourceEnumeration(f.ctx, enumerationApply(scan, root, nil)); err != nil {
			t.Fatal(err)
		}
		if err := inventory.FinishSourceScanDelivery(f.ctx, scan.ID, scan.Attempt, *scan.RiverJobID, "succeeded", "finished", ""); err != nil {
			t.Fatal(err)
		}
		var pending bool
		if err := f.db.NewRaw(`SELECT s.needs_refresh AND EXISTS (
			SELECT FROM source_analysis_work w JOIN source_analysis_step step ON step.work_id=w.id
			WHERE w.origin_scan_operation_id=? AND w.relative_path=? AND step.state='pending')
			AND EXISTS (SELECT FROM incoming_matching_reconcile_event WHERE reason='current' AND state='pending')
			FROM incoming_grouping_state s WHERE s.singleton`, scan.ID, path).Scan(f.ctx, &pending); err != nil || !pending {
			t.Fatalf("lost scan invalidation, wake or B analysis: %v", err)
		}
		return
	}
	location := insertAnalysisLocation(t, f.ctx, f.db, root.ID, "other/b.flac", 2048, probeMtime())
	work := normalizedWork(t, f.ctx, inventory, root, location, persistence.SourceAnalysisStepInput{Step: persistence.SourceStepSHA256, State: "pending"})
	op := normalizedOperation(t, root, location, work, persistence.SourceAnalysisModeBatch, nil, nil, true, false, nil)
	admitAndRunNormalizedAnalysis(t, f.ctx, f.db, inventory, o.client, op)
	attempt, err := inventory.ClaimSourceAnalysisStep(f.ctx, persistence.SourceStepClaim{
		WorkID: work.ID, OperationID: op.ID, OperationAttempt: op.Attempt, JobID: *op.RiverJobID, Step: persistence.SourceStepSHA256,
	})
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(work.ID[:])
	if _, err := inventory.ApplySourceSHA256(f.ctx, persistence.SourceSHA256Apply{
		WorkID: work.ID, OperationID: op.ID, OperationAttempt: op.Attempt, JobID: *op.RiverJobID,
		StepAttempt: attempt, SHA256: digest[:], CalculatedAt: time.Now().UTC(), Algorithm: "sha256",
	}); err != nil {
		t.Fatal(err)
	}
}

type fallbackBlockedPublisher struct {
	*persistence.SetupManagerRepository
	change func()
}

func (p *fallbackBlockedPublisher) ReserveAutomaticScore(ctx context.Context, group uuid.UUID, key string, job int64) error {
	err := p.SetupManagerRepository.ReserveAutomaticScore(ctx, group, key, job)
	if errors.Is(err, persistence.ErrAutomaticScoreBlocked) && p.change != nil {
		p.change()
		p.change = nil
	}
	return err
}

// Admit a second run with the same cards before the first worker
// retires. The persisted owner, exact key and handoff require PostgreSQL.
func (o *fallbackScoreObserver) checkSuccessor(releaseID, recordingID, scenario string) func() {
	t, f := o.t, o.fixture
	ctx, admission := f.ctx, f.admission
	inventory := persistence.NewSourceInventoryRepository(f.db)
	active := o.onReserved != nil
	blocked := scenario == "post-score blocked"
	if active {
		// A return changes the admission and authority revision, not the
		// scoring projection. Keep the old worker inside its reservation.
		if _, err := f.db.ExecContext(ctx, `INSERT INTO incoming_group_matching_authority(group_id,mode,revision) VALUES (?,'manual',1)`, admission.GroupID); err != nil {
			t.Fatal(err)
		}
		back, err := persistence.NewIncomingMatchCandidateRepository(f.db).ReturnIncomingGroupMatchingToAutomatic(
			ctx, admission.GroupID, admission.ExpectedGroupRevision, 1, uuid.New())
		if err != nil || back.RequestedGeneration != 2 || back.AuthorityRevision != 2 {
			t.Fatalf("return to automatic: %+v, %v", back, err)
		}
	} else if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return persistence.RequestIncomingMatchingReconciliationWith(ctx, tx, []uuid.UUID{admission.GroupID})
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.NewRaw(`SELECT id FROM incoming_matching_reconcile_event WHERE reason='current' AND state='pending'`).Scan(ctx, &admission.EventID); err != nil {
		t.Fatal(err)
	}
	if err := inventory.DispatchPendingMatchingReconciliations(ctx, o.client); err != nil {
		t.Fatal(err)
	}
	event, err := inventory.GetIncomingMatchingReconciliationEvent(ctx, admission.EventID)
	if err != nil || event == nil || event.RegisteredJobID == nil {
		t.Fatalf("missing second reconciliation: %v", err)
	}
	admission.EventRiverJobID = *event.RegisteredJobID
	epoch, claimed, err := inventory.ClaimIncomingMatchingReconciliationDelivery(ctx, admission.EventID, admission.EventRiverJobID, 1)
	if err != nil || !claimed {
		t.Fatalf("claim second reconciliation: %v", err)
	}
	admission.EventDeliveryEpoch, admission.RequestGeneration = epoch, 2
	f.runID = uuid.New()
	admission.Parent = &persistence.Operation{ID: f.runID, Kind: "matching_evaluation_v1", State: "queued", Stage: "queued", Attempt: 1}
	admission.ParentArgs = persistence.MatchingEvaluationWakeArgs{OperationID: f.runID}
	child := *admission.Provider.Operation
	child.ID, child.RiverJobID = uuid.New(), nil
	admission.Provider = persistence.MatchingProviderRequest{Operation: &child, Args: service.ProviderFetchOperationArgs{OperationID: child.ID}}
	result, err := f.repository.AdmitAutomaticFallbackMatchingRun(ctx, o.client, admission)
	if err != nil || result.AlreadyAdmitted || result.OriginalRunID != f.runID {
		t.Fatalf("admit second generation: %v", err)
	}
	if err := inventory.AcknowledgeCurrentRequest(ctx, admission.GroupID, 2); err != nil {
		t.Fatal(err)
	}
	if done, err := inventory.MarkIncomingMatchingReconciliationComplete(ctx, admission.EventID, admission.EventRiverJobID, 1, epoch); err != nil || !done {
		t.Fatalf("finish second reconciliation: %v", err)
	}
	provider := currentFallbackProviderFixture{sourceID: f.sourceID, identity: f.identity, providerID: admission.Source.ProviderID}
	acquisition := service.NewMatchingAcquisitionService(f.repository, provider, o.client)
	wake := func() {
		t.Helper()
		if handled, changed, err := acquisition.ContinueCurrentFallbackWake(ctx, f.runID, currentFallbackRunningJob(t, f), 1); err != nil || !handled || !changed {
			t.Fatalf("wake second generation: %v", err)
		}
	}
	cache := persistence.NewProviderCacheRepository(f.db)
	for index := range admission.Plan.Stages {
		acceptFallbackFixtureSearch(t, f, cache, index, releaseID, recordingID)
		releaseID, recordingID = "", ""
		if index == len(admission.Plan.Stages)-1 && !blocked && !active {
			// A check only at dispatch would miss the collision at worker start.
			if _, err := f.db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value) VALUES ('matching_pair_threshold','0.01')
				ON CONFLICT(setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`); err != nil {
				t.Fatal(err)
			}
		}
		wake()
	}
	if !blocked && !active {
		if _, err := f.db.ExecContext(ctx, `UPDATE app_setting SET setting_value=? WHERE setting_name='matching_pair_threshold'`,
			fmt.Sprint(o.start.Target.PairThreshold)); err != nil {
			t.Fatal(err)
		}
	}
	publisher := &fallbackBlockedPublisher{SetupManagerRepository: f.repository}
	if blocked {
		publisher.change = func() {
			// A real change between reservation refusal and the locked read
			// must go back to dispatch, even though the old key is still held.
			if _, err := f.db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value) VALUES ('matching_pair_threshold','0.01')
				ON CONFLICT(setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`); err != nil {
				t.Fatal(err)
			}
		}
	}
	worker := jobs.NewCurrentFallbackCalculationWorker(acquisition, publisher, service.NewOperationsWithRiver(f.repository, o.client))
	score := func() error {
		t.Helper()
		return worker.Work(ctx, &river.Job[persistence.CurrentFallbackCalculationJobArgs]{
			JobRow: &rivertype.JobRow{ID: currentFallbackRunningJob(t, f), Attempt: 1},
			Args:   persistence.CurrentFallbackCalculationJobArgs{OperationID: f.runID},
		})
	}
	// The collection cursor was complete when calculation was admitted.
	// Simulate queue delay only for a durable decision, not a 120s worker.
	if !active && !blocked {
		if _, err := f.db.ExecContext(ctx, `UPDATE operation SET started_at=started_at-interval '31 minutes'
			WHERE id IN (?,?)`, f.runID, o.fixture.runID); err != nil {
			t.Fatal(err)
		}
	}
	started, err := f.repository.GetOperation(ctx, f.runID)
	if err != nil || started == nil || started.StartedAt == nil || started.RiverJobID == nil {
		t.Fatalf("second run not started: %v", err)
	}
	if err := score(); err != nil {
		t.Fatal(err)
	}
	var waiting bool
	if err := f.db.NewRaw(`SELECT r.pending_artist_decision IS NULL AND j.id<>? AND j.state='scheduled'
		AND CASE WHEN ? THEN r.state='waiting_provider' AND a.current_phase='fallback_current_wait' AND j.kind='matching_evaluation_v1'
			ELSE r.state='queued' AND a.current_phase='fallback_current_calculation' AND j.kind='matching_fallback_calculation_v1' AND j.max_attempts=1 END
		AND CASE WHEN ? THEN old.pending_artist_decision IS NULL AND old.active_river_job_id=?
			ELSE old.pending_artist_decision->>'automatic_score_key'=? END
		AND g.blocked_mb_scores=jsonb_build_object(?::text,old.current_river_job_id)
		AND NOT EXISTS (SELECT FROM incoming_match_evaluation WHERE target_run_id IN (r.id,old.id))
		FROM matching_run r JOIN incoming_matching_generation g ON g.current_run_id=r.id
		JOIN matching_acquisition a ON a.run_id=r.id JOIN river_job j ON j.id=r.current_river_job_id
		JOIN matching_run old ON old.id=? WHERE r.id=?`, *started.RiverJobID, blocked, active, o.job, o.key, o.key, o.fixture.runID, f.runID).Scan(ctx, &waiting); err != nil || !waiting {
		t.Fatalf("second generation did not defer to prior owner: %v", err)
	}
	return func() {
		if scenario == "post-score lost owner" {
			// No terminal notification. A second collision must recover the
			// old saved decision before it hands off the admitted calculation.
			if _, err := f.db.ExecContext(ctx, `DELETE FROM river_job WHERE id=(
				SELECT current_river_job_id FROM matching_run WHERE id=?)`, o.fixture.runID); err != nil {
				t.Fatal(err)
			}
			if err := score(); err != nil {
				t.Fatal(err)
			}
			var released bool
			if err := f.db.NewRaw(`SELECT g.blocked_mb_scores='{}'::jsonb AND r.state='queued'
				AND old.pending_artist_decision IS NULL AND old.state='succeeded'
				AND NOT EXISTS (SELECT FROM incoming_match_evaluation WHERE target_run_id IN (r.id,old.id))
				FROM matching_run r JOIN incoming_matching_generation g ON g.current_run_id=r.id
				JOIN matching_run old ON old.id=? WHERE r.id=?`, o.fixture.runID, f.runID).Scan(ctx, &released); err != nil || !released {
				t.Fatalf("missing predecessor did not release its successful reservation: %v", err)
			}
		}
		if blocked {
			if _, err := f.db.ExecContext(ctx, `UPDATE app_setting SET setting_value=? WHERE setting_name='matching_pair_threshold'`,
				fmt.Sprint(o.start.Target.PairThreshold)); err != nil {
				t.Fatal(err)
			}
			wake()
			// A reservation without a persisted decision may be a failed scorer.
			// It must stay blocked even though its job belongs to an older run.
			current := readQuiescedMatchingGraph(t, f)
			if current.CurrentJob == nil {
				t.Fatal("missing second scoring delivery")
			}
			if err := f.repository.ReserveAutomaticScore(ctx, admission.GroupID, o.key, o.job); err != nil {
				t.Fatal(err)
			}
			if err := score(); !errors.Is(err, persistence.ErrAutomaticScoreBlocked) {
				t.Fatalf("bare reservation was retried: %v", err)
			}
			var sticky bool
			if err := f.db.NewRaw(`SELECT g.blocked_mb_scores=jsonb_build_object(?::text,?::bigint)
			AND o.river_job_id=? AND a.current_phase='fallback_current_calculation'
			AND NOT EXISTS (SELECT FROM incoming_match_evaluation WHERE target_run_id=o.id)
			FROM operation o JOIN incoming_matching_generation g ON g.current_run_id=o.id
			JOIN matching_acquisition a ON a.run_id=o.id WHERE o.id=?`,
				o.key, o.job, *current.CurrentJob, f.runID).Scan(ctx, &sticky); err != nil || !sticky {
				t.Fatalf("blocked calculation changed ownership: %v", err)
			}
			return
		}
		if err := score(); err != nil {
			t.Fatal(err)
		}
		var published bool
		if err := f.db.NewRaw(`SELECT e.evaluation_evidence->>'automatic_score_key'=? AND o.started_at=? AND o.attempt=1
		AND g.blocked_mb_scores='{}'::jsonb AND old.pending_artist_decision IS NULL
		AND NOT EXISTS (SELECT FROM incoming_match_evaluation WHERE target_run_id=old.id)
		FROM operation o JOIN incoming_matching_generation g ON g.current_run_id=o.id
		JOIN incoming_match_evaluation e ON e.target_run_id=o.id JOIN matching_run old ON old.id=? WHERE o.id=?`,
			o.key, *started.StartedAt, o.fixture.runID, f.runID).Scan(ctx, &published); err != nil || !published {
			t.Fatalf("second generation did not publish the same key within its original attempt: %v", err)
		}
	}
}

func (o *fallbackScoreObserver) run(scenario string, searchID uuid.UUID, releaseID, recordingID string, wake func(), score func(int64)) {
	t, f := o.t, o.fixture
	ctx := f.ctx
	before := readQuiescedMatchingGraph(t, f)
	var extra int64
	if scenario == "post-score recovery" {
		// The receipt admitted calculation before the provider settled.
		// Hold its real expedited wake until after the dirty transition.
		accepted, err := f.repository.GetOperation(ctx, searchID)
		if err != nil || accepted == nil {
			t.Fatalf("read accepted search: %v", err)
		}
		operations := service.NewOperationsWithRiver(f.repository, o.client)
		if err := operations.SucceedForProviderDelivery(ctx, accepted, accepted.ProviderExecutionEpoch, "provider_response_saved"); err != nil {
			t.Fatal(err)
		}
		if err := f.db.NewRaw(`SELECT d.river_job_id FROM matching_delivery d
			JOIN matching_run r ON r.id=d.run_id JOIN matching_acquisition a ON a.run_id=r.id
			JOIN river_job j ON j.id=d.river_job_id
			WHERE d.run_id=? AND d.consumed_at IS NULL AND d.river_job_id<>r.current_river_job_id
			AND a.current_phase=? AND j.kind='matching_evaluation_v1' AND j.queue=? AND j.state='available'
			AND 'fallback_current_wait'=ANY(j.tags)`, f.runID, persistence.MatchingAcquisitionCurrentFallbackCalculation,
			persistence.MatchingLocalQueue).Scan(ctx, &extra); err != nil {
			t.Fatalf("missing tagged wake during calculation: %v", err)
		}
	}
	check := func(state string, pending bool, writes int) int64 {
		t.Helper()
		graph := readQuiescedMatchingGraph(t, f)
		var ok bool
		err := f.db.NewRaw(`SELECT CASE WHEN ? THEN
			r.pending_artist_decision->>'fallback'='true'
			AND r.pending_artist_decision->>'automatic_score_key'=?::text
			AND (r.pending_artist_decision->>'reservation_job_id')::bigint=r.current_river_job_id
			AND (r.pending_artist_decision->>'phase_revision')::bigint=a.revision
			AND (r.pending_artist_decision->>'calculation_order')::bigint=?
			AND g.blocked_mb_scores=jsonb_build_object(?::text,r.current_river_job_id)
		ELSE r.pending_artist_decision IS NULL AND g.blocked_mb_scores='{}'::jsonb END
		AND NOT EXISTS (SELECT FROM provider_musicbrainz_delivery)
		AND (SELECT count(*) FROM matching_delivery WHERE run_id=r.id AND consumed_at IS NULL)=
			CASE WHEN r.state='succeeded' THEN 0 WHEN ? THEN 2 ELSE 1 END
		AND (r.state='succeeded' OR EXISTS (
			SELECT FROM matching_delivery d JOIN river_job j ON j.id=d.river_job_id
			WHERE d.run_id=r.id AND d.consumed_at IS NULL AND d.river_job_id=r.current_river_job_id
			AND j.kind=CASE WHEN r.state='waiting_provider' THEN 'matching_evaluation_v1' ELSE 'matching_fallback_calculation_v1' END))
		FROM matching_run r JOIN matching_acquisition a ON a.run_id=r.id
		JOIN incoming_matching_generation g ON g.group_id=? WHERE r.id=?`,
			pending, o.key, o.start.Order, o.key, extra != 0, f.admission.GroupID, f.runID).Scan(ctx, &ok)
		if err != nil || !ok || graph.RunState != state || graph.Dependencies != before.Dependencies ||
			graph.Registrations != before.Registrations || graph.Evaluations != writes || graph.ApplyRequests != writes ||
			o.published != writes || graph.CurrentJob == nil {
			t.Fatalf("fallback ownership at %s: %+v writes=%d err=%v", state, graph, o.published, err)
		}
		return *graph.CurrentJob
	}
	first := currentFallbackRunningJob(t, f)
	if scenario == "post-score active owner" {
		if _, err := f.db.ExecContext(ctx, `UPDATE river_job SET attempted_at=clock_timestamp() WHERE id=?`, first); err != nil {
			t.Fatal(err)
		}
		var resume func()
		o.onReserved = func() { resume = o.checkSuccessor(releaseID, recordingID, scenario) }
		score(first)
		if resume == nil || o.scored != 1 || o.published != 0 {
			t.Fatal("active predecessor did not retire after its one score")
		}
		score(first)
		resume()
		return
	}
	score(first)
	wait := check("waiting_provider", true, 0)
	if scenario == "post-score recovery" {
		if _, err := f.db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, wait); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := f.repository.RecoverMatchingRuntimeForTerminalJob(ctx, o.client, wait); err != nil {
				t.Fatal(err)
			}
		}
		replacement := check("waiting_provider", true, 0)
		// An expedited wake takes over the run while the reservation is
		// still owned by the parked delivery. It must move that exact key.
		if _, err := f.db.ExecContext(ctx, `UPDATE river_job SET state='running',attempt=1,attempted_at=now()
			WHERE id=? AND state='available'`, extra); err != nil {
			t.Fatal(err)
		}
		row, err := o.client.JobGet(ctx, extra)
		if err != nil || row == nil || row.Attempt != 1 || row.AttemptedAt == nil {
			t.Fatalf("read expedited wake: %v", err)
		}
		job := &river.Job[service.MatchingEvaluationOperationArgs]{JobRow: row}
		if err := json.Unmarshal(row.EncodedArgs, &job.Args); err != nil || job.Args.OperationID != f.runID {
			t.Fatalf("expedited wake args: %v", err)
		}
		acquisition := service.NewMatchingAcquisitionService(o, o, o.client)
		worker := jobs.NewMatchingEvaluationWorker(f.repository, &service.MatchingEvaluationService{}, service.NewOperations(f.repository)).WithAcquisition(acquisition)
		if budget := worker.Timeout(job); budget != 180*time.Second {
			t.Fatalf("expedited wake budget=%s", budget)
		}
		stamp := deliverydiagnostic.ExecutionStamp{JobID: extra, Attempt: row.Attempt, AttemptedAt: *row.AttemptedAt}
		if err := worker.Work(deliverydiagnostic.WithExecutionStamp(ctx, stamp), job); err != nil {
			t.Fatal(err)
		}
		extra = 0
		if replacement == wait || check("waiting_provider", true, 0) == replacement {
			t.Fatal("missing or dirty wake was not replaced")
		}
	}
	// The production refresh must not open another admission for A, even
	// though the global grouping epoch advanced and B is still pending.
	if err := service.NewIncomingGroups(persistence.NewIncomingGroupingRepository(f.db)).RefreshIfNeeded(ctx); err != nil {
		t.Fatal(err)
	}
	requests, err := persistence.NewSourceInventoryRepository(f.db).ReadPendingCurrentRequests(ctx)
	if err != nil || len(requests) != 0 {
		t.Fatalf("unexpected second admission after refresh: %+v, %v", requests, err)
	}
	var retained bool
	if err := f.db.NewRaw(`SELECT g.requested_generation=1 AND g.reconciled_generation=1
		AND g.current_run_id=? AND t.reconciliation_generation=1 AND a.revision=t.captured_group_revision
		AND (SELECT count(*) FROM matching_run_target WHERE group_id=g.group_id)=1
		FROM incoming_matching_generation g JOIN incoming_group a ON a.id=g.group_id
		JOIN matching_run_target t ON t.group_id=g.group_id AND t.run_id=g.current_run_id
		WHERE g.group_id=?`, f.runID, f.admission.GroupID).Scan(ctx, &retained); err != nil || !retained {
		t.Fatalf("unrelated B displaced A or opened another generation: %v", err)
	}
	if scenario == "post-score successor" || scenario == "post-score blocked" || scenario == "post-score lost owner" {
		resume := o.checkSuccessor(releaseID, recordingID, scenario)
		if scenario != "post-score lost owner" {
			wake()
		}
		resume()
		return
	}
	wake()
	score(first) // The previous worker cannot release its successor's key.
	check("queued", true, 0)
	next := currentFallbackRunningJob(t, f)
	wantScores, wantResumes, writes := 1, 0, 1
	switch scenario {
	case "post-score threshold", "post-score restored":
		if _, err := f.db.ExecContext(ctx, `INSERT INTO app_setting(setting_name,setting_value) VALUES ('matching_pair_threshold','0.01')
			ON CONFLICT(setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`); err != nil {
			t.Fatal(err)
		}
		score(next)
		check("waiting_provider", true, 0)
		if o.reserved != 1 {
			t.Fatal("changed key was scored before redispatch")
		}
		restored := scenario == "post-score restored"
		if restored {
			if _, err := f.db.ExecContext(ctx, `UPDATE app_setting SET setting_value=? WHERE setting_name='matching_pair_threshold'`,
				fmt.Sprint(o.start.Target.PairThreshold)); err != nil {
				t.Fatal(err)
			}
			wantResumes = 1
		} else {
			wantScores = 2
		}
		wake()
		check("queued", restored, 0)
		next = currentFallbackRunningJob(t, f)
	case "post-score manual":
		if _, err := f.db.ExecContext(ctx, `INSERT INTO incoming_group_matching_authority(group_id,mode,revision) VALUES (?,'manual',1)`,
			f.admission.GroupID); err != nil {
			t.Fatal(err)
		}
		writes = 0
	default:
		wantResumes = 1
	}
	score(next)
	score(next)
	check("succeeded", false, writes)
	if o.reserved != wantScores || o.scored != wantScores || o.resumed != wantResumes {
		t.Fatalf("fallback reservations=%d scores=%d resumes=%d", o.reserved, o.scored, o.resumed)
	}
	if writes == 1 {
		assertCurrentFallbackPublished(t, f, o.start, true)
		var fresh bool
		if err := f.db.NewRaw(`SELECT e.grouping_epoch=s.revision AND NOT s.needs_refresh
			AND e.evaluation_evidence->>'automatic_score_key'=? AND e.current_fallback_input->>'selected_stage_index'='0'
			FROM incoming_match_evaluation e CROSS JOIN incoming_grouping_state s WHERE s.singleton AND e.target_run_id=?`,
			o.key, f.runID).Scan(ctx, &fresh); err != nil || !fresh {
			t.Fatalf("published stale fallback evidence: %v", err)
		}
	}
}

// The synchronous hook holds the parent transaction just before its run CAS.
// Workers use separate connections and must commit before the hook returns.
type fallbackRecordingOrder struct {
	beforeRun func()
	writes    []string
}

func (h *fallbackRecordingOrder) BeforeQuery(ctx context.Context, event *bun.QueryEvent) context.Context {
	if h.beforeRun != nil && strings.Contains(event.Query, "UPDATE matching_run SET state=") {
		run := h.beforeRun
		h.beforeRun = nil
		run()
	}
	return ctx
}

func (h *fallbackRecordingOrder) AfterQuery(_ context.Context, event *bun.QueryEvent) {
	if event.Err != nil {
		return
	}
	switch {
	case strings.Contains(event.Query, "UPDATE matching_run SET provider_wake_generation="):
		h.writes = append(h.writes, "wake")
	case strings.Contains(event.Query, "UPDATE matching_provider_dependency SET terminal_outcome="):
		h.writes = append(h.writes, "settle")
	case strings.Contains(event.Query, "UPDATE matching_run SET state="):
		h.writes = append(h.writes, "run")
	case strings.Contains(event.Query, "SET current_calculation_recording_used=true"):
		h.writes = append(h.writes, "use")
	case strings.Contains(event.Query, "UPDATE matching_acquisition SET current_phase="):
		h.writes = append(h.writes, "cursor")
	}
}

func raceFallbackRecordingSettlements(t *testing.T, f fallbackSQLRun, client *river.Client[*sql.Tx], provider currentFallbackProviderFixture, lookups []*persistence.Operation) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	job := currentFallbackRunningJob(t, f)
	_, claim, err := f.repository.ClaimCurrentFallbackWake(ctx, f.runID, job, 1)
	if err != nil || claim == nil {
		t.Fatalf("claim parent: %v", err)
	}
	ready, err := f.repository.ReadCurrentFallbackReadiness(ctx, f.runID, service.RankCurrentFallbackReleases)
	if err != nil || ready.NextStage == nil || len(ready.Stages) != 1 || len(ready.Stages[0].Target.RecordingIDs) != 2 {
		t.Fatalf("expected two direct cards before the next search: %v", err)
	}
	before := readQuiescedMatchingGraph(t, f)
	var generation int64
	if err := f.db.NewRaw(`SELECT provider_wake_generation FROM matching_run WHERE id=?`, f.runID).Scan(ctx, &generation); err != nil {
		t.Fatal(err)
	}
	check := func(settled, used bool) {
		t.Helper()
		var exact bool
		if err := f.db.NewRaw(`SELECT count(*)=2 AND count(DISTINCT d.cache_key)=2 AND bool_and(
			d.current_calculation_recording_used=? AND
			CASE WHEN ? THEN d.terminal_outcome IS NOT DISTINCT FROM 'succeeded' AND d.settled_at IS NOT NULL
				AND op.state='succeeded' AND op.stage='provider_cache_reused'
			ELSE d.terminal_outcome IS NULL AND d.settled_at IS NULL AND op.state='queued' END)
			FROM matching_provider_dependency d JOIN operation op ON op.id=d.request_id
			WHERE d.parent_run_id=? AND op.kind='provider_recording_lookup'`, used, settled, f.runID).Scan(ctx, &exact); err != nil || !exact {
			t.Fatalf("unexpected recording outcomes or use markers (settled=%t used=%t): %v", settled, used, err)
		}
	}
	check(false, false)
	hook := new(fallbackRecordingOrder)
	repo := persistence.NewSetupManagerRepository(f.db.WithQueryHook(hook))
	advance := func(want bool) {
		t.Helper()
		op, err := mbcatalog.PrepareStage(ctx, provider, *ready.NextStage)
		if err != nil {
			t.Fatal(err)
		}
		child := persistence.MatchingProviderRequest{Operation: op, Args: service.ProviderFetchOperationArgs{OperationID: op.ID}}
		if changed, err := repo.AdvanceCurrentFallbackSearchForDelivery(ctx, client, f.runID, *claim, ready, child); err != nil || changed != want {
			t.Fatalf("advance after recording hydration: changed=%t want=%t err=%v", changed, want, err)
		}
	}
	// A refused cursor write must roll back the preceding run CAS, both use
	// markers and provisional admission, leaving the same claim retryable.
	if _, err := f.db.ExecContext(ctx, `CREATE FUNCTION refuse_fallback_cursor() RETURNS trigger
		LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END $$`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `CREATE TRIGGER refuse_fallback_cursor BEFORE UPDATE OF revision
		ON matching_acquisition FOR EACH ROW EXECUTE FUNCTION refuse_fallback_cursor()`); err != nil {
		t.Fatal(err)
	}
	advance(false)
	check(false, false)
	rolled := readQuiescedMatchingGraph(t, f)
	if strings.Join(hook.writes, " ") != "run use cursor" || rolled.Revision != before.Revision || rolled.CurrentJob == nil ||
		*rolled.CurrentJob != job || rolled.Dependencies != before.Dependencies || rolled.Registrations != before.Registrations ||
		rolled.Deliveries != before.Deliveries || rolled.Jobs != before.Jobs {
		t.Fatalf("cursor refusal did not roll back ordered writes: %v", hook.writes)
	}
	if _, err := f.db.ExecContext(ctx, "DROP TRIGGER refuse_fallback_cursor ON matching_acquisition"); err != nil {
		t.Fatal(err)
	}
	hook.writes = nil
	hook.beforeRun = func() {
		if len(hook.writes) != 0 {
			t.Fatal("parent already touched recording dependencies before the run CAS")
		}
		bounded, stop := context.WithTimeout(ctx, 3*time.Second)
		defer stop()
		fetch := fallbackFetch(f, client, func(*http.Request) (*http.Response, error) {
			t.Error("recording cache reuse attempted HTTP")
			return nil, errors.New("unexpected transport")
		})
		worker := jobs.NewProviderFetchWorker(fetch, service.NewOperationsWithRiver(repo, client))
		for _, lookup := range lookups {
			if lookup.RiverJobID == nil {
				t.Fatal("missing recording job")
			}
			if _, err := f.db.ExecContext(bounded, `UPDATE river_job SET state='running',attempt=1,attempted_at=clock_timestamp()
				WHERE id=?`, *lookup.RiverJobID); err != nil {
				t.Fatal(err)
			}
			row, err := client.JobGet(bounded, *lookup.RiverJobID)
			if err != nil {
				t.Fatal(err)
			}
			delivery, err := jobs.WithMusicBrainzDelivery(bounded, f.db, client, row)
			if err != nil {
				t.Fatal(err)
			}
			if err := worker.Work(delivery, &river.Job[service.ProviderFetchOperationArgs]{
				JobRow: row, Args: service.ProviderFetchOperationArgs{OperationID: lookup.ID},
			}); err != nil {
				t.Fatalf("recording settlement blocked before parent CAS: %v", err)
			}
		}
		check(true, false)
	}
	advance(true)
	advance(false) // Replay of the original claim cannot advance twice.
	check(true, true)
	after := readQuiescedMatchingGraph(t, f)
	var exact bool
	if err := f.db.NewRaw(`SELECT r.provider_wake_generation=? AND p.input->>'stage_index'='1'
		AND d.consumed_at IS NOT NULL AND r.current_river_job_id<>d.river_job_id
		FROM matching_run r JOIN matching_acquisition a ON a.run_id=r.id
		JOIN matching_acquisition_phase p ON p.run_id=a.run_id AND p.revision=a.revision
		JOIN matching_delivery d ON d.run_id=r.id AND d.river_job_id=? WHERE r.id=?`,
		generation+2, job, f.runID).Scan(ctx, &exact); err != nil || !exact || after.Revision != before.Revision+1 ||
		after.Dependencies != before.Dependencies+1 || after.Registrations != before.Registrations+1 || after.Evaluations != 0 ||
		after.Deliveries != before.Deliveries+3 || after.Jobs != before.Jobs+4 ||
		strings.Join(hook.writes, " ") != "wake settle wake settle run use cursor" {
		t.Fatalf("expected two committed wakes and one next stage: writes=%v err=%v", hook.writes, err)
	}
}

func readFallbackFixturePlan(t *testing.T, f fallbackSQLRun) policy.TypedFallbackQueryPlan {
	t.Helper()
	snapshot, ok, err := f.repository.GetMatchingAcquisition(f.ctx, f.runID)
	if err != nil || !ok {
		t.Fatalf("read current acquisition: exists=%v err=%v", ok, err)
	}
	var plan policy.TypedFallbackQueryPlan
	if err := json.Unmarshal(snapshot.Intent.FallbackQueryPlan, &plan); err != nil {
		t.Fatalf("read current fallback plan: %v", err)
	}
	return plan
}

// Model ACK 1 without a catalog apply so an outage could request Local.
func ackFallbackGeneration(t *testing.T, f fallbackSQLRun) {
	t.Helper()
	var runID uuid.UUID
	if err := f.db.NewRaw(`WITH ack AS (
		UPDATE incoming_matching_generation SET requested_generation=1,reconciled_generation=1
		WHERE group_id=? AND catalog_apply_receipt IS NULL RETURNING group_id)
		UPDATE matching_run_target t SET reconciliation_generation=1
		FROM ack WHERE t.group_id=ack.group_id AND t.run_id=? RETURNING t.run_id`,
		f.admission.GroupID, f.runID).Scan(f.ctx, &runID); err != nil || runID != f.runID {
		t.Fatalf("ACK fallback generation: run=%s err=%v", runID, err)
	}
}

type fallbackTransport func(*http.Request) (*http.Response, error)

func (transport fallbackTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}

func fallbackFetch(f fallbackSQLRun, client persistence.RiverInserter, transport fallbackTransport) *service.ProviderFetchService {
	registry := settings.New(persistence.NewSettingsRepository(f.db), nil)
	factory := service.NewProviderFactory(registry, nil, nil, &http.Client{Transport: transport}, nil)
	return service.NewProviderFetchService(registry, factory, persistence.NewProviderCacheRepository(f.db)).
		WithDurableOperations(f.repository, client)
}

func dueFallbackRetry(t *testing.T, f fallbackSQLRun, previous int64, sends int) int64 {
	t.Helper()
	var next int64
	if err := f.db.NewRaw(`WITH due AS (
		UPDATE river_job j SET scheduled_at=clock_timestamp(),state='available'
		FROM river_job old WHERE old.id=? AND old.state='completed' AND old.attempt=1
		AND j.id=(old.metadata->>'mb_successor')::bigint AND j.state='scheduled'
		AND j.args=old.args AND j.kind=old.kind AND j.queue=old.queue RETURNING j.id)
		UPDATE provider_musicbrainz_delivery d SET scheduled_at=clock_timestamp()
		FROM due WHERE d.job_id=due.id AND d.state='pending' AND d.attempts=?
		RETURNING d.job_id`, previous, sends).Scan(f.ctx, &next); err != nil || next == previous {
		t.Fatalf("missing retry after job %d and %d sends: %v", previous, sends, err)
	}
	return next
}

func failCurrentFallbackRecording(t *testing.T, f fallbackSQLRun, operations *service.Operations, client *river.Client[*sql.Tx], recordingID string) {
	t.Helper()
	var id uuid.UUID
	if err := f.db.NewRaw(`SELECT d.request_id FROM matching_provider_dependency d
		JOIN matching_acquisition a ON a.run_id=d.parent_run_id
		JOIN matching_acquisition_phase p ON p.run_id=a.run_id AND p.revision=a.revision AND p.phase=a.current_phase
		WHERE a.run_id=? AND p.input->>'stage_index'='0' AND p.output->>'stage_index'='0'
		AND p.output->'recording_lookups' @> jsonb_build_array(jsonb_build_object('request_id',d.request_id,'recording_id',?::text))`,
		f.runID, recordingID).Scan(f.ctx, &id); err != nil {
		t.Fatalf("missing current stage recording lookup: %v", err)
	}
	op, err := f.repository.GetOperation(f.ctx, id)
	if err != nil || op == nil || op.Kind != "provider_recording_lookup" || op.RiverJobID == nil {
		t.Fatalf("read required lookup: %+v, %v", op, err)
	}
	sends := 0
	transport := func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/ws/2/recording/"+recordingID {
			return nil, fmt.Errorf("unexpected recording lookup %s", req.URL.Path)
		}
		sends++
		if sends < 3 {
			return nil, context.DeadlineExceeded
		}
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
	}
	jobID := *op.RiverJobID
	for send := 1; send <= 3; send++ {
		if _, err := f.db.ExecContext(f.ctx, `UPDATE river_job SET state='running',attempt=1,attempted_at=clock_timestamp()
			WHERE id=?`, jobID); err != nil {
			t.Fatal(err)
		}
		row, err := client.JobGet(f.ctx, jobID)
		if err != nil {
			t.Fatal(err)
		}
		ctx, err := jobs.WithMusicBrainzDelivery(f.ctx, f.db, client, row)
		if err != nil {
			t.Fatal(err)
		}
		worker := jobs.NewProviderFetchWorker(fallbackFetch(f, client, transport), operations)
		err = worker.Work(ctx, &river.Job[service.ProviderFetchOperationArgs]{
			JobRow: row, Args: service.ProviderFetchOperationArgs{OperationID: id},
		})
		if sends != send || (send < 3 && !errors.Is(err, musicbrainz.ErrDeliveryDeferred)) || (send == 3 && err != nil) {
			t.Fatalf("recording job %d send %d: calls=%d err=%v", jobID, send, sends, err)
		}
		if send < 3 {
			jobID = dueFallbackRetry(t, f, jobID, send)
			// A lost ACK must not admit the predecessor again.
			if _, err := jobs.WithMusicBrainzDelivery(f.ctx, f.db, client, row); !errors.Is(err, musicbrainz.ErrDeliveryDeferred) {
				t.Fatalf("replayed recording job %d after handoff: %v", row.ID, err)
			}
		}
	}
}

func acceptFallbackFixtureSearch(t *testing.T, f fallbackSQLRun, cache *persistence.ProviderCacheRepository, index int, releaseID, recordingID string) *persistence.Operation {
	t.Helper()
	ctx := f.ctx
	var id uuid.UUID
	if err := f.db.NewRaw(`SELECT request_id FROM matching_fallback_request_registration
		WHERE run_id=? AND role='search' AND stage_index=?`, f.runID, index).Scan(ctx, &id); err != nil {
		t.Fatalf("read provider request for stage %d: %v", index, err)
	}
	child, err := f.repository.GetOperation(ctx, id)
	if err != nil || child == nil || child.RiverJobID == nil || child.ProviderCacheKey == nil {
		t.Fatalf("read provider operation for stage %d: %+v, %v", index, child, err)
	}
	epoch, claimed, err := f.repository.ClaimProviderOperationDelivery(ctx, id, child.Attempt, *child.RiverJobID)
	if err != nil || !claimed {
		t.Fatalf("claim provider delivery for stage %d: %v, %v", index, claimed, err)
	}
	if _, err := f.db.NewRaw(`UPDATE operation SET state='running',stage='fetching_provider',started_at=now() WHERE id=?`, id).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	var payload json.RawMessage
	switch child.Kind {
	case "provider_release_search":
		payload = json.RawMessage(`{"count":0,"offset":0,"releases":[]}`)
		if releaseID != "" {
			payload = json.RawMessage(fmt.Sprintf(`{"count":1,"offset":0,"releases":[{"id":%q,"score":100}]}`, releaseID))
		}
	case "provider_recording_search":
		payload = json.RawMessage(`{"count":0,"offset":0,"recordings":[]}`)
		if releaseID != "" {
			payload = json.RawMessage(fmt.Sprintf(`{"count":1,"offset":0,"recordings":[{"id":%q,"score":100,"releases":[{"id":%q}]}]}`, recordingID, releaseID))
		}
	default:
		t.Fatalf("unexpected stage %d provider kind %q", index, child.Kind)
	}
	fence := persistence.ProviderDeliveryFence{OperationID: id, Attempt: child.Attempt, RiverJobID: *child.RiverJobID, ExecutionEpoch: epoch}
	ticket := persistence.ProviderRefreshTicket{
		ProviderSourceID: f.sourceID, ProviderID: f.admission.Source.ProviderID, CacheKey: *child.ProviderCacheKey, ConfigurationIdentity: f.identity,
	}
	if err := cache.ApplySuccessfulDiscovery(ctx, persistence.ProviderSuccessfulResponse{
		Ticket: ticket, Delivery: &fence, FetchedAt: time.Now().UTC(), Payload: payload,
	}); err != nil {
		t.Fatalf("accept stage %d provider result: %v", index, err)
	}
	return child
}

func TestCurrentFallbackRegisteredWorkerExhaustsExactStages(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusUnauthorized, http.StatusServiceUnavailable, http.StatusOK} {
		t.Run(fmt.Sprintf("artist catalog HTTP %d", status), func(t *testing.T) {
			runFallbackArtistCatalog(t, status, false)
		})
	}
	t.Run("artist catalog checkpoint rollback then inconsistent total", func(t *testing.T) {
		runFallbackArtistCatalog(t, http.StatusOK, true)
	})
	f := seedFallbackSQLRun(t, true)
	ctx := f.ctx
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
		child := acceptFallbackFixtureSearch(t, f, cache, index, "", "")
		var saved policy.TypedFallbackQueryStage
		if err := json.Unmarshal(child.InputSnapshot, &saved); err != nil || saved.Query != stage.Query || saved.Offset != stage.Offset || saved.Limit != stage.Limit {
			t.Fatalf("stage %d admitted wrong query: %+v, %v", index, saved, err)
		}
		// No provider child is settled in this fixture. Accepted facts alone
		// allow the registered wake to advance to the next query.
		wake := currentFallbackRunningJob(t, f)
		if handled, changed, err := acquisition.ContinueCurrentFallbackWake(ctx, f.runID, wake, 1); err != nil || !handled || !changed {
			t.Fatalf("dispatch stage %d: handled=%v changed=%v err=%v", index, handled, changed, err)
		}
		state := readQuiescedMatchingGraph(t, f)
		if state.Evaluations != 0 || state.ApplyRequests != 0 {
			t.Fatalf("stage %d published before final scoring: %+v", index, state)
		}
		if index+1 < len(plan.Stages) && (state.Phase != persistence.MatchingAcquisitionCurrentFallbackWait ||
			state.Registrations != index+2 || state.Dependencies != index+2) {
			t.Fatalf("stage %d did not admit exactly the next query: %+v", index, state)
		}
	}
	// Verify the actual River registration and terminal recovery, including
	// the dispatcher boundary when the operator explicitly retries.
	score := currentFallbackRunningJob(t, f)
	if claim, err := f.repository.ClaimCurrentFallbackCalculationDelivery(ctx, f.runID, score, 1); err != nil || claim == nil {
		t.Fatalf("claim calculation: %+v %v", claim, err)
	}
	var exhausted bool
	if err := f.db.NewRaw(`UPDATE river_job SET state='discarded',finalized_at=now()
		WHERE id=? RETURNING attempt=1 AND max_attempts=1`, score).Scan(ctx, &exhausted); err != nil || !exhausted {
		t.Fatalf("first error must exhaust local calculation: %t %v", exhausted, err)
	}
	if err := f.repository.RecoverMatchingRuntimeForTerminalJob(ctx, client, score); err != nil {
		t.Fatal(err)
	}
	failed, err := f.repository.GetOperation(ctx, f.runID)
	if err != nil || failed == nil || failed.State != "failed" || failed.RiverJobID == nil || *failed.RiverJobID != score {
		t.Fatalf("failed calculation was rescheduled: %+v %v", failed, err)
	}
	if _, err := f.repository.RetryMatchingEvaluationOperationAndEnqueue(ctx, f.runID, client,
		persistence.MatchingEvaluationWakeArgs{OperationID: f.runID}, nil); err != nil {
		t.Fatal(err)
	}
	wake := currentFallbackRunningJob(t, f)
	if handled, changed, err := acquisition.ContinueCurrentFallbackWake(ctx, f.runID, wake, 1); err != nil || !handled || !changed {
		t.Fatalf("explicit retry did not dispatch from saved facts: handled=%t changed=%t err=%v", handled, changed, err)
	}
	job := &river.Job[persistence.CurrentFallbackCalculationJobArgs]{
		JobRow: &rivertype.JobRow{ID: currentFallbackRunningJob(t, f), Attempt: 1},
		Args:   persistence.CurrentFallbackCalculationJobArgs{OperationID: f.runID},
	}
	if err := worker.Work(ctx, job); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, job.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.repository.RecoverMatchingRuntimeForTerminalJob(ctx, client, job.ID); err != nil {
		t.Fatal(err)
	}
	if state := readQuiescedMatchingGraph(t, f); state.Evaluations != 1 || state.OperationState != "succeeded" {
		t.Fatalf("exhausted fallback did not publish via shared owner: %+v", state)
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

// River owns the artist deliveries. Keep the fixture's dispatcher and earlier
// search jobs out of the worker pool so we can inspect each durable handoff.
func runFallbackArtistCatalog(t *testing.T, status int, inconsistent bool) {
	t.Helper()
	f := seedFallbackSQLRun(t, true, map[string][]string{
		"ARTIST":              {"Fixture Artist"},
		"MUSICBRAINZ_TRACKID": {uuid.NewString()},
	})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	ackFallbackGeneration(t, f)
	client := openScanEnqueueRiver(t, f.db)
	f.repository.SetRiverInserter(client)
	artist := uuid.NewString()
	var searches, lookups, pages atomic.Int32
	if inconsistent {
		// Sequence advances survive rollback. Fail the first page acceptance
		// after HTTP commit, then count only actual checkpoint writes.
		if _, err := f.db.ExecContext(ctx, `CREATE SEQUENCE checkpoint_writes;
			CREATE FUNCTION reject_first_page() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				IF nextval('checkpoint_writes')=1 THEN RAISE EXCEPTION 'fixture rollback'; END IF;
				RETURN NEW;
			END $$;
			CREATE TRIGGER inject_checkpoint_rollback BEFORE INSERT OR UPDATE ON artist_discography_checkpoint
			FOR EACH ROW WHEN (NEW.owner_kind='inline') EXECUTE FUNCTION reject_first_page()`); err != nil {
			t.Fatal(err)
		}
	}
	var sentByJob sync.Map
	transport := func(req *http.Request) (*http.Response, error) {
		if inconsistent {
			stamp, ok := deliverydiagnostic.ExecutionStampFromContext(req.Context())
			_, duplicate := sentByJob.LoadOrStore(stamp.JobID, true)
			if !ok || stamp.JobID <= 0 || stamp.Attempt != 1 || duplicate {
				t.Errorf("unexpected artist dispatch: job=%d attempt=%d duplicate=%t", stamp.JobID, stamp.Attempt, duplicate)
			}
		}
		code := http.StatusOK
		var body string
		switch strings.TrimSuffix(req.URL.Path, "/") {
		case "/ws/2/artist":
			searches.Add(1)
			body = fmt.Sprintf(`{"count":1,"offset":0,"created":"2026-01-01T00:00:00Z","artists":[{"id":%q,"name":"Fixture Artist"}]}`, artist)
		case "/ws/2/artist/" + artist:
			if lookups.Add(1) == 1 && status == http.StatusOK && !inconsistent {
				return nil, context.DeadlineExceeded
			}
			code = status
			body = fmt.Sprintf(`{"id":%q,"name":"Completely Different Performer","sort-name":"Completely Different Performer","genres":[]}`, artist)
			if inconsistent {
				body = fmt.Sprintf(`{"id":%q,"name":"Fixture Artist","sort-name":"Fixture Artist","genres":[]}`, artist)
			}
		case "/ws/2/release":
			offset := (int(pages.Add(1)) - 1) * 100
			query := req.URL.Query()
			if !inconsistent || offset > 200 || query.Get("artist") != artist || query.Get("offset") != fmt.Sprint(offset) {
				return nil, errors.New("unexpected discography page")
			}
			total := 201
			if offset == 200 {
				total++ // Individually valid page, inconsistent with the prefix.
			}
			var items []string
			for i := offset; i < min(offset+100, total); i++ {
				items = append(items, fmt.Sprintf(`{"id":"%08x-0000-4000-8000-000000000000","title":"Release"}`, i+1))
			}
			body = fmt.Sprintf(`{"release-count":%d,"release-offset":%d,"releases":[%s]}`, total, offset, strings.Join(items, ","))
		default:
			return nil, fmt.Errorf("unexpected artist request %s", req.URL.Path)
		}
		return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(body))}, nil
	}
	newAcquisition := func() *service.MatchingAcquisitionService {
		return service.NewMatchingAcquisitionService(f.repository, fallbackFetch(f, client, transport), client)
	}
	wake := func() {
		t.Helper()
		if handled, changed, err := newAcquisition().ContinueCurrentFallbackWake(ctx, f.runID, currentFallbackRunningJob(t, f), 1); err != nil || !handled || !changed {
			t.Fatalf("artist catalog wake: handled=%t changed=%t err=%v", handled, changed, err)
		}
	}
	plan := readFallbackFixturePlan(t, f)
	last := len(plan.Stages) - 1
	if last < 1 || plan.Stages[last].Kind != policy.ArtistCatalogStage {
		t.Fatalf("expected artist catalog after edition searches: %+v", plan)
	}
	cache := persistence.NewProviderCacheRepository(f.db)
	for index := range last {
		acceptFallbackFixtureSearch(t, f, cache, index, "", "")
		wake()
	}
	var first int64
	if err := f.db.NewRaw(`SELECT (p.input->>'artist_job_id')::bigint FROM matching_acquisition_phase p
		JOIN matching_acquisition a ON a.run_id=p.run_id AND a.revision=p.revision WHERE p.run_id=?`, f.runID).Scan(ctx, &first); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE river_job SET state='scheduled',scheduled_at=now()+interval '1 hour'
		WHERE id<>? AND state IN ('available','scheduled')`, first); err != nil {
		t.Fatal(err)
	}
	// A handoff commits the predecessor before River ACK. Follow its persisted
	// successor even if the notification arrives after the new worker starts.
	run := func(id, predecessor int64, want string, retry bool) int64 {
		t.Helper()
		limits := jobs.NewQueueWorkerLimits(jobs.WorkerCapacity{
			SourceAnalysis: 1, MusicBrainzSelfHosted: 1, MusicBrainzUsesSelfHosted: true,
		})
		workers, pool, err := jobs.PrepareWithWorkerLimits(ctx, testpostgres.URL(t, f.db), f.db.DB, func(w *river.Workers) {
			river.AddWorker(w, &jobs.FallbackArtistCatalogWorker{Acquisition: newAcquisition()})
		}, limits)
		if err != nil {
			t.Fatal(err)
		}
		defer pool.Close()
		// River's notifier exits on cancellation, but reconnects on a deadline
		// error. Forward the same scenario deadline as a cancellation.
		workerCtx, cancelWorkers := context.WithCancel(t.Context())
		defer cancelWorkers()
		stopForwarding := context.AfterFunc(ctx, cancelWorkers)
		defer stopForwarding()
		if err := workers.Start(workerCtx); err != nil {
			t.Fatal(err)
		}
		defer func() {
			stopCtx, stop := context.WithTimeout(t.Context(), 3*time.Second)
			defer stop()
			shutdown := workers.Stop
			if ctx.Err() != nil || t.Failed() {
				shutdown = workers.StopAndCancel
			}
			if err := shutdown(stopCtx); err != nil {
				t.Errorf("stop artist workers: %v", err)
			}
		}()
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		var state string
		var attempt int
		var due time.Time
		var notifiedID int64
		var notifiedAttempt int
		defer func() {
			if t.Failed() {
				t.Logf("artist job=%d predecessor=%d state=%s attempt=%d due=%s searches=%d lookups=%d pages=%d",
					id, predecessor, state, attempt, due.UTC().Format(time.RFC3339Nano), searches.Load(), lookups.Load(), pages.Load())
			}
		}()
		for {
			var next int64
			var ready bool
			if err := f.db.NewRaw(`SELECT state,attempt,scheduled_at,coalesce((metadata->>'mb_successor')::bigint,0),
				scheduled_at<=clock_timestamp() AND (? OR attempt>0 OR EXISTS (SELECT FROM provider_musicbrainz_delivery d
					WHERE d.job_id=river_job.id AND d.obligation=river_job.metadata->>'mb_scope'
					AND d.state='pending' AND d.scheduled_at<=clock_timestamp()))
				FROM river_job WHERE id=? AND kind=? AND queue=? AND NOT jsonb_exists(metadata,'artist_catalog_outage')`,
				predecessor == 0, id, (persistence.FallbackArtistCatalogArgs{}).Kind(), persistence.MusicBrainzFetchQueue).Scan(ctx, &state, &attempt, &due, &next, &ready); err != nil {
				t.Fatalf("read artist job %d: %v", id, err)
			}
			// The fixture's SQL transitions below do not notify River. Wake
			// its producer once per due execution, including a scheduler race.
			if state == "available" && ready && (id != notifiedID || attempt != notifiedAttempt) {
				if err := workers.Driver().GetExecutor().NotifyMany(ctx, &riverdriver.NotifyManyParams{
					Schema: workers.Schema(), Topic: "river_insert", Payload: []string{`{"queue":"` + persistence.MusicBrainzFetchQueue + `"}`},
				}); err != nil {
					t.Fatal(err)
				}
				notifiedID, notifiedAttempt = id, attempt
			}
			// Avoid a five-second scheduler tick per continuation or restart.
			// JobRetry would rewrite scheduled_at. Only make an already due,
			// committed handoff visible to the real producer. If River wins
			// the race, the next read observes its transition.
			if state == "scheduled" && predecessor != 0 {
				if _, err := f.db.ExecContext(ctx, `UPDATE river_job j SET state='available'
					FROM river_job old, provider_musicbrainz_delivery d
					WHERE old.id=? AND old.state='completed' AND (old.metadata->>'mb_successor')::bigint=j.id
					AND j.id=? AND j.state='scheduled' AND j.attempt=0 AND j.scheduled_at<=clock_timestamp()
					AND j.kind=old.kind AND j.queue=old.queue AND j.args=old.args
					AND j.metadata->>'mb_scope'=old.metadata->>'mb_scope'
					AND d.obligation=j.metadata->>'mb_scope' AND d.job_id=j.id AND d.state='pending'
					AND d.scheduled_at<=clock_timestamp() AND ((d.reason='continuation' AND d.attempts=0)
						OR (d.reason IN ('network_failure','http_deadline') AND d.attempts=1 AND d.status=0))`, predecessor, id); err != nil {
					t.Fatal(err)
				}
			}
			rollbackRetry := inconsistent && state == "retryable" && attempt == 1 && pages.Load() == 1
			if rollbackRetry {
				if _, err := f.db.ExecContext(ctx, `UPDATE river_job SET state='available'
					WHERE id=? AND state='retryable' AND attempt=1 AND scheduled_at<=clock_timestamp()`, id); err != nil {
					t.Fatal(err)
				}
			}
			if state == "available" || state == "scheduled" || state == "running" || rollbackRetry {
				select {
				case <-ctx.Done():
					t.Fatalf("artist job %d stuck in %s", id, state)
				case <-tick.C:
				}
				continue
			}
			if (id == first || inconsistent) && state == "completed" && (attempt == 1 || inconsistent && attempt == 2) && next > 0 && next != id {
				predecessor, id = id, next
				continue
			}
			if state != want || attempt != 1 || id == first || (next != 0) != retry {
				t.Fatalf("artist job %d: state=%s attempt=%d successor=%d want=%s", id, state, attempt, next, want)
			}
			return id
		}
	}
	var terminal int64
	wantLookups := 1
	wantFact := ""
	extraJobs := 0
	if inconsistent {
		terminal = run(first, 0, "cancelled", false)
		// The second attempt replays page 1 without a send. Each of the
		// three pages needs its own job, in addition to search and lookup.
		extraJobs = 3
		var clean bool
		if err := f.db.NewRaw(`SELECT last_value=3
			AND NOT EXISTS (SELECT FROM artist_discography_checkpoint WHERE artist_mbid=?)
			AND NOT EXISTS (SELECT FROM provider_artist_discography WHERE artist_mbid=?)
			AND NOT EXISTS (SELECT FROM matching_fallback_stage_fact WHERE run_id=? AND stage_index=?)
			FROM checkpoint_writes`, artist, artist, f.runID, last).Scan(ctx, &clean); err != nil || !clean || pages.Load() != 3 {
			t.Fatalf("inconsistent walk: clean=%t requests=%d err=%v", clean, pages.Load(), err)
		}
	} else if status == http.StatusOK {
		previous := run(first, 0, "completed", true)
		// River can make a future retry available in its look-ahead window.
		// Restart with both durable deadlines intact, even in that state.
		var retryID int64
		var retryAt time.Time
		if err := f.db.NewRaw(`SELECT n.id,GREATEST(n.scheduled_at,lookup.scheduled_at) FROM provider_musicbrainz_delivery search
			JOIN provider_musicbrainz_delivery lookup ON lookup.obligation=search.obligation
			JOIN river_job j ON (j.metadata->>'mb_successor')::bigint=lookup.job_id
			JOIN river_job n ON n.id=lookup.job_id AND n.args=j.args AND n.kind=j.kind AND n.queue=j.queue
			WHERE search.job_id=? AND search.attempts=1 AND search.state='complete'
			AND j.id=? AND j.state='completed' AND j.attempt=1 AND lookup.attempts=1 AND lookup.state='pending' AND lookup.status=0
			AND n.state IN ('scheduled','available') AND n.attempt=0 AND n.metadata->>'mb_scope'=lookup.obligation
			AND lookup.scheduled_at IS NOT NULL
			AND NOT EXISTS (SELECT FROM matching_fallback_stage_fact WHERE run_id=? AND stage_index=?)
			AND NOT EXISTS (SELECT FROM incoming_match_evaluation WHERE target_run_id=?)`,
			first, previous, f.runID, last, f.runID).Scan(ctx, &retryID, &retryAt); err != nil || retryID == previous {
			t.Fatalf("artist search checkpoint or pending lookup missing before restart: %v", err)
		}
		terminal = run(retryID, previous, "completed", false)
		var onTime bool
		if err := f.db.NewRaw(`SELECT attempted_at>=? FROM river_job WHERE id=?`, retryAt, terminal).Scan(ctx, &onTime); err != nil || !onTime {
			t.Fatalf("artist retry started before %s: %v", retryAt, err)
		}
		wantLookups++
		wantFact = mbcatalog.ArtistNotFit
	} else {
		terminal = run(first, 0, "cancelled", false)
	}
	var exact bool
	if err := f.db.NewRaw(`SELECT p.input->>'artist_job_id'=?::text
		AND (SELECT count(*) FROM river_job WHERE kind=?)=?
		AND EXISTS (SELECT FROM river_job root JOIN river_job final
			ON final.metadata->>'mb_scope'=root.metadata->>'mb_scope'
			WHERE root.id=? AND final.id=? AND final.metadata->>'mb_terminal'=final.state::text
			AND NOT EXISTS (SELECT FROM provider_musicbrainz_delivery WHERE obligation=final.metadata->>'mb_scope'))
		AND CASE WHEN fact.run_id IS NULL THEN '' ELSE fact.fact->'artist'->>'reason' END=?
		FROM matching_acquisition_phase p JOIN matching_acquisition a ON a.run_id=p.run_id AND a.revision=p.revision
		LEFT JOIN matching_fallback_stage_fact fact ON fact.run_id=p.run_id AND fact.stage_index=?
		WHERE p.run_id=?`, terminal, (persistence.FallbackArtistCatalogArgs{}).Kind(), 1+wantLookups+extraJobs,
		first, terminal, wantFact, last, f.runID).Scan(ctx, &exact); err != nil || !exact ||
		searches.Load() != 1 || int(lookups.Load()) != wantLookups {
		t.Fatalf("artist chain: job=%d searches=%d lookups=%d exact=%t err=%v", terminal, searches.Load(), lookups.Load(), exact, err)
	}
	wake()
	state := readQuiescedMatchingGraph(t, f)
	if status == http.StatusOK && !inconsistent {
		if state.Phase != persistence.MatchingAcquisitionCurrentFallbackCalculation {
			t.Fatalf("artist retry did not reach scoring: %+v", state)
		}
	} else if state.OperationState != "failed" {
		t.Fatalf("terminal artist status did not fail acquisition: %+v", state)
	}
	if pending, err := persistence.NewSourceInventoryRepository(f.db).ReadPendingCurrentRequests(ctx); err != nil || len(pending) != 0 {
		t.Fatalf("artist HTTP %d requested reconciliation: %+v %v", status, pending, err)
	}
	if outage, err := persistence.NewIncomingMatchCandidateRepository(f.db).CurrentMatchingMusicBrainzOutageFallback(ctx, f.admission.GroupID, 2); err != nil || outage != uuid.Nil {
		t.Fatalf("artist HTTP %d authorized Local: %s %v", status, outage, err)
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

func TestCurrentFallbackWakeSameAttemptNewStartFencesProgress(t *testing.T) {
	for _, pending := range []bool{false, true} {
		name := "dispatch"
		if pending {
			name = "wait"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := seedFallbackSQLRun(t, pending)
			ctx := f.ctx
			client := openScanEnqueueRiver(t, f.db)
			job := currentFallbackRunningJob(t, f)
			if _, err := f.db.NewRaw(`UPDATE river_job SET attempted_at=now() WHERE id=?`, job).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			handled, stale, err := f.repository.ClaimCurrentFallbackWake(ctx, f.runID, job, 1)
			if err != nil || !handled || stale == nil {
				t.Fatalf("claim old start: handled=%v delivery=%+v err=%v", handled, stale, err)
			}
			observed, readErr := f.repository.ReadCurrentFallbackReadiness(ctx, f.runID, service.RankCurrentFallbackReleases)
			var missing persistence.CurrentFallbackInputMissing
			if pending && (!errors.As(readErr, &missing) || !missing.Search) || !pending && readErr != nil {
				t.Fatalf("read readiness: missing=%+v err=%v", missing, readErr)
			}
			if _, err := f.db.NewRaw(`UPDATE river_job SET attempted_at=attempted_at+interval '1 second' WHERE id=?`, job).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			type state struct {
				Phase                                       string
				Revision                                    int64
				Registrations, Consumed, Dependencies, Jobs int
			}
			readState := func() state {
				t.Helper()
				var s state
				err := f.db.NewRaw(`SELECT current_phase AS phase, revision,
					(SELECT count(*) FROM matching_delivery WHERE run_id=?) AS registrations,
					(SELECT count(*) FROM matching_delivery WHERE run_id=? AND consumed_at IS NOT NULL) AS consumed,
					(SELECT count(*) FROM matching_provider_dependency WHERE parent_run_id=?) AS dependencies,
					(SELECT count(*) FROM river_job WHERE args=jsonb_build_object('operation_id',?::text)) AS jobs
					FROM matching_acquisition WHERE run_id=?`, f.runID, f.runID, f.runID, f.runID.String(), f.runID).Scan(ctx, &s)
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			apply := func(delivery persistence.CurrentFallbackCalculationDelivery) (bool, error) {
				if pending {
					return f.repository.WaitForCurrentFallbackInputs(ctx, client, f.runID, delivery, observed, missing, nil)
				}
				return f.repository.DispatchCurrentFallbackCalculationForDelivery(ctx, client, f.runID, delivery, observed)
			}
			before := readState()
			if changed, err := apply(*stale); changed || err != nil {
				t.Fatalf("stale start progressed: changed=%v err=%v", changed, err)
			}
			if after := readState(); after != before {
				t.Fatalf("stale progress left effects: before=%+v after=%+v", before, after)
			}
			// Until now only River changed: the previous run epoch was
			// still present, and could not by itself reject the stale worker.
			handled, fresh, err := f.repository.ClaimCurrentFallbackWake(ctx, f.runID, job, 1)
			if err != nil || !handled || fresh == nil || fresh.Claim.ExecutionEpoch <= stale.Claim.ExecutionEpoch {
				t.Fatalf("claim new start: handled=%v delivery=%+v err=%v", handled, fresh, err)
			}
			if !pending {
				changed, err := f.repository.DispatchCurrentFallbackCalculationForDelivery(ctx, failResumeAfterInsert{RiverInserter: client}, f.runID, *fresh, observed)
				if changed || !errors.Is(err, errResumeInsert) {
					t.Fatalf("injected insert failure: changed=%v err=%v", changed, err)
				}
				if after := readState(); after != before {
					t.Fatalf("failed dispatch did not roll back: before=%+v after=%+v", before, after)
				}
			}
			if changed, err := apply(*fresh); !changed || err != nil {
				t.Fatalf("fresh start did not progress: changed=%v err=%v", changed, err)
			}
		})
	}
}

type fallbackConsumptionRace struct {
	run func()
}

func (hook *fallbackConsumptionRace) BeforeQuery(ctx context.Context, event *bun.QueryEvent) context.Context {
	if hook.run != nil && strings.Contains(event.Query, "UPDATE matching_delivery SET consumed_at=") {
		run := hook.run
		hook.run = nil
		run()
	}
	return ctx
}

func (*fallbackConsumptionRace) AfterQuery(context.Context, *bun.QueryEvent) {}

func TestCurrentFallbackDispatchConcurrentConsumption(t *testing.T) {
	for _, tc := range []struct{ advance, commit bool }{{false, false}, {false, true}, {true, false}, {true, true}} {
		t.Run(fmt.Sprintf("advance=%t/commit=%t", tc.advance, tc.commit), func(t *testing.T) {
			t.Parallel()
			f := seedFallbackSQLRun(t, tc.advance)
			ctx := t.Context()
			job := currentFallbackRunningJob(t, f)
			_, claim, err := f.repository.ClaimCurrentFallbackWake(ctx, f.runID, job, 1)
			if err != nil || claim == nil {
				t.Fatalf("claim: %+v %v", claim, err)
			}
			if tc.advance {
				acceptFallbackFixtureSearch(t, f, persistence.NewProviderCacheRepository(f.db), 0, "", "")
			}
			ready, err := f.repository.ReadCurrentFallbackReadiness(ctx, f.runID, service.RankCurrentFallbackReleases)
			if err != nil {
				t.Fatal(err)
			}
			snapshot := func() string {
				t.Helper()
				var raw string
				err := f.db.NewRaw(`SELECT jsonb_build_array(to_jsonb(o),to_jsonb(r),to_jsonb(a),
					(SELECT count(*) FROM matching_acquisition_phase WHERE run_id=r.id),
					(SELECT count(*) FROM matching_delivery WHERE run_id=r.id),
					(SELECT count(*) FROM matching_fallback_request_registration WHERE run_id=r.id),
					(SELECT count(*) FROM matching_provider_dependency WHERE parent_run_id=r.id),
					(SELECT count(*) FROM operation WHERE provider_source_id=r.provider_source_id),
					(SELECT count(*) FROM river_job WHERE kind='provider_fetch_v1'),
					(SELECT count(*) FROM river_job WHERE args->>'operation_id'=o.id::text),
					(SELECT metadata FROM river_job WHERE id=?))::text FROM operation o
					JOIN matching_run r ON r.operation_id=o.id JOIN matching_acquisition a ON a.run_id=r.id
					WHERE r.id=?`, job, f.runID).Scan(ctx, &raw)
				if err != nil {
					t.Fatal(err)
				}
				return raw
			}
			before := snapshot()
			hook := &fallbackConsumptionRace{run: func() {
				writer, stop := context.WithTimeout(ctx, 2*time.Second)
				defer stop()
				tx, err := f.db.BeginTx(writer, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = tx.Rollback() }()
				var id int64
				if err := tx.NewRaw(`UPDATE matching_delivery SET consumed_at=now()
					WHERE run_id=? AND river_job_id=? AND consumed_at IS NULL RETURNING id`, f.runID, job).Scan(writer, &id); err != nil {
					t.Fatal(err)
				}
				if tc.commit {
					if err := tx.Commit(); err != nil {
						t.Fatal(err)
					}
				}
			}}
			repo := persistence.NewSetupManagerRepository(f.db.WithQueryHook(hook))
			client := openScanEnqueueRiver(t, f.db)
			var changed bool
			if tc.advance {
				if ready.NextStage == nil {
					t.Fatal("expected another mandatory search")
				}
				provider := currentFallbackProviderFixture{sourceID: f.sourceID, identity: f.identity, providerID: f.admission.Source.ProviderID}
				op, prepErr := mbcatalog.PrepareStage(ctx, provider, *ready.NextStage)
				if prepErr != nil {
					t.Fatal(prepErr)
				}
				child := persistence.MatchingProviderRequest{Operation: op, Args: service.ProviderFetchOperationArgs{OperationID: op.ID}}
				changed, err = repo.AdvanceCurrentFallbackSearchForDelivery(ctx, client, f.runID, *claim, ready, child)
				state := readQuiescedMatchingGraph(t, f)
				if !tc.commit && (state.Registrations != 2 || state.Dependencies != 2 || state.Deliveries != 2 || state.Jobs != 4) {
					t.Fatalf("expected exactly one next search and wake: %+v", state)
				}
			} else {
				changed, err = repo.DispatchCurrentFallbackCalculationForDelivery(ctx, client, f.runID, *claim, ready)
			}
			if hook.run != nil || err != nil || changed == tc.commit {
				t.Fatalf("intervened=%t changed=%t err=%v", hook.run == nil, changed, err)
			}
			if after := snapshot(); (after == before) != tc.commit {
				t.Fatalf("unexpected provisional dispatch state before=%s after=%s", before, after)
			}
		})
	}
}

func TestCurrentFallbackRecoveryDistinguishesMissingAndTerminal(t *testing.T) {
	t.Parallel()
	f := seedFallbackSQLRun(t, false)
	ctx := t.Context()
	client := openScanEnqueueRiver(t, f.db)
	job := currentFallbackRunningJob(t, f)
	_, claim, err := f.repository.ClaimCurrentFallbackWake(ctx, f.runID, job, 1)
	if err != nil || claim == nil {
		t.Fatalf("claim: %+v %v", claim, err)
	}
	ready, err := f.repository.ReadCurrentFallbackReadiness(ctx, f.runID, service.RankCurrentFallbackReleases)
	if err != nil {
		t.Fatal(err)
	}
	if changed, err := f.repository.DispatchCurrentFallbackCalculationForDelivery(ctx, client, f.runID, *claim, ready); !changed || err != nil {
		t.Fatalf("dispatch changed=%t err=%v", changed, err)
	}
	score := currentFallbackRunningJob(t, f)
	if delivery, err := f.repository.ClaimCurrentFallbackCalculationDelivery(ctx, f.runID, score, 1); err != nil || delivery == nil {
		t.Fatalf("claim interrupted calculation: %+v %v", delivery, err)
	}
	if _, err := f.db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, score); err != nil {
		t.Fatal(err)
	}
	recoverJob := func(id int64) {
		t.Helper()
		for range 2 {
			if err := f.repository.RecoverMatchingRuntimeForTerminalJob(ctx, client, id); err != nil {
				t.Fatal(err)
			}
		}
	}
	recoverJob(score)
	interrupted, err := f.repository.GetOperation(ctx, f.runID)
	if err != nil || interrupted == nil || interrupted.State != "failed" || interrupted.RiverJobID == nil || *interrupted.RiverJobID != score ||
		interrupted.SafeError == nil || *interrupted.SafeError != "Matching was interrupted before completion. Retry to evaluate the current inputs." {
		t.Fatalf("missing calculation did not settle as interrupted: %+v %v", interrupted, err)
	}
	retry, err := f.repository.RetryMatchingEvaluationOperationAndEnqueue(ctx, f.runID, client,
		persistence.MatchingEvaluationWakeArgs{OperationID: f.runID}, nil)
	if err != nil || retry == nil || retry.Attempt != interrupted.Attempt+1 || retry.RiverJobID == nil || retry.Stage != "waiting_provider" {
		t.Fatalf("explicit retry did not dispatch a wake: %+v %v", retry, err)
	}
	var retryTagged bool
	if err := f.db.NewRaw(`DELETE FROM river_job WHERE id=? RETURNING 'fallback_current_wait'=ANY(tags)`,
		*retry.RiverJobID).Scan(ctx, &retryTagged); err != nil || !retryTagged {
		t.Fatalf("explicit retry wake tag=%t err=%v", retryTagged, err)
	}
	recoverJob(*retry.RiverJobID)
	var replacement int64
	if err := f.db.NewRaw(`SELECT d.river_job_id FROM matching_delivery d
		JOIN matching_acquisition a ON a.run_id=d.run_id JOIN river_job j ON j.id=d.river_job_id
		JOIN matching_run r ON r.id=d.run_id AND r.current_river_job_id=d.river_job_id
		WHERE d.run_id=? AND d.consumed_at IS NULL AND a.current_phase=? AND r.state='waiting_provider'
		AND j.kind='matching_evaluation_v1' AND 'fallback_current_wait'=ANY(j.tags)`,
		f.runID, persistence.MatchingAcquisitionCurrentFallbackWait).Scan(ctx, &replacement); err != nil {
		t.Fatalf("missing dispatcher wake was not replaced: %v", err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, replacement); err != nil {
		t.Fatal(err)
	}
	recoverJob(replacement)
	var failed bool
	if err := f.db.NewRaw(`SELECT state='failed' AND river_job_id=? AND NOT EXISTS (
		SELECT 1 FROM matching_delivery WHERE run_id=? AND consumed_at IS NULL)
		FROM operation WHERE id=?`, replacement, f.runID, f.runID).Scan(ctx, &failed); err != nil || !failed {
		t.Fatalf("discarded wake received another attempt: failed=%t err=%v", failed, err)
	}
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
	provider := currentFallbackProviderFixture{sourceID: f.sourceID, identity: f.identity, providerID: admission.Source.ProviderID}
	acquisition := service.NewMatchingAcquisitionService(f.repository, provider, client)
	wake := currentFallbackRunningJob(t, f)
	var tagged bool
	if err := f.db.NewRaw(`SELECT 'fallback_current_wait'=ANY(tags) FROM river_job WHERE id=?`, wake).Scan(ctx, &tagged); err != nil || !tagged {
		t.Fatalf("initial fallback wake tag=%t err=%v", tagged, err)
	}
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

	// The fixture admitted an explicit run at generation zero. ACK the first
	// request and age its clock against the same SQL time used at admission.
	inventory := persistence.NewSourceInventoryRepository(f.db)
	if _, err := f.db.NewRaw(`WITH corrected AS (
		UPDATE incoming_group SET manual=true WHERE id=? RETURNING id
	), returned AS (
		INSERT INTO incoming_group_matching_authority(group_id,mode,revision)
		SELECT id,'automatic',2 FROM corrected RETURNING group_id
	) UPDATE incoming_matching_generation SET requested_generation=1
		WHERE group_id IN (SELECT group_id FROM returned)`, admission.GroupID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := inventory.AcknowledgeCurrentRequest(ctx, admission.GroupID, 1); err != nil {
		t.Fatal(err)
	}
	var tick time.Time
	if err := f.db.NewRaw(`UPDATE catalog_search_schedule SET first_seen_at=now()-interval '720 hours'
		WHERE group_id=? AND code='musicbrainz' RETURNING now()`, admission.GroupID).Scan(ctx, &tick); err != nil {
		t.Fatal(err)
	}
	cache := persistence.NewProviderCacheRepository(f.db)
	if err := cache.ScheduleIncomingCatalogSearch(ctx, "musicbrainz", &admission.Source, tick); err != nil {
		t.Fatal(err)
	}
	var pending bool
	if err := f.db.NewRaw(`SELECT EXISTS (SELECT FROM incoming_matching_reconcile_event
		WHERE reason='current' AND state='pending')`).Scan(ctx, &pending); err != nil || !pending {
		t.Fatalf("scheduled reconciliation wake pending=%t err=%v", pending, err)
	}
	requests, err := inventory.ReadPendingCurrentRequests(ctx)
	if err != nil || len(requests) != 1 || requests[0].GroupID != admission.GroupID ||
		requests[0].RequestedGeneration != 1 || requests[0].ReconciledGeneration != 1 ||
		requests[0].ScheduledCatalog != "musicbrainz" || requests[0].ScheduledSearchID == uuid.Nil || requests[0].ResumeScheduledLocal {
		t.Fatalf("expected one scheduled MusicBrainz search on the ACKed generation: %+v, %v", requests, err)
	}

	// The original reconciliation delivery is still claimed. A retry proposes
	// a fresh parent but must resolve to the run that consumed this token.
	admission.RequestGeneration = requests[0].RequestedGeneration
	admission.ScheduledSearchID = requests[0].ScheduledSearchID
	admit := func() persistence.AutomaticArtistMatchingAdmissionResult {
		t.Helper()
		id := uuid.New()
		admission.Parent = &persistence.Operation{ID: id, Kind: "matching_evaluation_v1", State: "queued", Stage: "queued", Attempt: 1}
		admission.ParentArgs = persistence.MatchingEvaluationWakeArgs{OperationID: id}
		got, err := f.repository.AdmitAutomaticFallbackMatchingRun(ctx, client, admission)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	scheduled := admit()
	if scheduled.AlreadyAdmitted || scheduled.OriginalRunID == f.runID || scheduled.OriginalRunID != admission.Parent.ID {
		t.Fatalf("expected a new scheduled run: %+v", scheduled)
	}
	f.runID = scheduled.OriginalRunID
	if retry := admit(); !retry.AlreadyAdmitted || retry.OriginalRunID != f.runID {
		t.Fatalf("scheduled replay did not reuse %s: %+v", f.runID, retry)
	}
	var priorities []int
	if err := f.db.NewRaw(`SELECT j.priority FROM matching_run_target t
		JOIN matching_delivery d ON d.run_id=t.run_id
		JOIN river_job j ON j.id=d.river_job_id
		WHERE t.group_id=? AND t.run_id=? AND t.reconciliation_generation=1 AND t.authority_revision=2`,
		admission.GroupID, f.runID).Scan(ctx, &priorities); err != nil || len(priorities) != 1 || priorities[0] != 4 {
		t.Fatalf("expected one scheduled wake with priority 4, got %v, %v", priorities, err)
	}
	wake = currentFallbackRunningJob(t, f)
	if handled, changed, err := acquisition.ContinueCurrentFallbackWake(ctx, f.runID, wake, 1); err != nil || !handled || !changed {
		t.Fatalf("scheduled no-query wake: handled=%t changed=%t err=%v", handled, changed, err)
	}
	score = currentFallbackRunningJob(t, f)
	if err := worker.Work(ctx, &river.Job[persistence.CurrentFallbackCalculationJobArgs]{
		JobRow: &rivertype.JobRow{ID: score, Attempt: 1}, Args: persistence.CurrentFallbackCalculationJobArgs{OperationID: f.runID},
	}); err != nil {
		t.Fatal(err)
	}
	var accepted bool
	if err := f.db.NewRaw(`SELECT m.requested_generation=1 AND m.reconciled_generation=1
		AND (SELECT count(*) FROM matching_run_target WHERE group_id=m.group_id)=2
		AND s.last_success_at>=? AND s.retry_after IS NULL AND s.delivery_id IS NULL
		AND e.current_fallback_input->>'completion'='no_query'
		FROM incoming_matching_generation m
		JOIN catalog_search_schedule s ON s.group_id=m.group_id AND s.run_id=m.current_run_id
		JOIN incoming_match_evaluation e ON e.group_id=m.group_id AND e.target_run_id=s.run_id
		WHERE m.group_id=? AND s.code='musicbrainz' AND s.run_id=?`,
		tick, admission.GroupID, f.runID).Scan(ctx, &accepted); err != nil || !accepted {
		t.Fatalf("scheduled no-query run %s did not advance the clock on generation 1: %v", f.runID, err)
	}
}
