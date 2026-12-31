//go:build integration

package persistence_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestFallbackAcceptedReceiptIsStableAcrossDiscoverySQLPostgreSQL(t *testing.T) {
	t.Parallel()
	t.Run("recording hits", func(t *testing.T) {
		t.Parallel()
		testFallbackStageFactAcceptance(t, json.RawMessage(`{"created":"2026-10-12T00:00:00Z","count":2,"offset":0,"recordings":[
			{"id":"00000000-0000-4000-8000-000000000001","title":"Fallback Track","score":0,"releases":[
				{"id":"00000000-0000-4000-8000-000000000004"},{"id":"00000000-0000-4000-8000-000000000003"},
				{"id":"00000000-0000-4000-8000-000000000004"}]},
			{"id":"00000000-0000-4000-8000-000000000002","releases":[]}]}`), 2, 2)
	})
	t.Run("explicit empty", func(t *testing.T) {
		t.Parallel()
		testFallbackStageFactAcceptance(t, json.RawMessage(`{"count":0,"offset":0,"recordings":[]}`), 0, 0)
	})
	t.Run("more than one hundred nested editions", func(t *testing.T) {
		t.Parallel()
		releases := make([]string, 105)
		for i := range releases {
			releases[i] = fmt.Sprintf(`{"id":"00000000-0000-4000-8000-%012d"}`, i+1)
		}
		payload := fmt.Sprintf(`{"count":2,"offset":0,"recordings":[
			{"id":"10000000-0000-4000-8000-000000000001","score":0,"releases":[%s]},
			{"id":"10000000-0000-4000-8000-000000000002","releases":[]}]}`, strings.Join(releases, ","))
		testFallbackStageFactAcceptance(t, json.RawMessage(payload), 2, len(releases))
	})
	t.Run("direct lookup", testFallbackDirectReleaseReceipt)
}

func testFallbackDirectReleaseReceipt(t *testing.T) {
	const id = "10000000-0000-4000-8000-000000000001"
	for _, test := range []struct {
		name string
		hit  bool
	}{
		{name: "accepted release", hit: true},
		{name: "not found"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := seedFallbackSQLRun(t, true, map[string][]string{"RELEASEMBID": {id}})
			ctx := f.ctx
			op, err := f.repository.GetOperation(ctx, f.requestID)
			if err != nil || op == nil || op.RiverJobID == nil {
				t.Fatalf("read direct lookup delivery: op=%+v err=%v", op, err)
			}
			epoch, claimed, err := f.repository.ClaimProviderOperationDelivery(ctx, op.ID, op.Attempt, *op.RiverJobID)
			if err != nil || !claimed {
				t.Fatalf("claim direct lookup delivery: claimed=%t err=%v", claimed, err)
			}
			if _, err := f.db.NewRaw(`UPDATE operation SET state='running',stage='fetching_provider',started_at=now() WHERE id=?`, op.ID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			fence := persistence.ProviderDeliveryFence{
				OperationID: op.ID, Attempt: op.Attempt, RiverJobID: *op.RiverJobID, ExecutionEpoch: epoch,
			}
			cache := persistence.NewProviderCacheRepository(f.db)
			if receipt, direct, err := cache.ReplayAutomaticFallbackSearchReceipt(ctx, fence); err != nil || receipt != nil || !direct {
				t.Fatalf("unexecuted direct lookup: receipt=%+v direct=%t err=%v", receipt, direct, err)
			}
			ticket, err := cache.BeginRefresh(ctx, f.sourceID, f.cacheKey, f.identity)
			if err != nil {
				t.Fatal(err)
			}
			applyCtx, parent := holdProviderReceiptParent(t, f.db, f.runID)
			want := 0
			if test.hit {
				want = 1
				raw := json.RawMessage(`{"id":"` + id + `","title":"Album","media":[]}`)
				direct, err := musicbrainz.ProjectAcceptedLookup("release", id, raw)
				if err != nil {
					t.Fatal(err)
				}
				graph, err := service.NormalizeMusicBrainzReleaseLookup(direct)
				if err != nil {
					t.Fatal(err)
				}
				// The card writer has a repeatable-read snapshot. Commit the
				// unrelated progress after that snapshot to expose 40001,
				// and count attempts so a retry cannot hide the conflict.
				hook := &deliveryOptimisticHook{compete: func(context.Context) {
					if err := parent.Commit(); err != nil {
						t.Fatalf("commit concurrent parent progress: %v", err)
					}
				}}
				writer := persistence.NewProviderCacheRepository(f.db.WithQueryHook(hook))
				if err := writer.ApplySuccessfulResponse(applyCtx, persistence.ProviderSuccessfulResponse{
					Ticket: ticket, FetchedAt: time.Now(), Payload: raw, Graph: graph, Delivery: &fence,
				}); err != nil || hook.compete != nil || hook.reads != 1 {
					t.Fatalf("accept lookup without retrying parent progress: attempts=%d err=%v", hook.reads, err)
				}
			} else if err := cache.RecordMusicBrainzLookupIssue(applyCtx, ticket, &fence, persistence.MusicBrainzLookupIssue{
				Status: persistence.MusicBrainzLookupNotFound, ObservedAt: time.Now(),
			}); err != nil {
				t.Fatal(err)
			}
			_ = parent.Rollback()
			receipt, direct, err := cache.ReplayAutomaticFallbackSearchReceipt(ctx, fence)
			if err != nil || receipt == nil || !direct || receipt.CacheKey != "release-lookup:"+id {
				t.Fatalf("accepted direct lookup receipt: %+v direct=%t err=%v", receipt, direct, err)
			}
			fact, err := cache.GetMatchingFallbackStageFact(ctx, f.runID, 0)
			if err != nil || fact == nil || fact.Stage.Kind != "release_id" ||
				len(fact.Result.ReleaseIDs) != want || len(fact.Result.Hits) != want {
				t.Fatalf("accepted direct lookup fact: %+v err=%v", fact, err)
			}
		})
	}
}

