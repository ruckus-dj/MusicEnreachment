//go:build integration

package persistence_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/jobs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestMatchingManualSelectedEditionRecordingRecoveryPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	fixture := newIncomingMatchFixture(t, ctx, db)
	client := openScanEnqueueRiver(t, db)
	repository := persistence.NewIncomingMatchCandidateRepository(db).WithRiverInserter(client)
	setup := persistence.NewSetupManagerRepository(db)
	evaluation := fixture.evaluation(nil)
	if err := repository.Replace(ctx, evaluation); err != nil {
		t.Fatal(err)
	}
	header, _ := mustIncomingMatchResult(t, ctx, repository, fixture.group.ID)
	group, revision, release := fixture.group.ID, header.EvaluationRevision, fixture.releaseID
	check := func(want string, prepare bool, wantIDs ...string) {
		t.Helper()
		result, err := repository.MatchingManualRecordingData(ctx, group, revision, release, prepare)
		if err != nil || result.State != want || !slices.Equal(result.MissingRecordingIDs, wantIDs) {
			t.Fatalf("prepare=%v, got %+v err=%v, want %s %v", prepare, result, err, want, wantIDs)
		}
	}
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	type request struct {
		ID       uuid.UUID
		RiverID  int64
		CacheKey string
		Forced   bool
	}
	requests := func(want int) []request {
		t.Helper()
		var found []request
		err := db.NewRaw(`SELECT op.id, job.id AS river_id, op.provider_cache_key AS cache_key, op.provider_explicit_refresh AS forced
			FROM operation op JOIN river_job job ON job.id=op.river_job_id
			WHERE job.kind='provider_fetch_v1' ORDER BY job.id`).Scan(ctx, &found)
		if err != nil || len(found) != want {
			t.Fatalf("got %+v provider requests, want %d: %v", found, want, err)
		}
		return found
	}
	const recording = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	const recordingKey = "recording-lookup:" + recording
	payload := json.RawMessage(`{"id":"` + recording + `","title":"Hydrated recording","artist-credit":[],"releases":[]}`)
	wirePaths := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case wirePaths <- r.URL.Path:
		default:
			t.Errorf("unexpected extra provider request: %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(payload)
	}))
	defer server.Close()
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL); err != nil {
		t.Fatal(err)
	}
	config, err := registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE provider_source SET endpoint=?,configuration_identity=? WHERE id=?`, server.URL+"/ws/2", config.Identity, fixture.source)

	// Provider-fenced evaluations are never authorized by this action.
	if _, err := repository.MatchingManualRecordingData(ctx, group, revision, release, true); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
		t.Fatalf("provider-fenced result admitted: %v", err)
	}
	runID := uuid.New()
	now := time.Now().UTC()
	if err := setup.CreateOperation(ctx, &persistence.Operation{
		ID: runID, Kind: "matching_evaluation_v1", State: "succeeded", Stage: "complete", InputSnapshot: json.RawMessage(`{}`), FinishedAt: &now,
	}); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO matching_run(id,operation_id,plan_admission_key,plan_digest,immutable_plan,
		grouping_revision,grouping_epoch,provider_source_id,provider_configuration_identity,state)
		VALUES (?,?,?,?,'{}',?,?,?,?,'succeeded')`, runID, runID, runID.String(), make([]byte, 32),
		fixture.groupingEpoch, fixture.groupingEpoch, fixture.source, config.Identity)
	digest := strings.Repeat("a", 64)
	witness, err := json.Marshal(persistence.CurrentFallbackInputV1{
		Completion: "exhausted", ActiveGroupRevision: fixture.group.Revision, TargetSHA256: digest, PlanSHA256: digest,
		ScoredStages: []persistence.CurrentFallbackScoredStageV1{
			{StageIndex: 0, RankedReleaseIDs: []string{}, StageFactSHA256: digest, RankInputsSHA256: digest, EffectiveGraphSHA256: digest},
			{StageIndex: 1, RankedReleaseIDs: []string{}, StageFactSHA256: digest, RankInputsSHA256: digest, EffectiveGraphSHA256: digest},
		},
		TerminalInventory: &persistence.CurrentFallbackInventoryV1{StageIndex: 1, ReleaseIDs: fixture.releaseKeys[:1]},
	})
	if err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE incoming_match_evaluation SET result_kind=?,calc_order=nextval('incoming_match_calculation_start_seq'),
		current_fallback_input=?::jsonb,fence_version=3,target_run_id=?,provider_fences=NULL,
		provider_snapshot_revision=NULL,cache_key=NULL,cache_revision=NULL,evaluation_evidence='{}'
		WHERE group_id=?`, persistence.MatchingFallbackCurrentResultKind, string(witness), runID, group)

	var outsidePeer uuid.UUID
	if err := db.NewRaw(`SELECT id FROM provider_release WHERE provider_id=? AND provider_key=?`, fixture.provider, fixture.releaseKeys[1]).Scan(ctx, &outsidePeer); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.MatchingManualRecordingData(ctx, group, revision, outsidePeer, true); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
		t.Fatalf("out-of-scope edition admitted: %v", err)
	}
	check("incomplete", false, recording)
	// A batch can outlive all but one of its missing targets. Polling a lost
	// manual delivery must not recreate it with fresh probe metadata.
	batch := persistence.MusicBrainzCatalogEntityArgs{
		SourceID: fixture.source, ConfigurationIdentity: config.Identity, EntityKind: "recording",
		MBID: fixture.releaseKeys[0], RecordingIDs: []string{recording, uuid.NewString()}, Manual: true,
	}
	inserted, err := client.Insert(ctx, batch, nil)
	if err != nil {
		t.Fatal(err)
	}
	check("pending", false, recording)
	exec(`DELETE FROM river_job WHERE id=?`, inserted.Job.ID)
	check("incomplete", false, recording)
	var pending int
	if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE queue=?`, persistence.MusicBrainzFetchQueue).Scan(ctx, &pending); err != nil || pending != 0 || len(wirePaths) != 0 {
		t.Fatalf("status after lost manual batch: jobs=%d GET=%d err=%v", pending, len(wirePaths), err)
	}
	t.Logf("status after lost manual batch: jobs=%d GET=%d", pending, len(wirePaths))
	t.Run("status does not take the source gate", func(t *testing.T) {
		holder, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = holder.Rollback() }()
		if _, err := holder.ExecContext(ctx, `SELECT pg_advisory_xact_lock(?,?)`, int32(0x4d545256), int32(4)); err != nil {
			t.Fatal(err)
		}
		readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		result, err := repository.MatchingManualRecordingData(readCtx, group, revision, release, false)
		if err != nil || result.State != "incomplete" || !slices.Equal(result.MissingRecordingIDs, []string{recording}) {
			t.Fatalf("read-only recording status with source gate held: got %+v err=%v", result, err)
		}
	})
	requests(0)
	exec(`UPDATE provider_source_entity SET complete=false WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`,
		fixture.source, fixture.releaseKeys[0])
	if _, err := repository.MatchingManualRecordingData(ctx, group, revision, release, true); !errors.Is(err, persistence.ErrMatchingManualRecordingLayout) {
		t.Fatalf("incomplete layout admitted: %v", err)
	}
	requests(0)
	exec(`UPDATE provider_source_entity SET complete=true WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`,
		fixture.source, fixture.releaseKeys[0])

	// A valid raw response alone is not a usable direct card.
	cache := persistence.NewProviderCacheRepository(db)
	ticket, err := cache.BeginRefresh(ctx, fixture.source, recordingKey, config.Identity)
	if err != nil {
		t.Fatal(err)
	}
	if err := cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{
		Ticket: ticket, FetchedAt: now, Payload: payload,
	}); err != nil {
		t.Fatal(err)
	}
	operations := service.NewOperationsWithRiver(setup, client)
	factory := service.NewProviderFactory(registry, nil, nil, server.Client(), nil)
	fetch := service.NewProviderFetchService(registry, factory, cache).WithDurableOperations(setup, client)
	independent, err := fetch.StartProviderOperation(ctx, "recording_lookup", recording, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	check("pending", true, recording)
	check("pending", true, recording)
	check("pending", false, recording)
	first := requests(1)[0]
	if first.CacheKey != recordingKey || first.ID != independent.ID || first.Forced {
		t.Fatalf("did not reuse the existing exact lookup: %+v", first)
	}
	exec(`UPDATE river_job SET created_at=now()-interval '31 minutes' WHERE id=?`, first.RiverID)
	check("incomplete", false, recording)
	if _, err := repository.MatchingManualRecordingData(ctx, group, revision, release, true); !errors.Is(err, persistence.ErrMatchingManualRecordingOverdue) {
		t.Fatalf("overdue active delivery must not be duplicated: %v", err)
	}
	requests(1)
	exec(`UPDATE operation SET state='succeeded', stage='complete', finished_at=now() WHERE id=?`, first.ID)
	exec(`UPDATE river_job SET state='completed', finalized_at=now() WHERE id=?`, first.RiverID)
	check("incomplete", false, recording) // A completed delivery isn't readiness.

	check("pending", true, recording)
	check("pending", true, recording)
	second := requests(2)[1]
	if first.ID == second.ID || second.CacheKey != first.CacheKey || !second.Forced {
		t.Fatalf("retry was not exact: first=%+v second=%+v", first, second)
	}
	// The production provider worker acquires the direct card despite the
	// pre-existing raw response, and never invokes the manual lookup picker.
	worker := jobs.NewProviderFetchWorker(fetch, operations)
	if err := worker.Work(ctx, &river.Job[service.ProviderFetchOperationArgs]{
		JobRow: &rivertype.JobRow{ID: second.RiverID, Attempt: 1, MaxAttempts: 3},
		Args:   service.ProviderFetchOperationArgs{OperationID: second.ID},
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case path := <-wirePaths:
		if wanted := fmt.Sprintf("/ws/2/recording/%s", recording); path != wanted {
			t.Fatalf("looked up %q, want %q", path, wanted)
		}
	default:
		t.Fatal("repair reused raw cache without a direct lookup")
	}
	select {
	case path := <-wirePaths:
		t.Fatalf("unexpected second provider request: %s", path)
	default:
	}
	check("ready", false)
	check("ready", true)
	requests(2)
	choices := []persistence.MatchingManualAssignment{
		{FileMemberID: fixture.memberA, ProviderTrackID: fixture.trackID, Medium: 1, Position: 1},
	}
	if preview, err := repository.PreviewMatchingManual(ctx, group, revision, release, choices); err != nil || preview.EvaluationRevision != revision {
		t.Fatalf("preview did not recover on the same evaluation: %+v err=%v", preview, err)
	}
	after, _ := mustIncomingMatchResult(t, ctx, repository, group)
	if after.EvaluationRevision != revision || after.ResultKind != persistence.MatchingFallbackCurrentResultKind || after.TargetRunID != runID {
		t.Fatalf("recovery replaced its fallback result: %+v", after)
	}
	exec(`UPDATE incoming_match_evaluation SET evaluation_revision=? WHERE group_id=?`, "superseded", group)
	for _, prepare := range []bool{false, true} {
		if _, err := repository.MatchingManualRecordingData(ctx, group, revision, release, prepare); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
			t.Fatalf("old revision survived replacement (prepare=%v): %v", prepare, err)
		}
	}
	requests(2)
}
