package persistence

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestManualReviewRefreshSnapshotMatches(t *testing.T) {
	run, group, request, lookup, source, release := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	deps := MatchingCanonicalDependencies{
		SchemaVersion: MatchingCanonicalDependenciesSchemaVersion,
		Scope:         MatchingCanonicalScope{ProviderSourceID: source, ConfigurationIdentity: "config"},
		Entities:      []MatchingCanonicalEntityRef{{Kind: "release", MBID: release.String(), ContentRevision: 1}},
		Discographies: []MatchingCanonicalDiscographyRef{},
	}
	members, err := json.Marshal([]IncomingMatchMemberFence{{FileMemberID: uuid.New(), WorkID: uuid.New()}})
	if err != nil {
		t.Fatal(err)
	}
	snapshot := ManualMatchingRunSnapshot{
		RequestID: request, RunID: run, GroupID: group, LookupOperationID: lookup,
		SelectedReleaseMBID: release, CacheKey: "release-lookup:" + release.String(),
		OriginalMembers: members, AcceptedPayloadSHA256: strings.Repeat("ab", 32),
		AcceptedProjectionSHA256: strings.Repeat("cd", 32), AcceptedProviderSourceID: source,
		AcceptedConfigurationID: "config", CanonicalDependencies: &deps,
	}
	var evidence manualReviewRefreshEvidence
	evidence.Authority.Version, evidence.Authority.ExecutionMode, evidence.Authority.SelectedReleaseMBID = 1, "manual_review", release
	evidence.Lookup.RequestID, evidence.Lookup.GroupID, evidence.Lookup.LookupOperationID = request, group, lookup
	evidence.Lookup.PayloadSHA256 = snapshot.AcceptedPayloadSHA256
	if !manualReviewRefreshSnapshotMatches(snapshot, run, source, "config", evidence, deps) {
		t.Fatal("valid historical receipt rejected")
	}
	evidence.Lookup.PayloadSHA256 = strings.Repeat("ef", 32)
	if manualReviewRefreshSnapshotMatches(snapshot, run, source, "config", evidence, deps) {
		t.Fatal("mismatched lookup digest accepted")
	}
	evidence.Lookup.PayloadSHA256 = snapshot.AcceptedPayloadSHA256
	changed := deps
	changed.Entities = []MatchingCanonicalEntityRef{{Kind: "release", MBID: release.String(), ContentRevision: 2}}
	if !manualReviewRefreshSnapshotMatches(snapshot, run, source, "config", evidence, changed) {
		t.Fatal("historical and current dependency revisions need not be equal")
	}
	changed.Entities[0].MBID = uuid.NewString()
	if manualReviewRefreshSnapshotMatches(snapshot, run, source, "config", evidence, changed) {
		t.Fatal("dependency graph without selected release accepted")
	}
}

func TestPublishCanonicalManualMatchingReviewRefreshRejectsMissingWitness(t *testing.T) {
	repository := &SetupManagerRepository{}
	changed, err := repository.PublishCanonicalManualMatchingReviewRefresh(context.Background(), MatchingCanonicalReviewDrift{}, ManualMatchingRunSnapshot{}, IncomingMatchEvaluation{})
	if err != nil || changed {
		t.Fatalf("missing witness: changed=%v err=%v", changed, err)
	}
}