func testFallbackStageFactAcceptance(t *testing.T, accepted json.RawMessage, hitCount, releaseCount int) {
	t.Helper()
	f := seedFallbackSQLRun(t, true)
	ctx := f.ctx
	acquisition, exists, err := f.repository.GetMatchingAcquisition(ctx, f.runID)
	if err != nil || !exists || len(acquisition.Intent.Targets) != 1 {
		t.Fatalf("read automatic fallback admission: exists=%v err=%v", exists, err)
	}
	captures, threshold, err := persistence.DecodeMatchingLayoutTarget(acquisition.Intent.LayoutTarget,
		acquisition.Intent.Targets[0].GroupID)
	if err != nil || threshold != 0.70 || len(captures) != 1 || captures[0].WorkID != acquisition.Intent.CapturedMembers[0].WorkID {
		t.Fatalf("admission did not freeze the layout source and threshold: captures=%d threshold=%g err=%v", len(captures), threshold, err)
	}
	cache := persistence.NewProviderCacheRepository(f.db)
	operation, err := f.repository.GetOperation(ctx, f.requestID)
	if err != nil || operation.RiverJobID == nil {
		t.Fatalf("read admitted provider operation: operation=%+v err=%v", operation, err)
	}
	epoch, claimed, err := f.repository.ClaimProviderOperationDelivery(ctx, operation.ID, operation.Attempt, *operation.RiverJobID)
	if err != nil || !claimed {
		t.Fatalf("claim admitted provider delivery: claimed=%v err=%v", claimed, err)
	}
	if _, err := f.db.NewRaw(`UPDATE operation SET state='running',stage='fetching_provider',started_at=now() WHERE id=?`, operation.ID).Exec(ctx); err != nil {
		t.Fatalf("start provider delivery: %v", err)
	}
	var providerID uuid.UUID
	if err := f.db.NewRaw(`SELECT provider_id FROM provider_source WHERE id=?`, f.sourceID).Scan(ctx, &providerID); err != nil {
		t.Fatal(err)
	}
	ticket := persistence.ProviderRefreshTicket{ProviderSourceID: f.sourceID, ProviderID: providerID, CacheKey: f.cacheKey, ConfigurationIdentity: f.identity}
	fence := persistence.ProviderDeliveryFence{OperationID: operation.ID, Attempt: operation.Attempt, RiverJobID: *operation.RiverJobID, ExecutionEpoch: epoch}
	fact, err := cache.GetMatchingFallbackStageFact(ctx, f.runID, 0)
	if err != nil || fact != nil {
		t.Fatalf("unexecuted stage returned a fact: %+v, %v", fact, err)
	}
	response := persistence.ProviderSuccessfulResponse{
		Ticket: ticket, FetchedAt: time.Date(2026, 10, 12, 0, 0, 0, 0, time.UTC), Payload: accepted,
		Graph: persistence.ProviderGraph{}, Delivery: &fence,
	}
	if hitCount == 0 {
		// A mismatched immutable registration must still roll back the
		// whole acceptance, including the provisional child result.
		flipRegistrationDigest := func() {
			t.Helper()
			if _, err := f.db.ExecContext(ctx, `UPDATE matching_fallback_request_registration
				SET input_sha256=set_byte(input_sha256,0,get_byte(input_sha256,0) # 1) WHERE request_id=?`, operation.ID); err != nil {
				t.Fatal(err)
			}
		}
		flipRegistrationDigest()
		if err := cache.ApplySuccessfulDiscovery(ctx, response); err == nil {
			t.Fatal("accepted a response with a mismatched request registration digest")
		}
		var clean bool
		if err := f.db.NewRaw(`SELECT provider_result_epoch IS NULL
			AND NOT EXISTS (SELECT 1 FROM matching_fallback_stage_fact WHERE run_id=?)
			AND NOT EXISTS (SELECT 1 FROM matching_fallback_search_receipt WHERE request_id=?)
			FROM operation WHERE id=?`, f.runID, operation.ID, operation.ID).Scan(ctx, &clean); err != nil || !clean {
			t.Fatalf("rejected authority left a provider result or receipt: clean=%t err=%v", clean, err)
		}
		flipRegistrationDigest()
	}
	applyCtx, parent := holdProviderReceiptParent(t, f.db, f.runID)
	if err := cache.ApplySuccessfulDiscovery(applyCtx, response); err != nil {
		t.Fatalf("accept provider response and capture receipt: %v", err)
	}
	_ = parent.Rollback()
	receipt, err := f.repository.GetMatchingFallbackSearchReceipt(ctx, f.runID, operation.ID)
	if err != nil || receipt == nil {
		t.Fatalf("read accepted receipt: receipt=%+v err=%v", receipt, err)
	}
	var plan policy.TypedFallbackQueryPlan
	if err := json.Unmarshal(acquisition.Intent.FallbackQueryPlan, &plan); err != nil {
		t.Fatal(err)
	}
	fact, err = cache.GetMatchingFallbackStageFact(ctx, f.runID, 0)
	if err != nil || fact == nil || fact.Stage != plan.Stages[0] || len(fact.Result.Hits) != hitCount ||
		fact.Result.Hits == nil || fact.Result.ReleaseIDs == nil || len(fact.Result.ReleaseIDs) != releaseCount {
		t.Fatalf("accepted logical search fact: %+v, %v", fact, err)
	}
	if hitCount > 0 {
		hit, withoutScore := fact.Result.Hits[0], fact.Result.Hits[1]
		if hit.Score == nil || *hit.Score != 0 || withoutScore.Score != nil || len(hit.ReleaseIDs) != releaseCount ||
			hit.ReleaseIDs[0] >= hit.ReleaseIDs[1] {
			t.Fatalf("search hit scores and associations were not normalized: %+v", fact)
		}
	}
	wantDigest := sha256.Sum256(receipt.Payload)
	if receipt.PayloadSHA256 != hex.EncodeToString(wantDigest[:]) || receipt.ExecutionEpoch != epoch {
		t.Fatalf("receipt is not bound to accepted response fence: %+v", receipt)
	}
	replayed, direct, err := cache.ReplayAutomaticFallbackSearchReceipt(ctx, fence)
	if err != nil || direct || replayed == nil || replayed.PayloadSHA256 != receipt.PayloadSHA256 || string(replayed.Payload) != string(receipt.Payload) {
		t.Fatalf("replay accepted receipt: replay=%+v err=%v", replayed, err)
	}

	if err := cache.ApplySuccessfulDiscovery(ctx, persistence.ProviderSuccessfulResponse{
		Ticket: ticket, FetchedAt: time.Date(2026, 10, 12, 0, 1, 0, 0, time.UTC),
		Payload: json.RawMessage(`{"created":"2026-10-12T00:01:00Z","count":0,"offset":0,"recordings":[]}`),
	}); err != nil {
		t.Fatalf("accept later discovery response: %v", err)
	}
	after, err := f.repository.GetMatchingFallbackSearchReceipt(ctx, f.runID, operation.ID)
	current, cacheErr := cache.GetCachedResponse(ctx, f.sourceID, f.cacheKey)
	if err != nil || cacheErr != nil || after == nil || current != nil || after.PayloadSHA256 != receipt.PayloadSHA256 ||
		after.CacheGeneration != receipt.CacheGeneration || string(after.Payload) != string(receipt.Payload) {
		t.Fatalf("later discovery changed the receipt or created shared cache: before=%+v after=%+v current=%+v err=%v cacheErr=%v", receipt, after, current, err, cacheErr)
	}
	saved, err := cache.GetMatchingFallbackStageFact(ctx, f.runID, 0)
	if err != nil || saved == nil || !reflect.DeepEqual(saved, fact) {
		t.Fatalf("later discovery changed the accepted fact: %+v, %v", saved, err)
	}
	if _, err := f.db.NewRaw(`UPDATE matching_fallback_stage_fact
		SET fact=jsonb_set(fact,'{stage,query}',to_jsonb('different query'::text))
		WHERE run_id=? AND stage_index=0`, f.runID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if replayed, _, err := cache.ReplayAutomaticFallbackSearchReceipt(ctx, fence); err == nil || replayed != nil {
		t.Fatalf("replayed a receipt whose logical stage fact had changed: %+v, %v", replayed, err)
	}
}

// Hold ordinary progress changes on the parent. Callers either keep them
// outstanding until acceptance commits or commit them inside an established
// repeatable-read snapshot. The deadline only bounds a lock regression.
func holdProviderReceiptParent(t *testing.T, db *bun.DB, runID uuid.UUID) (context.Context, bun.Tx) {
	t.Helper()
	parent, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = parent.Rollback() })
	for _, query := range []string{
		`UPDATE matching_run SET provider_wake_generation=provider_wake_generation+1 WHERE id=?`,
		`UPDATE matching_acquisition SET revision=revision+1 WHERE run_id=?`,
	} {
		if _, err := parent.ExecContext(t.Context(), query, runID); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	t.Cleanup(cancel)
	return ctx, parent
}

