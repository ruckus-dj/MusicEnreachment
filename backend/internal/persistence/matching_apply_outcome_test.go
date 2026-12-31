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
	// A secondary edition can put the same files in a different order.
	first, second := uuid.New(), uuid.New()
	receipt := catalogApplyReceipt{Positions: map[domain.MediaVariantID]catalogPosition{
		members[0]: {first, uuid.New()}, members[1]: {second, uuid.New()},
	}}
	pairs := []FrozenMatchingAssignment{
		{FileMemberID: members[1], ProviderTrackID: release.Tracks[0].ID},
		{FileMemberID: domain.MediaVariantID{3}, ProviderTrackID: uuid.New()},
		{FileMemberID: members[0], ProviderTrackID: release.Tracks[1].ID},
	}
	tracks, err := receipt.secondaryTracks(pairs, nil)
	if err != nil || len(tracks) != 2 || tracks[first].entity != release.Tracks[1].ID || tracks[second].entity != release.Tracks[0].ID {
		t.Fatalf("secondary intersection: %v, %v", tracks, err)
	}
	remaining, err := receipt.secondaryTracks(pairs, map[uuid.UUID]uuid.UUID{first: uuid.New()})
	if err != nil || len(remaining) != 1 || remaining[second].entity != release.Tracks[0].ID ||
		len(remaining[second].members) != 1 || remaining[second].members[0] != members[1].String() {
		t.Fatalf("unpublished secondary intersection: %v, %v", remaining, err)
	}
	pairs[2].ProviderTrackID = pairs[0].ProviderTrackID
	if _, err := receipt.secondaryTracks(pairs, nil); err == nil {
		t.Fatal("one secondary track assigned to two positions")
	}
	// The receipt authorizes only the other catalog. Outage recovery has
	// its own owner and must never fall through to ordinary secondary links.
	receipt.Code = "local"
	if !receipt.allowsSecondary("musicbrainz") || receipt.allowsSecondary("local") {
		t.Fatal("wrong secondary for Local winner")
	}
	receipt.RecheckID = uuid.New()
	if receipt.allowsSecondary("musicbrainz") {
		t.Fatal("ordinary binding bypassed Local outage recheck")
	}
	receipt.Code, receipt.RecheckID = "musicbrainz", uuid.Nil
	if !receipt.allowsSecondary("local") {
		t.Fatal("Local result excluded after MusicBrainz won")
	}
	group := uuid.New()
	selected := map[string]any{
		"version": MatchingDecisionVersion, "group_id": group, "outcome": "unique",
		"selected_release": map[string]any{"provider_release_id": release.ID, "provider_release_key": "edition"},
		"assignments":      []FrozenMatchingAssignment{{FileMemberID: members[0], ProviderTrackID: release.Tracks[0].ID, Medium: 1, Position: 1}},
	}
	envelope := map[string]any{"evaluation_decision": selected}
	local := LocalCatalogResult{ReleaseIDs: []uuid.UUID{release.ID}, Evidence: mustJSON(envelope)}
	if _, ok := local.secondaryDecision(group); !ok {
		t.Fatal("valid secondary assignment on the intersection rejected")
	}
	outage := uuid.New()
	local.OutageRunID = &outage
	if _, ok := local.secondaryDecision(group); ok {
		t.Fatal("outage evidence accepted as an ordinary Local answer")
	}
	local.OutageRunID = nil
	for _, marker := range []string{"manual_authority", matchingProviderRefreshReviewEvidence} {
		envelope[marker] = map[string]int{"version": 1}
		if marker == "manual_authority" {
			envelope[marker] = map[string]any{"version": 1, "execution_mode": "manual_review", "selected_release_mbid": uuid.New()}
		}
		local.Evidence = mustJSON(envelope)
		if _, ok := local.secondaryDecision(group); ok {
			t.Fatalf("accepted %s for secondary binding", marker)
		}
		delete(envelope, marker)
	}
	for _, outcome := range []string{"review", "tie", "partial"} {
		selected["outcome"] = outcome
		local.Evidence = mustJSON(envelope)
		if _, ok := local.secondaryDecision(group); ok {
			t.Fatalf("accepted %s for secondary binding", outcome)
		}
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
