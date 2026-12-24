//go:build integration

package persistence_test

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func currentFallbackReviewFixture(t *testing.T) (*bun.DB, *incomingMatchFixture, *persistence.IncomingMatchCandidateRepository, *persistence.IncomingMatchEvaluationHeader, uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	fixture := newIncomingMatchFixture(t, ctx, db)
	repository := persistence.NewIncomingMatchCandidateRepository(db)
	evaluation := fixture.evaluation(nil)
	if err := repository.Replace(ctx, evaluation); err != nil {
		t.Fatal(err)
	}
	result, _ := mustIncomingMatchResult(t, ctx, repository, fixture.group.ID)
	runID := uuid.New()
	now := time.Now().UTC()
	if err := persistence.NewSetupManagerRepository(db).CreateOperation(ctx, &persistence.Operation{
		ID: runID, Kind: "matching_evaluation_v1", State: "succeeded", Stage: "complete", InputSnapshot: json.RawMessage(`{}`), FinishedAt: &now,
	}); err != nil {
		t.Fatal(err)
	}
	exec := currentFallbackReviewExec(t, db)
	exec(`INSERT INTO matching_run(id,operation_id,plan_admission_key,plan_digest,immutable_plan,
		grouping_revision,grouping_epoch,provider_source_id,provider_configuration_identity,state)
		VALUES (?,?,?,?,'{}',?,?,?,?,'succeeded')`, runID, runID, runID.String(), make([]byte, 32),
		fixture.groupingEpoch, fixture.groupingEpoch, fixture.source, evaluation.Provider.ConfigurationIdentity)
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES
		('musicbrainz_mode','self-hosted'),('musicbrainz_base_url','https://musicbrainz.example')
		ON CONFLICT(setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`)
	exec(`DELETE FROM provider_response_cache WHERE provider_source_id=?`, fixture.source)
	return db, fixture, repository, result, runID
}

func currentFallbackReviewExec(t *testing.T, db *bun.DB) func(string, ...any) {
	t.Helper()
	return func(statement string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), statement, args...); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCurrentFallbackTerminalInventoryIsManualOnlyPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, fixture, repository, result, runID := currentFallbackReviewFixture(t)
	exec := currentFallbackReviewExec(t, db)
	digest := strings.Repeat("a", 64)
	witness := persistence.CurrentFallbackInputV1{
		Completion: "exhausted", ActiveGroupRevision: fixture.group.Revision, TargetSHA256: digest, PlanSHA256: digest,
		ScoredStages: []persistence.CurrentFallbackScoredStageV1{
			{StageIndex: 0, RankedReleaseIDs: fixture.releaseKeys[1:], StageFactSHA256: digest, RankInputsSHA256: digest, EffectiveGraphSHA256: digest},
			{StageIndex: 1, RankedReleaseIDs: []string{}, StageFactSHA256: digest, RankInputsSHA256: digest, EffectiveGraphSHA256: digest},
		},
		TerminalInventory: &persistence.CurrentFallbackInventoryV1{StageIndex: 1, ReleaseIDs: fixture.releaseKeys[:1]},
	}
	raw, err := json.Marshal(witness)
	if err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE incoming_match_evaluation SET result_kind=?,calc_order=nextval('incoming_match_calculation_start_seq'),
		current_fallback_input=?::jsonb,fence_version=3,target_run_id=?,provider_fences=NULL,
		provider_snapshot_revision=NULL,cache_key=NULL,cache_revision=NULL,evaluation_evidence='{"fallback_full_edition":false}'
		WHERE group_id=?`, persistence.MatchingFallbackCurrentResultKind, string(raw), runID, fixture.group.ID)
	review, err := service.NewMatchingReviewService(repository).Get(ctx, fixture.group.ID)
	if err != nil || !review.Evaluated || !review.ProposalAvailable || review.AutomaticAssignment != nil ||
		len(review.Candidates) != 0 || len(review.Releases) != 1 || review.Releases[0].ProviderReleaseID != fixture.releaseID ||
		len(review.Releases[0].Positions) != 1 || review.Releases[0].Positions[0].TrackID != fixture.trackID {
		t.Fatalf("want live, unscored terminal inventory without card lookups: %+v err=%v", review, err)
	}
	if outcome, err := persistence.NewSetupManagerRepository(db).MaterializeCurrentArtistOperationForTest(
		ctx, runID, fixture.group.ID, persistence.MatchingFallbackCurrentResultKind, result.EvaluationRevision,
	); err != nil || outcome != "review_required" {
		t.Fatalf("terminal alternatives must not grant automatic apply: %q, %v", outcome, err)
	}
	choices := []persistence.MatchingManualAssignment{
		{FileMemberID: fixture.memberA, ProviderTrackID: fixture.trackID, Medium: 1, Position: 1},
	}
	var rankedPeer uuid.UUID
	if err := db.NewRaw(`SELECT id FROM provider_release WHERE provider_id=? AND provider_key=?`, fixture.provider, fixture.releaseKeys[1]).Scan(ctx, &rankedPeer); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.PreviewMatchingManual(ctx, fixture.group.ID, result.EvaluationRevision, rankedPeer, nil); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
		t.Fatalf("a rank-only earlier edition must not become a manual choice: %v", err)
	}
	if _, err := repository.PreviewMatchingManual(ctx, fixture.group.ID, result.EvaluationRevision, fixture.releaseID, choices); !errors.Is(err, persistence.ErrMatchingManualSelectedEditionNotReady) {
		t.Fatalf("missing chosen recording card must request selected-edition hydration: %v", err)
	}
	saveFallbackReviewDirectCard(t, db, fixture)
	preview, err := repository.PreviewMatchingManual(ctx, fixture.group.ID, result.EvaluationRevision, fixture.releaseID, choices)
	if err != nil || len(preview.OmittedMemberIDs) != 1 || preview.OmittedMemberIDs[0] != fixture.memberB {
		t.Fatalf("chosen terminal edition preview: %+v err=%v", preview, err)
	}
	confirmed, err := repository.ConfirmMatchingManual(ctx, fixture.group.ID, result.EvaluationRevision, fixture.releaseID, choices, preview.PreviewDigest, uuid.New())
	if err != nil || len(confirmed.ConfirmedSources) != 1 || confirmed.ConfirmedSources[0].FileMemberID != fixture.memberA {
		t.Fatalf("one hydrated terminal choice should confirm without the whole inventory: %+v err=%v", confirmed, err)
	}
}

