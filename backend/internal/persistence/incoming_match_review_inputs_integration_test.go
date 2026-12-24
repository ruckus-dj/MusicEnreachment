//go:build integration

package persistence_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestMatchingReviewInputsUseCanonicalCreditsPostgreSQL(t *testing.T) {
	ctx := context.Background()
	db := testpostgres.OpenMigratedWithRiver(t)
	fixture := newIncomingMatchFixture(t, ctx, db, func(raw json.RawMessage) json.RawMessage {
		return json.RawMessage(strings.Replace(string(raw), `"name":"Fixture Artist","artist":`, `"artist":`, 1))
	})
	repo := persistence.NewIncomingMatchCandidateRepository(db)
	cache := persistence.NewProviderCacheRepository(db)
	evaluation := fixture.evaluation(nil)
	canonical, err := cache.GetCanonicalMusicBrainzMatchingSnapshot(ctx, evaluation.Provider.Endpoint,
		evaluation.Provider.ConfigurationIdentity, fixture.releaseKeys[:1], []string{fixture.cacheKey})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Replace(ctx, evaluation); err != nil {
		t.Fatal(err)
	}
	header, _ := mustIncomingMatchResult(t, ctx, repo, fixture.group.ID)
	proof, err := json.Marshal(canonical.CanonicalDependencies)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE incoming_match_evaluation SET canonical_dependencies=?::jsonb WHERE group_id=?`, string(proof), fixture.group.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_artist SET name='Changed Registry Artist'
		WHERE provider_id=? AND provider_key='cccccccc-cccc-4ccc-8ccc-cccccccccccc'`, fixture.provider); err != nil {
		t.Fatal(err)
	}
	// Simulate a mutable legacy credit projection that disagrees with the
	// embedded release observation.
	if _, err := db.ExecContext(ctx, `UPDATE provider_source_release_artist_credit SET name='Changed Registry Artist'
		WHERE provider_source_id=? AND release_id=?`, fixture.source, fixture.releaseID); err != nil {
		t.Fatal(err)
	}
	captures, got, err := repo.ReadMatchingReviewInputs(ctx, fixture.group.ID, header.EvaluationRevision, fixture.releaseKeys[:1], []string{fixture.cacheKey})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Releases) == 0 || got.Releases[0].Credits[0].Name != "Fixture Artist" {
		t.Fatalf("canonical embedded credit not used: %+v", got.Releases)
	}
	keys := map[domain.MediaVariantID]service.MatchingSearchKeys{fixture.memberA: {Release: fixture.cacheKey}}
	wantEdges, err := service.BuildLayoutMatchingInputs(captures, canonical, keys, nil)
	if err != nil {
		t.Fatal(err)
	}
	gotEdges, err := service.BuildLayoutMatchingInputs(captures, got, keys, nil)
	if err != nil || len(gotEdges) == 0 || !reflect.DeepEqual(gotEdges, wantEdges) {
		t.Fatalf("review scores differ from canonical evaluation: got=%+v want=%+v err=%v", gotEdges, wantEdges, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE incoming_match_evaluation SET canonical_dependencies=NULL WHERE group_id=?`, fixture.group.ID); err != nil {
		t.Fatal(err)
	}
	_, legacy, err := repo.ReadMatchingReviewInputs(ctx, fixture.group.ID, header.EvaluationRevision, fixture.releaseKeys[:1], []string{fixture.cacheKey})
	if err != nil || len(legacy.Releases) == 0 || legacy.Releases[0].Credits[0].Name != "Changed Registry Artist" {
		t.Fatalf("legacy reader did not retain projected credit: %+v err=%v", legacy.Releases, err)
	}
}

func TestMatchingReviewUsesCurrentArtistArtifactWithoutCachePostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	fixture := newIncomingMatchFixture(t, ctx, db)
	repository := persistence.NewIncomingMatchCandidateRepository(db)
	review := service.NewMatchingReviewService(repository)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	encode := func(value any) []byte {
		t.Helper()
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	evaluation := fixture.evaluation(nil)
	evidence := make(map[string]json.RawMessage)
	if err := json.Unmarshal(matchingApplyEvidence(t, fixture, fixture.trackID), &evidence); err != nil {
		t.Fatal(err)
	}
	const recordingKey = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	release := service.MatchingReviewRelease{
		ProviderReleaseID: fixture.releaseID, ReleaseID: fixture.releaseKeys[0], Title: "Fixture Album", TracklistComplete: true,
		Positions: []service.MatchingReviewLayoutPosition{{TrackID: fixture.trackID, RecordingID: recordingKey, Title: "Fixture Track"}},
	}
	evidence["review_proposal"] = encode(map[string]any{
		"version": 1, "group_id": fixture.group.ID, "selected_release": release, "releases": []service.MatchingReviewRelease{release},
		"files": []map[string]any{
			{"file_member_id": fixture.memberA, "raw_tags": map[string][]string{}, "diagnostics": []any{}},
			{"file_member_id": fixture.memberB, "raw_tags": map[string][]string{}, "diagnostics": []any{}},
		},
	})
	evaluation.Groups[0].Evidence = encode(evidence)
	if err := repository.Replace(ctx, evaluation); err != nil {
		t.Fatal(err)
	}
	runID := uuid.New()
	finished := time.Now().UTC()
	setup := persistence.NewSetupManagerRepository(db)
	if err := setup.CreateOperation(ctx, &persistence.Operation{ID: runID, Kind: "matching_evaluation_v1", State: "succeeded", Stage: "complete", InputSnapshot: json.RawMessage(`{}`), FinishedAt: &finished}); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO matching_run(id,operation_id,plan_admission_key,plan_digest,immutable_plan,
		grouping_revision,grouping_epoch,provider_source_id,provider_configuration_identity,state)
		VALUES (?,?,?,?,'{}',?,?,?,?,'succeeded')`, runID, runID, runID.String(), make([]byte, 32),
		fixture.groupingEpoch, fixture.groupingEpoch, fixture.source, evaluation.Provider.ConfigurationIdentity)
	input := persistence.CurrentArtistInputV1{
		ReleaseIDs: fixture.releaseKeys[:1], ActiveGroupRevision: fixture.group.Revision,
		// Deliberately unrelated to current values; old digests are not display gates.
		TargetSHA256: strings.Repeat("a", 64), EffectiveGraphSHA256: strings.Repeat("b", 64),
	}
	exec(`UPDATE incoming_match_evaluation SET result_kind=?, calc_order=nextval('incoming_match_calculation_start_seq'),
		current_artist_input=?::jsonb, fence_version=3, target_run_id=?, provider_fences=NULL,
		provider_snapshot_revision=NULL,cache_key=NULL,cache_revision=NULL WHERE group_id=?`,
		persistence.MatchingArtistCurrentResultKind, string(encode(input)), runID, fixture.group.ID)
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES
		('musicbrainz_mode','custom'),('musicbrainz_base_url','https://musicbrainz.example')
		ON CONFLICT(setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`)
	exec(`DELETE FROM provider_response_cache WHERE provider_source_id=?`, fixture.source)
	exec(`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,fields,field_evidence,authority,fetch_order,complete)
		VALUES (?,?,'recording',?,'Current recording','{"title":"Current recording"}',
			'{"__direct_recording_lookup":{"authority":3,"fetch_order":1},
			"name":{"authority":3,"fetch_order":1},"title":{"authority":3,"fetch_order":1}}',3,1,true)
		ON CONFLICT (provider_source_id,entity_kind,provider_key)
		DO UPDATE SET name=EXCLUDED.name,fields=EXCLUDED.fields,field_evidence=EXCLUDED.field_evidence,complete=true`,
		fixture.source, fixture.provider, recordingKey)

	header, _ := mustIncomingMatchResult(t, ctx, repository, fixture.group.ID)
	if header.ResultKind != persistence.MatchingArtistCurrentResultKind || header.CalcOrder == nil ||
		header.CurrentArtistInput == nil || !reflect.DeepEqual(*header.CurrentArtistInput, input) ||
		header.ProviderFences != nil || header.TargetCapture != nil {
		t.Fatalf("read stored current artist result: %#v", header)
	}
	captures, graph, err := repository.ReadMatchingReviewInputs(ctx, fixture.group.ID, header.EvaluationRevision, input.ReleaseIDs, []string{fixture.cacheKey})
	if err != nil || len(captures) != 2 || len(graph.Releases) != 1 || len(graph.Releases[0].Tracks) != 1 ||
		graph.Releases[0].Tracks[0].RecordingTitle != "Current recording" || len(graph.Responses) != 0 {
		t.Fatalf("read current inputs: captures=%d graph=%+v err=%v", len(captures), graph, err)
	}
	if _, _, err := repository.ReadMatchingReviewInputs(ctx, fixture.group.ID, header.EvaluationRevision, fixture.releaseKeys[1:], nil); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
		t.Fatalf("out-of-shortlist review error = %v", err)
	}
	before, err := review.Get(ctx, fixture.group.ID)
	if err != nil || !before.Evaluated || !before.ProposalAvailable || len(before.Releases) != 1 || before.AutomaticAssignment == nil {
		t.Fatalf("review before layout change: %+v err=%v", before, err)
	}
	exec(`UPDATE incoming_group SET revision='refreshed-revision' WHERE id=?`, fixture.group.ID)
	refreshed, err := review.Get(ctx, fixture.group.ID)
	if err != nil || !refreshed.Evaluated || refreshed.EvaluationRevision != before.EvaluationRevision ||
		!refreshed.ProposalAvailable || refreshed.AutomaticAssignment == nil || len(refreshed.Candidates) == 0 {
		t.Fatalf("revision-only refresh hid current review: %+v err=%v", refreshed, err)
	}

	assertCoherent := func(mutate func()) {
		t.Helper()
		reader := &interposedMatchingReviewReader{IncomingMatchCandidateRepository: repository, afterSnapshot: mutate}
		got, err := service.NewMatchingReviewService(reader).Get(ctx, fixture.group.ID)
		if err != nil || reader.additionalReads != 0 || !reflect.DeepEqual(got, refreshed) {
			t.Fatalf("review mixed a coherent snapshot with a second read: got=%+v reads=%d err=%v", got, reader.additionalReads, err)
		}
	}
	setMemberReady := func(ready bool) {
		exec(`UPDATE incoming_group_member SET ready=? WHERE group_id=? AND variant_id=?`, ready, fixture.group.ID, fixture.memberA)
	}
	setTrackPosition := func(position int) {
		exec(`UPDATE provider_source_release_track SET position=? WHERE provider_source_id=? AND track_id=?`, position, fixture.source, fixture.trackID)
		exec(`UPDATE provider_source_entity SET fields=jsonb_set(fields,'{normalized_tracks,0,position}',to_jsonb(?::integer))
			WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, position, fixture.source, release.ReleaseID)
	}

	// Both mutations occur after the repository returns the coherent image
	// but before the service renders and scores it.
	assertCoherent(func() { setMemberReady(false) })
	setMemberReady(true)
	assertCoherent(func() { setTrackPosition(1) })

	// Advance the live layout while leaving track identity and the result intact.
	_, graph, err = repository.ReadMatchingReviewInputs(ctx, fixture.group.ID, header.EvaluationRevision, input.ReleaseIDs, nil)
	if err != nil || len(graph.Releases) != 1 || len(graph.Releases[0].Tracks) != 1 || graph.Releases[0].Tracks[0].Position != 1 {
		t.Fatalf("read advanced graph: %+v err=%v", graph, err)
	}
	after, err := review.Get(ctx, fixture.group.ID)
	if err != nil || !after.Evaluated || after.EvaluationRevision != before.EvaluationRevision || after.ProposalAvailable ||
		len(after.Releases) != 0 || after.AutomaticAssignment != nil {
		t.Fatalf("obsolete coordinates leaked into review: %+v err=%v", after, err)
	}
	unchanged, _ := mustIncomingMatchResult(t, ctx, repository, fixture.group.ID)
	if string(unchanged.EvaluationEvidence) != string(header.EvaluationEvidence) {
		t.Fatal("reading review rewrote the persisted result")
	}

	input.ReleaseIDs = []string{}
	exec(`UPDATE incoming_match_evaluation SET current_artist_input=?::jsonb,evaluation_evidence='{}' WHERE group_id=?`,
		string(encode(input)), fixture.group.ID)
	empty, err := review.Get(ctx, fixture.group.ID)
	if err != nil || !empty.Evaluated || empty.ProposalAvailable || len(empty.Members) != 2 {
		t.Fatalf("evaluated-empty review: %+v err=%v", empty, err)
	}

	// Restore both the old proposal and its coordinates, but no longer present
	// it when one of the files is outside the actual active ready membership.
	input.ReleaseIDs = fixture.releaseKeys[:1]
	exec(`UPDATE incoming_match_evaluation SET current_artist_input=?::jsonb,evaluation_evidence=?::jsonb WHERE group_id=?`,
		string(encode(input)), string(header.EvaluationEvidence), fixture.group.ID)
	setTrackPosition(0)
	setMemberReady(false)
	changed, err := review.Get(ctx, fixture.group.ID)
	if err != nil || changed.Evaluated || changed.AutomaticAssignment != nil {
		t.Fatalf("changed active membership exposed a stale assignment: %+v err=%v", changed, err)
	}
	if _, _, err := repository.ReadMatchingReviewInputs(ctx, fixture.group.ID, header.EvaluationRevision, input.ReleaseIDs, nil); !errors.Is(err, persistence.ErrIncomingMatchConflict) {
		t.Fatalf("changed active membership review error = %v", err)
	}
}

type interposedMatchingReviewReader struct {
	*persistence.IncomingMatchCandidateRepository
	afterSnapshot   func()
	additionalReads int
}

func (reader *interposedMatchingReviewReader) GetReviewSnapshot(ctx context.Context, groupID uuid.UUID) (*persistence.IncomingMatchReviewSnapshot, error) {
	snapshot, err := reader.IncomingMatchCandidateRepository.GetReviewSnapshot(ctx, groupID)
	if err == nil {
		reader.afterSnapshot()
	}
	return snapshot, err
}

func (reader *interposedMatchingReviewReader) ReadMatchingReviewInputs(ctx context.Context, groupID uuid.UUID, revision string, releases, cacheKeys []string) ([]persistence.IncomingGroupingCapture, persistence.ProviderMatchingSnapshot, error) {
	reader.additionalReads++
	return reader.IncomingMatchCandidateRepository.ReadMatchingReviewInputs(ctx, groupID, revision, releases, cacheKeys)
}