type fallbackSQLRun struct {
	ctx        context.Context
	db         *bun.DB
	repository *persistence.SetupManagerRepository
	runID      uuid.UUID
	requestID  uuid.UUID
	sourceID   uuid.UUID
	metadataID uuid.UUID
	cacheKey   string
	identity   string
	admission  persistence.AutomaticFallbackMatchingAdmission
}

const fallbackMusicBrainzURL = "https://musicbrainz.example"

// seedFallbackSQLRun establishes one real CURRENT metadata capture and group,
// dispatches and claims a real reconciliation job, then admits a durable
// fallback run through the repository. It does not run HTTP or workers.
func seedFallbackSQLRun(t *testing.T, withSearch bool, observed ...map[string][]string) fallbackSQLRun {
	t.Helper()
	return seedFallbackRun(t, withSearch, false, observed...)
}

func seedFallbackRun(t *testing.T, withSearch, current bool, observed ...map[string][]string) fallbackSQLRun {
	t.Helper()
	ctx := context.Background()
	db := testpostgres.OpenMigratedWithRiver(t)
	// Configure the target before creating the group. A later target change
	// would request another reconciliation and change the fixture's generation.
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", fallbackMusicBrainzURL); err != nil {
		t.Fatal(err)
	}
	config, err := registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	source, err := persistence.NewProviderCacheRepository(db).ResolveMusicBrainzSource(ctx, mbcatalog.Endpoint(config), config.Identity)
	if err != nil {
		t.Fatal(err)
	}
	identity := source.ConfigurationIdentity
	repository := persistence.NewSetupManagerRepository(db)
	inventory := persistence.NewSourceInventoryRepository(db)
	rootPath, err := filepath.Abs(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := createInventoryRoot(t, ctx, inventory, rootPath)
	if _, err := db.NewRaw(`UPDATE source_root SET inventory_path=?,scan_generation=1,status='available',last_successful_scan_at=now() WHERE id=?`, rootPath, root.ID).Exec(ctx); err != nil {
		t.Fatalf("establish current root inventory: %v", err)
	}
	scanID, analysisID := uuid.New(), uuid.New()
	for id, kind := range map[uuid.UUID]string{scanID: "scan_source", analysisID: "analyze_source"} {
		if _, err := db.NewRaw(`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at) VALUES (?,?, 'succeeded','complete','{}'::jsonb,now())`, id, kind).Exec(ctx); err != nil {
			t.Fatalf("seed completed %s provenance: %v", kind, err)
		}
	}
	location := insertAnalysisLocation(t, ctx, db, root.ID, "album/track-1.flac", 4096, probeMtime())
	workID, metadataID := uuid.New(), uuid.New()
	if _, err := db.NewRaw(`INSERT INTO source_analysis_work
		(id,location_id,current_location_id,source_root_id,configured_path,inventory_path,relative_path,size_bytes,mtime,origin_scan_operation_id)
		VALUES (?,?,?,?,?,?,?,?,?,?)`, workID, location.ID, location.ID, root.ID, rootPath, rootPath, location.RelativePath, location.SizeBytes, location.Mtime, scanID).Exec(ctx); err != nil {
		t.Fatalf("seed current source work: %v", err)
	}
	digest := sha256.Sum256(workID[:])
	tags := json.RawMessage(`{}`)
	var corrections any
	if withSearch {
		tags = json.RawMessage(`{"TITLE":["Raw track"],"ISRC":["USABC1200001"]}`)
		corrections = `{"version":1,"automatic":{"version":1,"entries":[
			{"key":"TITLE","index":0,"original":"Raw track","replacement":"Fallback Track"}
		]}}`
	}
	if len(observed) != 0 {
		tags, err = json.Marshal(observed[0])
		if err != nil {
			t.Fatal(err)
		}
		corrections = nil
	}
	if _, err := db.NewRaw(`INSERT INTO media_metadata_result(id,source_sha256,observed_tags,tag_encoding,provenance,observed_at,winning_result_id,applied_operation_id)
		VALUES (?,?,?::jsonb,?::jsonb,'{"source":"fixture"}'::jsonb,now(),?,?)`,
		metadataID, digest[:], string(tags), corrections, metadataID, analysisID).Exec(ctx); err != nil {
		t.Fatalf("seed current metadata result: %v", err)
	}
	if _, err := db.NewRaw(`INSERT INTO source_analysis_step(work_id,step,state,success_reuse_origin,success_metadata_result_id)
		VALUES (?,'metadata','succeeded','executed',?)`, workID, metadataID).Exec(ctx); err != nil {
		t.Fatalf("select current metadata result: %v", err)
	}
	grouping := persistence.NewIncomingGroupingRepository(db)
	if partial, err := grouping.CurrentCaptures(ctx); err != nil || len(partial) != 1 || partial[0].Ready {
		t.Fatalf("metadata without a successful SHA step must remain unready: %+v, %v", partial, err)
	}
	variantID := seedSuccessfulSHA(t, db, &persistence.SourceAnalysisWork{ID: workID, LocationID: location.ID, SizeBytes: location.SizeBytes})
	seedMatchingAudio(t, db, workID)
	captures, err := grouping.CurrentCaptures(ctx)
	if err != nil || len(captures) != 1 {
		t.Fatalf("read CURRENT metadata baseline: captures=%+v err=%v", captures, err)
	}
	capture := captures[0]
	if capture.WorkID != workID || !capture.VariantID.Equal(&variantID) || capture.LocationID != location.ID || !capture.Ready ||
		capture.CaptureAnalysisID == nil || *capture.CaptureAnalysisID != metadataID ||
		capture.MetadataWinner == nil || *capture.MetadataWinner != metadataID {
		t.Fatalf("fixture did not select CURRENT metadata for work %s: capture=%+v", workID, capture)
	}
	var groupID, eventID uuid.UUID
	var revision string
	var request int64
	if current {
		// Let the real grouping publisher establish A and its first request.
		if err := service.NewIncomingGroups(grouping).Refresh(ctx); err != nil {
			t.Fatal(err)
		}
		groups, err := grouping.List(ctx)
		if err != nil || len(groups) != 1 {
			t.Fatalf("initial fallback partition: %+v, %v", groups, err)
		}
		groupID, revision, request = groups[0].ID, groups[0].Revision, 1
		if err := db.NewRaw(`SELECT id FROM incoming_matching_reconcile_event WHERE reason='current' AND state='pending'`).Scan(ctx, &eventID); err != nil {
			t.Fatal(err)
		}
	} else {
		groupID, eventID, revision = uuid.New(), uuid.New(), "fallback-sql-contract"
		if _, err := db.NewRaw(`INSERT INTO incoming_group(id,revision,manual,diagnostics) VALUES (?,'fallback-sql-contract',false,'[]'::jsonb)`, groupID).Exec(ctx); err != nil {
			t.Fatalf("seed current incoming group: %v", err)
		}
		if _, err := db.NewRaw(`INSERT INTO incoming_group_member(group_id,variant_id,ready) VALUES (?,?,true)`, groupID, variantID).Exec(ctx); err != nil {
			t.Fatalf("seed current group member: %v", err)
		}
		if _, err := db.NewRaw(`INSERT INTO incoming_group_member_location(group_id,variant_id,source_root_id,location_id,configured_path,inventory_path,relative_path,size_bytes,mtime)
			VALUES (?,?,?,?,?,?,?,?,?)`, groupID, variantID, root.ID, location.ID, rootPath, rootPath, location.RelativePath, location.SizeBytes, location.Mtime).Exec(ctx); err != nil {
			t.Fatalf("seed current group location fence: %v", err)
		}
		if _, err := db.NewRaw(`UPDATE incoming_grouping_state SET needs_refresh=false WHERE singleton=true`).Exec(ctx); err != nil {
			t.Fatalf("mark current grouping fresh: %v", err)
		}
		if _, err := db.NewRaw(`INSERT INTO incoming_matching_reconcile_event(id,reason) VALUES (?,'startup')`, eventID).Exec(ctx); err != nil {
			t.Fatalf("seed pending reconciliation event: %v", err)
		}
	}
	tagSets := []map[string][]string{{"TITLE": {"Fallback Track"}, "ISRC": {"USABC1200001"}}}
	if len(observed) != 0 {
		tagSets = observed
	}
	client := openScanEnqueueRiver(t, db)
	if err := inventory.DispatchPendingMatchingReconciliations(ctx, client); err != nil {
		t.Fatalf("register real reconciliation delivery: %v", err)
	}
	event, err := inventory.GetIncomingMatchingReconciliationEvent(ctx, eventID)
	if err != nil || event == nil || event.RegisteredJobID == nil {
		t.Fatalf("read registered reconciliation event: event=%+v err=%v", event, err)
	}
	epoch, claimed, err := inventory.ClaimIncomingMatchingReconciliationDelivery(ctx, eventID, *event.RegisteredJobID, 1)
	if err != nil || !claimed {
		t.Fatalf("claim real reconciliation delivery: claimed=%v err=%v", claimed, err)
	}

	plan := policy.TypedFallbackQueryPlan{SchemaVersion: policy.TypedFallbackQueryPlanVersion, Stages: []policy.TypedFallbackQueryStage{}}
	var providerRequest persistence.MatchingProviderRequest
	var requestID uuid.UUID
	var cacheKey string
	if withSearch {
		planned, artistBearing := policy.PlanFallbackQueries(tagSets)
		if artistBearing || len(planned.Stages) == 0 {
			t.Fatalf("fallback fixture did not produce an edition-first search plan: plan=%+v artistBearing=%v", planned, artistBearing)
		}
		plan = policy.TypedFallbackQueryPlan{SchemaVersion: planned.SchemaVersion, Stages: planned.Stages}
		stage := plan.Stages[0]
		kind, prefix, ok := policy.ProviderKindForFallbackStage(stage.Kind)
		if !ok {
			t.Fatalf("fallback stage %q has no provider mapping", stage.Kind)
		}
		cacheKey = fmt.Sprintf("%s:0:10:%s", prefix, stage.Query)
		input, err := json.Marshal(struct {
			SchemaVersion int    `json:"schema_version"`
			Query         string `json:"query"`
			Offset        int    `json:"offset"`
			Limit         int    `json:"limit"`
		}{1, stage.Query, 0, 10})
		if err != nil {
			t.Fatal(err)
		}
		if kind == "provider_release_lookup" {
			cacheKey = prefix + ":" + stage.Query
			input = json.RawMessage(fmt.Sprintf(`{"schema_version":1,"mbid":%q}`, stage.Query))
		}
		requestID = uuid.New()
		providerID, sourceID, providerIdentity := source.ProviderID, source.ID, identity
		providerOperation := &persistence.Operation{ID: requestID, Kind: kind, State: "queued", Stage: "queued", InputSnapshot: input,
			ProviderSourceID: &sourceID, ProviderID: &providerID, ProviderConfigurationIdentity: &providerIdentity,
			ProviderEndpoint: source.Endpoint, ProviderCacheKey: &cacheKey, Attempt: 1}
		providerRequest = persistence.MatchingProviderRequest{Operation: providerOperation, Args: service.ProviderFetchOperationArgs{OperationID: requestID}}
	}
	runID := uuid.New()
	parent := &persistence.Operation{ID: runID, Kind: "matching_evaluation_v1", State: "queued", Stage: "queued", InputSnapshot: json.RawMessage(`{}`), Attempt: 1}
	admission := persistence.AutomaticFallbackMatchingAdmission{
		Parent: parent, ParentArgs: persistence.MatchingEvaluationWakeArgs{OperationID: runID}, Provider: providerRequest,
		Source:  persistence.AutomaticFallbackProviderSource{ID: source.ID, ProviderID: source.ProviderID, Endpoint: source.Endpoint, ConfigurationIdentity: identity},
		GroupID: groupID, ExpectedGroupRevision: revision, Plan: plan, RequestGeneration: request,
		EventID: eventID, EventRiverJobID: *event.RegisteredJobID, EventRiverAttempt: 1, EventDeliveryEpoch: epoch,
	}
	admitted, err := repository.AdmitAutomaticFallbackMatchingRun(ctx, client, admission)
	if err != nil || admitted.AlreadyAdmitted || admitted.Operation == nil {
		t.Fatalf("admit durable fallback SQL fixture: result=%+v err=%v", admitted, err)
	}
	if current {
		if err := inventory.AcknowledgeCurrentRequest(ctx, groupID, request); err != nil {
			t.Fatal(err)
		}
		if done, err := inventory.MarkIncomingMatchingReconciliationComplete(ctx, eventID, *event.RegisteredJobID, 1, epoch); err != nil || !done {
			t.Fatalf("complete initial reconciliation: %t, %v", done, err)
		}
	}
	return fallbackSQLRun{
		ctx: ctx, db: db, repository: repository, runID: runID, requestID: requestID,
		sourceID: source.ID, metadataID: metadataID, cacheKey: cacheKey, identity: identity, admission: admission,
	}
}
