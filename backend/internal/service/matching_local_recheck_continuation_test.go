package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

func TestMatchingLocalRecheckContinuationPreservesRunOwnedSearchScores(t *testing.T) {
	member := uuid.New()
	retrieval := MatchingLocalRecheckMusicBrainzRetrieval{
		SearchKeys: map[uuid.UUID]MatchingSearchKeys{member: {Recording: "recording-search:0:10:query"}},
		CanonicalDependencies: &persistence.MatchingCanonicalDependencies{
			SchemaVersion: persistence.MatchingCanonicalDependenciesSchemaVersion,
			Scope:         persistence.MatchingCanonicalScope{ProviderSourceID: uuid.New(), ConfigurationIdentity: "config"},
			Entities:      []persistence.MatchingCanonicalEntityRef{{Kind: "release", MBID: "00000000-0000-0000-0000-000000000001", ContentRevision: 4}},
			Discographies: []persistence.MatchingCanonicalDiscographyRef{},
		},
		CanonicalScoringDependencies: &persistence.MatchingCanonicalDependencies{
			SchemaVersion: persistence.MatchingCanonicalDependenciesSchemaVersion,
			Scope:         persistence.MatchingCanonicalScope{ProviderSourceID: uuid.New(), ConfigurationIdentity: "config"},
			Entities:      []persistence.MatchingCanonicalEntityRef{{Kind: "recording", MBID: "00000000-0000-0000-0000-000000000002", Absent: true}},
			Discographies: []persistence.MatchingCanonicalDiscographyRef{},
		},
		Snapshot: persistence.ProviderMatchingSnapshot{SearchScores: map[string]map[string]persistence.MatchingSearchScore{
			"recording-search:0:10:query": {
				"recording": {Value: 0, Present: true},
				"missing":   {Present: false},
			},
		}},
	}
	encoded, err := json.Marshal(matchingLocalRecheckRetrievalResult(retrieval))
	if err != nil {
		t.Fatal(err)
	}
	var decoded MatchingLocalRecheckRetrievalResult
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded.SearchScores, retrieval.Snapshot.SearchScores) {
		t.Fatalf("scores after continuation = %#v, want %#v", decoded.SearchScores, retrieval.Snapshot.SearchScores)
	}
	if !reflect.DeepEqual(decoded.CanonicalDependencies, retrieval.CanonicalDependencies) {
		t.Fatalf("canonical dependencies after continuation = %#v, want %#v", decoded.CanonicalDependencies, retrieval.CanonicalDependencies)
	}
	if !reflect.DeepEqual(decoded.CanonicalScoringDependencies, retrieval.CanonicalScoringDependencies) {
		t.Fatalf("canonical scoring dependencies after continuation = %#v, want %#v", decoded.CanonicalScoringDependencies, retrieval.CanonicalScoringDependencies)
	}
}

func TestLocalCanonicalRefsCompatible(t *testing.T) {
	scope := persistence.MatchingCanonicalScope{ProviderSourceID: uuid.New(), ConfigurationIdentity: "config"}
	ref := persistence.MatchingCanonicalEntityRef{Kind: "release", MBID: "00000000-0000-0000-0000-000000000001", ContentRevision: 1}
	a := &persistence.MatchingCanonicalDependencies{Scope: scope, Entities: []persistence.MatchingCanonicalEntityRef{ref}}
	b := &persistence.MatchingCanonicalDependencies{Scope: scope, Entities: []persistence.MatchingCanonicalEntityRef{ref}}
	if !matchingLocalCanonicalRefsCompatible(a, b) {
		t.Fatal("equal references should be compatible")
	}
	b.Entities[0].ContentRevision++
	if matchingLocalCanonicalRefsCompatible(a, b) {
		t.Fatal("changed reference should be rejected")
	}
}

