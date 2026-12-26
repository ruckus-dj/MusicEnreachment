package persistence

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

func TestDecodeMatchingApplyOutcomeAllowsManualReviewDecisions(t *testing.T) {
	for _, outcome := range []string{"review", "tie", "infeasible"} {
		t.Run(outcome, func(t *testing.T) {
			groupID := uuid.New()
			evidence, err := json.Marshal(map[string]any{"evaluation_decision": map[string]any{
				"version": MatchingDecisionVersion, "group_id": groupID,
				"outcome": outcome, "assignments": []any{},
			}})
			if err != nil {
				t.Fatal(err)
			}
			decision, err := decodeMatchingApplyOutcome(evidence)
			if err != nil {
				t.Fatalf("decode review outcome: %v", err)
			}
			if decision.GroupID != groupID || decision.Outcome != outcome {
				t.Fatalf("decoded outcome = %#v", decision)
			}
			policies := []CatalogPolicy{{Code: "musicbrainz", Enabled: true}, {Code: "local", Priority: 1, Enabled: true}}
			local := CatalogOutcome{Outcome: "unique"}
			publication := currentMatchingPublication{outcome: decision.Outcome}
			want := ""
			if outcome == "infeasible" {
				want = "local"
			}
			if code, pending := publication.catalogChoice(policies, local); pending || code != want {
				t.Fatalf("catalog after %s = %q, pending=%v, want %q", outcome, code, pending, want)
			}
			publication.reviewOnly = true
			if code, pending := publication.catalogChoice(policies, local); pending || code != "" {
				t.Fatalf("review-only refresh admitted %q, pending=%v", code, pending)
			}
			if _, err := decodePersistedMatchingDecision(evidence); err == nil {
				t.Fatal("manual decision accepted by automatic apply decoder")
			}
		})
	}
}

func TestMatchingLayoutDecisionPartialScope(t *testing.T) {
	members := []domain.MediaVariantID{{1}, {2}}
	release := catalogdb.MatchingRelease{
		ID: uuid.New(), Complete: true,
		Tracks: []catalogdb.MatchingReleaseTrack{{ID: uuid.New()}, {ID: uuid.New()}},
	}
	decision := MatchingLayoutDecision{
		SchemaVersion: MatchingDecisionVersion, PairThreshold: "0.7",
		Status: MatchingLayoutDecisionSelected, ProviderReleaseID: &release.ID,
		Assignments: []MatchingLayoutDecisionAssignment{{FileMemberID: members[0], ProviderTrackID: release.Tracks[0].ID}},
	}
	validate := func() error {
		return decision.Validate(0.7, members, []catalogdb.MatchingRelease{release})
	}
	if err := validate(); err != nil {
		t.Fatal(err)
	}
	decision.SchemaVersion = 1
	if validate() == nil {
		t.Fatal("accepted a decision made under the previous policy")
	}
	decision.SchemaVersion = MatchingDecisionVersion
	decision.Assignments[0].FileMemberID = domain.MediaVariantID{3}
	if validate() == nil {
		t.Fatal("accepted a partial assignment outside the ready set")
	}
}
