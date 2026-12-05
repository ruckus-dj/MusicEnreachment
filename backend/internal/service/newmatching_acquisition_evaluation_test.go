package service

import (
	"errors"
	"reflect"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestSealedCanonicalGraphAndGroupWitness(t *testing.T) {
	source := uuid.New()
	selected, losing, recording := uuid.NewString(), uuid.NewString(), uuid.NewString()
	scope := persistence.MatchingCanonicalScope{ProviderSourceID: source, ConfigurationIdentity: "config"}
	graph := persistence.MatchingCanonicalDependencies{
		SchemaVersion: persistence.MatchingCanonicalDependenciesSchemaVersion, Scope: scope,
		Entities: []persistence.MatchingCanonicalEntityRef{
			{Kind: "release", MBID: selected, ContentRevision: 3},
			{Kind: "recording", MBID: recording, Absent: true},
		}, Discographies: []persistence.MatchingCanonicalDiscographyRef{},
	}
	sealed := graph
	sealed.Entities = append(append([]persistence.MatchingCanonicalEntityRef{}, graph.Entities...),
		persistence.MatchingCanonicalEntityRef{Kind: "release", MBID: losing, ContentRevision: 7})
	snapshot := persistence.ProviderMatchingSnapshot{
		Source: persistence.ProviderSource{ID: source, ConfigurationIdentity: "config"},
		Releases: []persistence.MatchingRelease{{ProviderKey: selected, Tracks: []persistence.MatchingReleaseTrack{
			{RecordingProviderKey: recording},
		}}},
		CanonicalDependencies: &graph,
		Responses:             map[string]*persistence.ProviderCachedResponse{},
	}
	if err := validateSealedCanonicalGraph(sealed, snapshot); err != nil {
		t.Fatal(err)
	}
	results := []MatchingGroupEvaluationResult{{Result: persistence.IncomingMatchEvaluation{
		Groups: []persistence.IncomingMatchGroupEvaluation{{}},
	}}}
	if err := attachSealedCanonicalDependencies(results, sealed); err != nil {
		t.Fatal(err)
	}
	combined, err := combineMatchingGroupResults(results, snapshot, []string{selected}, []string{"lookup"})
	if err != nil {
		t.Fatal(err)
	}
	if len(combined.Groups) != 1 || !reflect.DeepEqual(combined.Groups[0].CanonicalDependencies, &sealed) {
		t.Fatalf("group witness lost or duplicated: %+v", combined.Groups)
	}
	sealed.Entities[0].ContentRevision++
	if reflect.DeepEqual(combined.Groups[0].CanonicalDependencies, &sealed) {
		t.Fatal("group witness aliases sealed input")
	}
	if err := validateSealedCanonicalGraph(sealed, snapshot); !errors.Is(err, persistence.ErrMatchingCanonicalDependenciesStale) {
		t.Fatalf("conflicting graph revision: %v", err)
	}
}
