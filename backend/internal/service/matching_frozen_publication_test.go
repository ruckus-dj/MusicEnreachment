package service

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestSerializeFrozenFallbackEvaluationUsesSealedTrackAndOneBasedCoordinates(t *testing.T) {
	memberID, workID, groupID, runID, releaseID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	capture := json.RawMessage(`{"schema_version":2}`)
	canonical, err := canonicalFallbackJSON(capture)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(canonical)
	first, second := uuid.New(), uuid.New()
	witness := &persistence.MatchingCanonicalDependencies{
		SchemaVersion: persistence.MatchingCanonicalDependenciesSchemaVersion,
		Scope: persistence.MatchingCanonicalScope{
			ProviderSourceID: uuid.New(), ConfigurationIdentity: "sealed-configuration",
		},
		Entities: []persistence.MatchingCanonicalEntityRef{
			{Kind: "release", MBID: uuid.NewString(), ContentRevision: 7},
			{Kind: "artist", MBID: uuid.NewString(), Absent: true},
		},
		Discographies: []persistence.MatchingCanonicalDiscographyRef{
			{ArtistMBID: uuid.NewString(), ContentRevision: 11},
		},
	}
	authority := frozenFallbackAuthorityView(persistence.MatchingFallbackSealAuthority{CanonicalDependencies: witness})
	if !reflect.DeepEqual(authority.CanonicalDependencies, witness) {
		t.Fatal("frozen authority did not preserve the sealed witness")
	}
	prepared := PreparedFrozenFallbackEvaluation{
		Authority: authority,
		LayoutDecision: &persistence.MatchingLayoutDecision{
			SchemaVersion: 1, PolicyVersion: MatchingLayoutPolicyVersion, PairThreshold: "0.7",
			Status: persistence.MatchingLayoutDecisionSelected, ProviderReleaseID: &releaseID,
			Assignments: []persistence.MatchingLayoutDecisionAssignment{{FileMemberID: memberID, ProviderTrackID: second}},
		},
		Releases: []persistence.MatchingRelease{{ID: releaseID, ProviderKey: "release", Complete: true, Tracks: []persistence.MatchingReleaseTrack{
			{ID: first, Position: 0}, {ID: second, Position: 1},
		}}},
		FrozenInventory: MatchingFrozenGroupInventory{
			Group: IncomingGroup{ID: groupID, Revision: "g1"}, Files: []IncomingFile{{VariantID: memberID}},
			MemberFences: []persistence.IncomingMatchMemberFence{{FileMemberID: memberID, WorkID: workID}},
		},
	}
	prepared.Authority.RunID = runID
	prepared.Authority.WaitRevision = 4
	prepared.Authority.TargetFenceVersion = 2
	prepared.Authority.Digest = hex.EncodeToString(digest[:])
	prepared.Authority.TargetCapture = capture
	prepared.Authority.TargetCaptureDigest = hex.EncodeToString(digest[:])
	publication, err := SerializeFrozenFallbackEvaluation(prepared)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(publication.CanonicalDependencies, witness) {
		t.Fatalf("publication witness = %#v, want %#v", publication.CanonicalDependencies, witness)
	}
	witness.Entities[0].ContentRevision = 99
	witness.Discographies[0].ContentRevision = 99
	if authority.CanonicalDependencies.Entities[0].ContentRevision != 7 ||
		authority.CanonicalDependencies.Discographies[0].ContentRevision != 11 {
		t.Fatal("frozen authority aliases seal witness")
	}
	authority.CanonicalDependencies.Entities[0].ContentRevision = 42
	authority.CanonicalDependencies.Discographies[0].ContentRevision = 42
	if publication.CanonicalDependencies.Entities[0].ContentRevision != 7 ||
		publication.CanonicalDependencies.Discographies[0].ContentRevision != 11 {
		t.Fatal("publication aliases frozen authority witness")
	}
	want := persistence.FrozenMatchingAssignment{FileMemberID: memberID, ProviderTrackID: second, Medium: 1, Position: 2}
	if publication.Evaluation.Decision != "apply" || publication.Evaluation.SelectedRelease != "release" ||
		len(publication.Evaluation.Assignments) != 1 || publication.Evaluation.Assignments[0] != want {
		t.Fatalf("evaluation differs from exact sealed assignment: %+v", publication.Evaluation)
	}
	if prepared.Releases[0].Tracks[1].Position != 1 {
		t.Fatal("serialization changed the accepted layout")
	}
	prepared.LayoutDecision = &persistence.MatchingLayoutDecision{
		SchemaVersion: 1, PolicyVersion: MatchingLayoutPolicyVersion, PairThreshold: "0.7",
		Status: persistence.MatchingLayoutDecisionNone,
	}
	review, err := SerializeFrozenFallbackEvaluation(prepared)
	if err != nil {
		t.Fatal(err)
	}
	if review.Evaluation.Decision != "review" || len(review.Evaluation.Assignments) != 0 || len(review.Inventory.Members) != 1 ||
		len(review.Inventory.Releases) != 1 || len(review.Inventory.Releases[0].Tracks) != 2 || review.Inventory.Releases[0].Tracks[0].Position != 1 {
		t.Fatalf("review lost unassigned inventory: %+v", review)
	}
	prepared.Authority.CanonicalDependencies = nil
	legacy, err := SerializeFrozenFallbackEvaluation(prepared)
	if err != nil || legacy.CanonicalDependencies != nil {
		t.Fatalf("legacy nil witness changed: %#v, %v", legacy.CanonicalDependencies, err)
	}
	prepared.Authority.CanonicalDependencies = &persistence.MatchingCanonicalDependencies{}
	if _, err := SerializeFrozenFallbackEvaluation(prepared); err == nil {
		t.Fatal("invalid witness was accepted")
	}
}