func saveFallbackReviewDirectCard(t *testing.T, db *bun.DB, fixture *incomingMatchFixture) {
	t.Helper()
	exec := currentFallbackReviewExec(t, db)
	exec(`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,fields,field_evidence,authority,fetch_order,complete)
		VALUES (?,?,'recording','dddddddd-dddd-4ddd-8ddd-dddddddddddd','Hydrated Recording',
			'{"title":"Hydrated Recording","artist-credit":[]}',
			'{"__direct_recording_lookup":{"authority":3,"fetch_order":2},"artist-credit":{"authority":3,"fetch_order":2},
			"name":{"authority":3,"fetch_order":2},"title":{"authority":3,"fetch_order":2}}',3,2,true)
		ON CONFLICT (provider_source_id,entity_kind,provider_key)
		DO UPDATE SET name=EXCLUDED.name,fields=EXCLUDED.fields,field_evidence=EXCLUDED.field_evidence,complete=true`,
		fixture.source, fixture.provider)
}

func TestCurrentFallbackReviewScoresOnlyVisibleSelectionFromItsAcceptedStagePostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, fixture, repository, header, runID := currentFallbackReviewFixture(t)
	exec := currentFallbackReviewExec(t, db)
	encode := func(value any) string {
		t.Helper()
		wire, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(wire)
	}
	// Scope this result to one ready file and make the terminal alternative a
	// real edition with its own position, but no direct recording card.
	exec(`DELETE FROM incoming_group_member WHERE group_id=? AND variant_id=?`, fixture.group.ID, fixture.memberB)
	exec(`DELETE FROM incoming_match_evaluation_member WHERE group_id=? AND file_member_id=?`, fixture.group.ID, fixture.memberB)
	selected, alternative := fixture.releaseKeys[0], fixture.releaseKeys[1]
	const recording = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	const alternativeRecording = "aaaaaaab-dddd-4ddd-8ddd-dddddddddddd"
	payload := json.RawMessage(`{"id":"` + alternative + `","title":"Unranked edition","artist-credit":[],"media":[{"position":1,
		"track-count":1,"track-offset":0,"tracks":[{"id":"aaaaaaac-bbbb-4bbb-8bbb-bbbbbbbbbbbb","position":1,"title":"Alternative position","number":"1",
		"recording":{"id":"` + alternativeRecording + `","title":"Alternative embedded"}}]}]}`)
	graph, err := service.NormalizeMusicBrainzReleaseLookup(musicbrainz.LookupResult{Entity: musicbrainz.Entity{Raw: payload}})
	if err != nil {
		t.Fatal(err)
	}
	cache := persistence.NewProviderCacheRepository(db)
	ticket, err := cache.BeginRefresh(ctx, fixture.source, "release-lookup:"+alternative, header.ProviderConfigurationIdentity)
	if err != nil {
		t.Fatal(err)
	}
	if err := cache.ApplySuccessfulResponse(ctx, persistence.ProviderSuccessfulResponse{Ticket: ticket, FetchedAt: time.Now().UTC(), Payload: payload, Graph: graph}); err != nil {
		t.Fatal(err)
	}
	exec(`DELETE FROM provider_response_cache WHERE provider_source_id=?`, fixture.source)
	stage := 1
	digest := strings.Repeat("a", 64)
	witness := persistence.CurrentFallbackInputV1{
		Completion: "exhausted", ActiveGroupRevision: fixture.group.Revision, TargetSHA256: digest, PlanSHA256: digest,
		SelectedStageIndex: &stage, TerminalInventory: &persistence.CurrentFallbackInventoryV1{StageIndex: stage, ReleaseIDs: fixture.releaseKeys},
		ScoredStages: []persistence.CurrentFallbackScoredStageV1{
			{StageIndex: 0, RankedReleaseIDs: []string{alternative}, StageFactSHA256: digest, RankInputsSHA256: digest, EffectiveGraphSHA256: digest},
			{StageIndex: 1, RankedReleaseIDs: fixture.releaseKeys, StageFactSHA256: digest, RankInputsSHA256: digest, EffectiveGraphSHA256: digest},
		},
	}
	decision := service.MatchingEvaluationDecision{
		Version: 1, GroupID: fixture.group.ID, Outcome: service.MatchingDecisionOutcomeUnique,
		SelectedRelease: &service.MatchingDecisionSelectedRelease{ProviderReleaseID: fixture.releaseID, ProviderReleaseKey: selected},
		Assignments:     []service.MatchingDecisionAssignment{{FileMemberID: fixture.memberA, ProviderTrackID: fixture.trackID, Medium: 1, Position: 1}},
	}
	exec(`UPDATE incoming_match_evaluation SET result_kind=?,calc_order=nextval('incoming_match_calculation_start_seq'),
		current_fallback_input=?::jsonb,fence_version=3,target_run_id=?,provider_fences=NULL,
		provider_snapshot_revision=NULL,cache_key=NULL,cache_revision=NULL,evaluation_evidence=?::jsonb
		WHERE group_id=?`, persistence.MatchingFallbackCurrentResultKind, encode(witness), runID,
		encode(map[string]any{"fallback_full_edition": false, "evaluation_decision": decision}), fixture.group.ID)
	earlier, chosen, other := 19.0, 73.0, 100.0
	for index, fact := range []persistence.MatchingFallbackStageFact{
		{Stage: policy.TypedFallbackQueryStage{Kind: "album", Query: "earlier album", Limit: 10},
			Result: persistence.MatchingFallbackUniverse{Version: 1, Kind: "provider_release_search", ReleaseIDs: []string{alternative},
				Hits: []persistence.MatchingFallbackUniverseHit{{ID: alternative, Score: &earlier, ReleaseIDs: []string{alternative}}}}},
		{Stage: policy.TypedFallbackQueryStage{Kind: "track", Query: "selected recording", Limit: 10},
			Result: persistence.MatchingFallbackUniverse{Version: 1, Kind: "provider_recording_search", ReleaseIDs: fixture.releaseKeys,
				Hits: []persistence.MatchingFallbackUniverseHit{
					{ID: recording, Score: &chosen, ReleaseIDs: []string{selected}},
					{ID: alternativeRecording, Score: &other, ReleaseIDs: []string{alternative}},
				}}},
	} {
		exec(`INSERT INTO matching_fallback_stage_fact(run_id,stage_index,fact) VALUES (?,?,?::jsonb)`, runID, index, encode(fact))
	}
	reader := service.NewMatchingReviewService(repository)
	before, err := reader.Get(ctx, fixture.group.ID)
	if err != nil || !before.ProposalAvailable || len(before.Releases) != 2 || before.AutomaticAssignment == nil || len(before.Candidates) != 0 {
		t.Fatalf("missing selected recording facts must not hide layouts: %+v err=%v", before, err)
	}
	saveFallbackReviewDirectCard(t, db, fixture)
	scored, err := reader.Get(ctx, fixture.group.ID)
	if err != nil || !scored.ProposalAvailable || len(scored.Releases) != 2 || len(scored.Candidates) != 1 ||
		scored.Candidates[0].ReleaseID != fixture.releaseID || len(scored.Candidates[0].Positions) != 1 ||
		scored.Candidates[0].Positions[0].AssignmentConfidence == nil || len(scored.Candidates[0].Edges) != 1 {
		t.Fatalf("want confidence for only the eligible ranked edition: %+v err=%v", scored, err)
	}
	checkEdge := func(review service.MatchingReview, sourceTitle, releaseTitle string) {
		t.Helper()
		var edge struct {
			Assignment matching.MatchingScoreInput `json:"assignment_profile_input"`
		}
		if err := json.Unmarshal(review.Candidates[0].Edges[0], &edge); err != nil {
			t.Fatal(err)
		}
		if edge.Assignment.RecordingMusicBrainzScore != nil ||
			edge.Assignment.ReleaseMusicBrainzScore != nil || !reflect.DeepEqual(edge.Assignment.ReleaseTitle.Candidate, []string{releaseTitle}) ||
			!reflect.DeepEqual(edge.Assignment.ReleaseTitle.Source, []string{sourceTitle}) {
			t.Fatalf("confidence borrowed another stage or missed current edition values: %+v", edge)
		}
	}
	checkEdge(scored, "Fixture Album", "Fixture Album")
	interposed := &interposedMatchingReviewReader{IncomingMatchCandidateRepository: repository, afterSnapshot: func() {
		exec(`UPDATE media_metadata_result SET observed_tags=jsonb_set(observed_tags,'{ALBUM}','["Updated source album"]')
			WHERE id=(SELECT success_metadata_result_id FROM source_analysis_step WHERE work_id=? AND step='metadata')`, fixture.workA)
		exec(`UPDATE provider_source_entity SET name='Updated live album',fields=jsonb_set(fields,'{title}','"Updated live album"')
			WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, fixture.source, selected)
	}}
	coherent, err := service.NewMatchingReviewService(interposed).Get(ctx, fixture.group.ID)
	if err != nil || interposed.additionalReads != 0 || !reflect.DeepEqual(scored, coherent) {
		t.Fatalf("review mixed a shifted graph into the detached snapshot: %+v reads=%d err=%v", coherent, interposed.additionalReads, err)
	}
	refreshed, err := reader.Get(ctx, fixture.group.ID)
	if err != nil || len(refreshed.Candidates) != 1 {
		t.Fatalf("review did not rescore fresh graph: %+v err=%v", refreshed, err)
	}
	checkEdge(refreshed, "Updated source album", "Updated live album")

	exec(`UPDATE provider_source_release_track SET position=1 WHERE provider_source_id=? AND track_id=?`, fixture.source, fixture.trackID)
	exec(`UPDATE provider_source_entity SET fields=jsonb_set(fields,'{normalized_tracks,0,position}','1')
		WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, fixture.source, selected)
	moved, err := reader.Get(ctx, fixture.group.ID)
	if err != nil || !moved.ProposalAvailable || len(moved.Releases) != 2 || moved.AutomaticAssignment != nil || len(moved.Candidates) != 0 {
		t.Fatalf("obsolete selection leaked into the updated manual layouts: %+v err=%v", moved, err)
	}
}
