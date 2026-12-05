package service

import (
	"context"
	"encoding/json"
	"errors"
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
}

func TestLocalRecheckContinuationRequiresItsTargetOwner(t *testing.T) {
	due := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	id := uuid.New()
	target := MatchingLocalRecheckTargetWitness{Threshold: "0.5", LocalDigest: "digest"}
	args := MatchingLocalRecheckSettlementArgs{
		RecheckID: id, Due: due, Target: target,
		Retrieval: MatchingLocalRecheckRetrievalResult{
			NoResult: true,
			Owner:    &MatchingLocalRecheckContinuationOwner{RecheckID: id, Due: due, Target: target},
		},
	}
	data, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	var restored MatchingLocalRecheckSettlementArgs
	if err := json.Unmarshal(data, &restored); err != nil {
		t.Fatal(err)
	}
	if err := validateLocalRecheckContinuationOwner(restored); err != nil {
		t.Fatalf("owned empty result should resume: %v", err)
	}
	restored.Retrieval.Owner = nil
	if err := validateLocalRecheckContinuationOwner(restored); !errors.Is(err, ErrMatchingLocalRecheckMusicBrainzIncomplete) {
		t.Fatalf("missing owner: %v", err)
	}
	restored.Retrieval.Owner = args.Retrieval.Owner
	restored.RecheckID = uuid.New()
	if err := validateLocalRecheckContinuationOwner(restored); !errors.Is(err, ErrMatchingLocalRecheckMusicBrainzIncomplete) {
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