func TestLocalRecheckContinuationRequiresItsTargetOwner(t *testing.T) {
	due := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	id := uuid.New()
	target := &persistence.MatchingLocalRecheckTarget{ID: id, Next: due, Threshold: 0.5, LocalDigest: "digest"}
	witness, err := matchingLocalRecheckWitness(*target)
	if err != nil {
		t.Fatal(err)
	}
	result := MatchingLocalRecheckRetrievalResult{
		NoResult: true,
		Owner:    &MatchingLocalRecheckContinuationOwner{RecheckID: id, Due: due, Target: witness},
	}
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	var restored MatchingLocalRecheckRetrievalResult
	if err := json.Unmarshal(data, &restored); err != nil {
		t.Fatal(err)
	}
	if err := validateLocalRecheckContinuationOwner(target, restored.Owner); err != nil {
		t.Fatalf("owned empty result should resume: %v", err)
	}
	if err := validateLocalRecheckContinuationOwner(target, nil); !errors.Is(err, ErrMatchingLocalRecheckMusicBrainzIncomplete) {
		t.Fatalf("missing owner: %v", err)
	}
	target.ID = uuid.New()
	if err := validateLocalRecheckContinuationOwner(target, restored.Owner); !errors.Is(err, ErrMatchingLocalRecheckMusicBrainzIncomplete) {
		t.Fatalf("another target: %v", err)
	}
}

