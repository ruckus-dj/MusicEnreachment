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
	empty := &persistence.MatchingCanonicalDependencies{
		SchemaVersion: persistence.MatchingCanonicalDependenciesSchemaVersion, Scope: scope,
		Entities: []persistence.MatchingCanonicalEntityRef{}, Discographies: []persistence.MatchingCanonicalDiscographyRef{},
	}
	stage := persistence.MatchingProviderLayoutEvidence{
		ProviderSourceID: scope.ProviderSourceID, ConfigurationIdentity: scope.ConfigurationIdentity,
		QueryKeys: []string{"release-search:0:10:album"}, CanonicalDependencies: empty, CanonicalScoringDependencies: empty,
	}
	exhausted := MatchingLocalRecheckRetrievalResult{NoResult: true, Reason: "artistless_search_exhausted", Evidence: []persistence.MatchingProviderLayoutEvidence{stage}}
	if err := validateLocalArtistlessCanonicalWitness(exhausted); err != nil {
		t.Fatalf("genuine empty canonical stage: %v", err)
	}
	artistEmpty := MatchingLocalRecheckRetrievalResult{NoResult: true, Reason: matchingLocalRecheckArtistNoResults, Evidence: []persistence.MatchingProviderLayoutEvidence{{QueryKeys: []string{"artist-search:0:1:artist"}}}}
	if err := validateLocalArtistlessCanonicalWitness(artistEmpty); err != nil {
		t.Fatalf("genuine empty artist search: %v", err)
	}
	positive := MatchingLocalRecheckRetrievalResult{Evidence: []persistence.MatchingProviderLayoutEvidence{stage}, CanonicalDependencies: empty, CanonicalScoringDependencies: empty, SearchKeys: map[uuid.UUID]MatchingSearchKeys{uuid.New(): {Release: stage.QueryKeys[0]}}}
	if err := validateLocalArtistlessCanonicalWitness(positive); err != nil {
		t.Fatalf("canonical positive: %v", err)
	}
	positive.CanonicalDependencies = nil
	if !errors.Is(validateLocalArtistlessCanonicalWitness(positive), ErrMatchingLocalRecheckMusicBrainzIncomplete) {
		t.Fatal("positive without canonical shortlist witness accepted")
	}
	exhausted.Evidence[0].CanonicalScoringDependencies = nil
	if !errors.Is(validateLocalArtistlessCanonicalWitness(exhausted), ErrMatchingLocalRecheckMusicBrainzIncomplete) {
		t.Fatal("exhausted stage without canonical scoring witness accepted")
	}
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
	for _, tt := range []struct {
		name   string
		reason string
		stage  persistence.MatchingProviderLayoutEvidence
	}{
		{"empty artist search", matchingLocalRecheckArtistNoResults, persistence.MatchingProviderLayoutEvidence{QueryKeys: []string{"artist-search:0:1:test"}}},
		{"empty canonical stage", "artistless_search_exhausted", persistence.MatchingProviderLayoutEvidence{
			ProviderSourceID: scope.ProviderSourceID, ConfigurationIdentity: scope.ConfigurationIdentity,
			QueryKeys: []string{"release-search:0:10:test"}, CanonicalDependencies: deps, CanonicalScoringDependencies: deps,
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			retrieval := MatchingLocalRecheckRetrievalResult{NoResult: true, Reason: tt.reason, Evidence: []persistence.MatchingProviderLayoutEvidence{tt.stage}}
			if err := validateLocalArtistlessCanonicalWitness(retrieval); err != nil {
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