func TestResumeLocalRecheckRejectsLegacyBeforeCacheAccess(t *testing.T) {
	owner := &MatchingLocalRecheckContinuationOwner{RecheckID: uuid.New(), Due: time.Now()}
	tests := []struct {
		name   string
		result MatchingLocalRecheckRetrievalResult
	}{
		{name: "legacy empty", result: MatchingLocalRecheckRetrievalResult{NoResult: true}},
		{name: "legacy nonempty", result: MatchingLocalRecheckRetrievalResult{CacheKeys: []string{"artist-search:0:1:test"}}},
		{name: "owned legacy discovery key", result: MatchingLocalRecheckRetrievalResult{Owner: owner, CacheKeys: []string{"artist-search:0:1:test"}}},
		{name: "missing owned scores", result: MatchingLocalRecheckRetrievalResult{Owner: owner, SearchKeys: map[uuid.UUID]MatchingSearchKeys{uuid.New(): {Recording: "recording-search:0:1:test"}}}},
		{name: "legacy artistless positive", result: MatchingLocalRecheckRetrievalResult{Owner: owner, SearchKeys: map[uuid.UUID]MatchingSearchKeys{uuid.New(): {Release: "release-search:0:1:test"}}, SearchScores: map[string]map[string]persistence.MatchingSearchScore{}, Evidence: []persistence.MatchingProviderLayoutEvidence{{QueryKeys: []string{"release-search:0:1:test"}}}}},
		{name: "legacy artistless exhausted", result: MatchingLocalRecheckRetrievalResult{Owner: owner, NoResult: true, Reason: "artistless_search_exhausted", Evidence: []persistence.MatchingProviderLayoutEvidence{{QueryKeys: []string{"recording-search:0:1:test"}}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// A nil service proves rejection occurs before source or cache access.
			var service *ProviderFetchService
			_, err := service.ResumeMatchingLocalRecheckMusicBrainz(context.Background(), persistence.AutomaticFallbackProviderSource{}, tt.result)
			if !errors.Is(err, ErrMatchingLocalRecheckMusicBrainzIncomplete) {
				t.Fatalf("got %v, want incomplete", err)
			}
		})
	}
}

func TestLocalArtistlessCanonicalWitness(t *testing.T) {
	scope := persistence.MatchingCanonicalScope{ProviderSourceID: uuid.New(), ConfigurationIdentity: "config"}
	deps := &persistence.MatchingCanonicalDependencies{
		SchemaVersion: persistence.MatchingCanonicalDependenciesSchemaVersion, Scope: scope,
		Entities: []persistence.MatchingCanonicalEntityRef{}, Discographies: []persistence.MatchingCanonicalDiscographyRef{},
	}
	captures := []persistence.IncomingGroupingCapture{
		matchingLayoutRecheckCapture(uuid.New(), uuid.New(), "One", 1),
	}
	members, err := MatchingLayoutRetrievalMembers(captures)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := localAlbumFirstPlan(members)
	if err != nil || len(plan.Stages) < 2 {
		t.Fatalf("missing stages: %v, %v", plan, err)
	}
	var receipts []localAlbumFirstReceipt
	for _, stage := range plan.Stages {
		_, key, _ := localAlbumFirstStageKey(stage)
		receipts = append(receipts, localAlbumFirstReceipt{Key: key, Digest: fmt.Sprintf("%064x", len(receipts)+1)})
	}
	const universeSize = 120
	for i := 1; i <= universeSize; i++ {
		receipts[1].ReleaseIDs = append(receipts[1].ReleaseIDs, fmt.Sprintf("10000000-0000-4000-8000-%012x", i))
	}
	receipts[0].ReleaseIDs = receipts[1].ReleaseIDs[:1]
	stage := localAlbumFirstEvidence(receipts)
	stage.ProviderSourceID, stage.ConfigurationIdentity = scope.ProviderSourceID, scope.ConfigurationIdentity
	positive := MatchingLocalRecheckRetrievalResult{
		AlbumFirst: receipts, Evidence: []persistence.MatchingProviderLayoutEvidence{stage},
		CanonicalDependencies: deps, CanonicalScoringDependencies: deps,
		Shortlist: stage.ReleaseKeys, CacheKeys: stage.HydrationKeys,
	}
	if len(positive.Shortlist) != universeSize {
		t.Fatalf("merged universe size = %d, want %d", len(positive.Shortlist), universeSize)
	}
	if err := validateLocalAlbumFirstContinuation(positive); err != nil {
		t.Fatalf("reject complete candidate universe: %v", err)
	}
	if err := validateLocalAlbumFirstTarget(captures, receipts); err != nil {
		t.Fatalf("accept exact planned stage receipts: %v", err)
	}
	if err := validateLocalAlbumFirstTarget(captures, receipts[:len(receipts)-1]); !errors.Is(err, ErrMatchingLocalRecheckMusicBrainzIncomplete) {
		t.Fatalf("accept an early-success continuation: %v", err)
	}
	positive.Shortlist = positive.Shortlist[:10]
	if err := validateLocalAlbumFirstContinuation(positive); !errors.Is(err, ErrMatchingLocalRecheckMusicBrainzIncomplete) {
		t.Fatalf("accept an incomplete universe: %v", err)
	}
	positive.Shortlist = stage.ReleaseKeys
	positive.SearchKeys = map[uuid.UUID]MatchingSearchKeys{members[0].MemberID: {Recording: receipts[1].Key}}
	if err := validateLocalAlbumFirstContinuation(positive); !errors.Is(err, ErrMatchingLocalRecheckMusicBrainzIncomplete) {
		t.Fatalf("accept album-first search scores: %v", err)
	}

	t.Run("no usable query cannot produce an accepted empty handoff", func(t *testing.T) {
		captures := []persistence.IncomingGroupingCapture{
			matchingLayoutRecheckCapture(uuid.New(), uuid.New(), "One", 1),
		}
		captures[0].Tags = json.RawMessage(`{"TRACKNUMBER":["1"]}`)
		members, err := MatchingLayoutRetrievalMembers(captures)
		if err != nil {
			t.Fatal(err)
		}
		service := &ProviderFetchService{}
		result, err := service.retrieveArtistlessLocalRecheck(t.Context(), members, nil)
		if !errors.Is(err, ErrMatchingLocalRecheckMusicBrainzIncomplete) || result.NoResult {
			t.Fatalf("missing query must fail without claiming an empty provider response: %+v, %v", result, err)
		}
	})

	t.Run("compare exact pair sum after global ranking", func(t *testing.T) {
		root, first, second := uuid.New(), uuid.New(), uuid.New()
		localFirst, localSecond := uuid.New(), uuid.New()
		input := MatchingLayoutRecheckInput{
			AuthorityMode: "automatic",
			Captures: []persistence.IncomingGroupingCapture{
				matchingLayoutRecheckCapture(first, root, "One", 1),
				matchingLayoutRecheckCapture(second, root, "Two", 2),
			},
			CurrentLocal: matchingLayoutRecheckRelease("local", localFirst, localSecond, "One", "Two"),
			CurrentLocalAssignments: []MatchingLayoutAssignment{
				{FileMemberID: first, ProviderTrackID: localFirst},
				{FileMemberID: second, ProviderTrackID: localSecond},
			},
			Threshold: 0.70,
		}
		addEdition := func(id, title1, title2 string) {
			input.MusicBrainzShortlist = append(input.MusicBrainzShortlist, id)
			input.MusicBrainzSnapshot.Releases = append(input.MusicBrainzSnapshot.Releases,
				matchingLayoutRecheckRelease(id, uuid.New(), uuid.New(), title1, title2))
		}
		for i := range 11 {
			addEdition(fmt.Sprintf("a-%02d", i), "Wrong One", "Wrong Two")
		}
		addEdition("late-winner", "One", "Two")
		result, err := recheckLocalGlobal(t.Context(), input, false)
		if err != nil || result.Status != MatchingLayoutRecheckRetained ||
			result.MusicBrainz.Decision.ReleaseID != "late-winner" || result.CurrentLocalScore != result.MusicBrainzScore {
			t.Fatalf("equal incumbent pair sum must retain despite the winning edition's rank: %+v, %v", result, err)
		}
		input.CurrentLocal = matchingLayoutRecheckRelease("local", localFirst, localSecond, "Wrong One", "Wrong Two")
		result, err = recheckLocalGlobal(t.Context(), input, false)
		if err != nil || result.Status != MatchingLayoutRecheckMusicBrainz {
			t.Fatalf("strict pair sum improvement must win: %+v, %v", result, err)
		}
		addEdition("tied-late-edition", "One", "Two")
		result, err = recheckLocalGlobal(t.Context(), input, true)
		if err != nil || result.Status != MatchingLayoutRecheckRetained ||
			result.Reason != "equally scored MusicBrainz recovery editions need manual review" {
			t.Fatalf("tied recovery cannot replace Local: %+v, %v", result, err)
		}

		third, localThird := uuid.New(), uuid.New()
		input.Captures = append(input.Captures, matchingLayoutRecheckCapture(third, root, "Completely unrelated", 3))
		track := input.CurrentLocal.Tracks[1]
		track.ID, track.Position, track.DisplayedNumber = localThird, 2, "3"
		track.RecordingTitle = "Completely unrelated"
		input.CurrentLocal.Tracks = append(input.CurrentLocal.Tracks, track)
		input.CurrentLocalAssignments = append(input.CurrentLocalAssignments,
			MatchingLayoutAssignment{FileMemberID: third, ProviderTrackID: localThird})
		split := &input.MusicBrainzSnapshot.Releases[11]
		split.Fields = json.RawMessage(`{"release-group":{"primary-type":"Album"}}`)
		input.MusicBrainzSnapshot.Releases = []catalogdb.MatchingRelease{*split}
		input.MusicBrainzShortlist = []string{split.ProviderKey}
		input.Threshold = 1
		result, err = recheckLocalGlobal(t.Context(), input, false)
		if err != nil || result.Status != MatchingLayoutRecheckRetained || !result.MusicBrainz.SplitLeftovers {
			t.Fatalf("a proved split must keep Local without retrying: %+v, %v", result, err)
		}
	})
}

type localContinuationRepository struct {
	matchingLocalRecheckRepository
	target    persistence.MatchingLocalRecheckTarget
	handoff   persistence.MatchingLocalRecheckHandoff
	postponed bool
	retained  bool
}

func (repo *localContinuationRepository) RetainMatchingLocalAssignment(_ context.Context, expected persistence.MatchingLocalRecheckTarget, evidence []persistence.MatchingProviderLayoutEvidence) error {
	if expected.ID != repo.target.ID || !expected.Next.Equal(repo.target.Next) || len(evidence) == 0 {
		return errors.New("retention did not use exact target and evidence")
	}
	repo.retained = true
	return nil
}

func TestLocalEmptyProofsContinueToRetain(t *testing.T) {
	scope := persistence.MatchingCanonicalScope{ProviderSourceID: uuid.New(), ConfigurationIdentity: "config"}
	deps := &persistence.MatchingCanonicalDependencies{
		SchemaVersion: persistence.MatchingCanonicalDependenciesSchemaVersion, Scope: scope,
		Entities: []persistence.MatchingCanonicalEntityRef{}, Discographies: []persistence.MatchingCanonicalDiscographyRef{},
	}
	receipts := []localAlbumFirstReceipt{{Key: "release-search:0:10:test", Digest: fmt.Sprintf("%064x", 1)}}
	stage := localAlbumFirstEvidence(receipts)
	stage.ProviderSourceID, stage.ConfigurationIdentity = scope.ProviderSourceID, scope.ConfigurationIdentity
	for _, tt := range []struct {
		name   string
		reason string
		stage  persistence.MatchingProviderLayoutEvidence
		album  bool
	}{
		{"empty artist search", matchingLocalRecheckArtistNoResults, persistence.MatchingProviderLayoutEvidence{QueryKeys: []string{"artist-search:0:1:test"}}, false},
		{"empty canonical stage", localAlbumFirstNoCandidates, stage, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			retrieval := MatchingLocalRecheckRetrievalResult{NoResult: true, Reason: tt.reason, Evidence: []persistence.MatchingProviderLayoutEvidence{tt.stage}}
			validate := validateLocalArtistlessCanonicalWitness
			if tt.album {
				retrieval.AlbumFirst = receipts
				retrieval.CanonicalDependencies, retrieval.CanonicalScoringDependencies = deps, deps
				validate = validateLocalAlbumFirstContinuation
			}
			if err := validate(retrieval); err != nil {
				t.Fatal(err)
			}
			target := persistence.MatchingLocalRecheckTarget{ID: uuid.New(), Next: time.Now()}
			repo := &localContinuationRepository{target: target}
			service := NewMatchingLocalRecheckService(repo, &ProviderFetchService{})
			if err := service.settle(context.Background(), &target, MatchingLocalRecheckMusicBrainzRetrieval{NoResult: true, Evidence: retrieval.Evidence}); err != nil || !repo.retained {
				t.Fatalf("retain: err=%v retained=%v", err, repo.retained)
			}
		})
	}
}

func (repo *localContinuationRepository) ReadMatchingLocalRecheckHandoffTarget(_ context.Context, id uuid.UUID, due time.Time, _ persistence.AutomaticFallbackProviderSource) (*persistence.MatchingLocalRecheckTarget, *persistence.MatchingLocalRecheckHandoff, error) {
	if id != repo.target.ID || !due.Equal(repo.target.Next) {
		return nil, nil, nil
	}
	target := repo.target
	return &target, &repo.handoff, nil
}

type localContinuationRetriever struct{ ProviderFetchService }

func (*localContinuationRetriever) ResolveCurrentMusicBrainzSource(context.Context) (persistence.AutomaticFallbackProviderSource, error) {
	return persistence.AutomaticFallbackProviderSource{ID: uuid.New()}, nil
}

func (repo *localContinuationRepository) PostponeMatchingLocalRecheck(_ context.Context, expected persistence.MatchingLocalRecheckTarget, next time.Time) error {
	if expected.ID != repo.target.ID || expected.HandoffID != repo.handoff.ID || !expected.Next.Equal(repo.target.Next) || !next.After(expected.Next) {
		return errors.New("postponement did not use exact target")
	}
	repo.postponed = true
	return nil
}

func TestLegacyArtistlessSettlementPostponesExactTarget(t *testing.T) {
	due := time.Now().UTC().Add(-time.Hour)
	for _, positive := range []bool{false, true} {
		t.Run(fmt.Sprintf("positive=%v", positive), func(t *testing.T) {
			target := persistence.MatchingLocalRecheckTarget{ID: uuid.New(), Next: due, Threshold: 0.5, LocalDigest: "digest"}
			witness, err := matchingLocalRecheckWitness(target)
			if err != nil {
				t.Fatal(err)
			}
			result := MatchingLocalRecheckRetrievalResult{
				Owner:    &MatchingLocalRecheckContinuationOwner{RecheckID: target.ID, Due: due, Target: witness},
				NoResult: !positive, Reason: "artistless_search_exhausted",
				Evidence: []persistence.MatchingProviderLayoutEvidence{{QueryKeys: []string{"release-search:0:10:album"}}},
			}
			if positive {
				result.Reason = ""
				result.SearchKeys = map[uuid.UUID]MatchingSearchKeys{uuid.New(): {Release: "release-search:0:10:album"}}
				result.SearchScores = map[string]map[string]persistence.MatchingSearchScore{}
			}
			data, err := json.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			repo := &localContinuationRepository{target: target, handoff: persistence.MatchingLocalRecheckHandoff{ID: uuid.New(), Retrieval: data}}
			service := NewMatchingLocalRecheckService(repo, &localContinuationRetriever{})
			err = service.ExecuteMatchingLocalRecheckSettlement(context.Background(), persistence.MatchingLocalRecheckSettlementArgs{
				RecheckID: target.ID, Due: due, HandoffID: repo.handoff.ID,
			})
			if !errors.Is(err, ErrMatchingLocalRecheckMusicBrainzIncomplete) || !repo.postponed {
				t.Fatalf("legacy result: err=%v postponed=%v", err, repo.postponed)
			}
			repo.postponed = false
			err = service.ExecuteMatchingLocalRecheckSettlement(context.Background(), persistence.MatchingLocalRecheckSettlementArgs{
				RecheckID: target.ID, Due: due.Add(-time.Second), HandoffID: repo.handoff.ID,
			})
			if err != nil || repo.postponed {
				t.Fatalf("stale delivery: err=%v postponed=%v", err, repo.postponed)
			}
			err = service.ExecuteMatchingLocalRecheckSettlement(context.Background(), persistence.MatchingLocalRecheckSettlementArgs{
				RecheckID: target.ID, Due: due, HandoffID: uuid.New(),
			})
			if err != nil || repo.postponed {
				t.Fatalf("wrong handoff owner: err=%v postponed=%v", err, repo.postponed)
			}
		})
	}
}

func TestLocalRecheckSearchScoresPreservesCachedProjection(t *testing.T) {
	scores, err := localRecheckSearchScores([]byte(`{"recordings":[{"id":"a","score":0},{"id":"b"},{"id":"c","score":91}]}`), "provider_recording_search")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]persistence.MatchingSearchScore{
		"a": {Value: 0, Present: true},
		"b": {},
		"c": {Value: 91, Present: true},
	}
	if !reflect.DeepEqual(scores, want) {
		t.Fatalf("scores = %#v, want %#v", scores, want)
	}
	if _, err := localRecheckSearchScores([]byte(`{"recordings":[{"id":"a","score":101}]}`), "provider_recording_search"); err == nil {
		t.Fatal("expected invalid score to fail")
	}
}
