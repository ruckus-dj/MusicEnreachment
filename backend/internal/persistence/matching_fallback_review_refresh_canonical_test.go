package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestCanonicalFallbackReviewProvenance(t *testing.T) {
	run := uuid.New()
	first := MatchingFallbackSealCalculationReference{StageIndex: 0, AcquisitionRevision: 3}
	second := MatchingFallbackSealCalculationReference{StageIndex: 1, AcquisitionRevision: 7}
	seal := MatchingFallbackSealAuthority{RunID: run, WaitRevision: 9, Digest: strings.Repeat("a", 64),
		ProofHistory: []MatchingFallbackSealCalculationReference{first, second}}
	valid := canonicalFallbackReviewProvenance{Version: 1, RunID: run, WaitRevision: 9, SealDigest: seal.Digest,
		References: []MatchingFallbackSealCalculationReference{first}, Threshold: "0.5"}
	tests := []struct {
		name       string
		provenance canonicalFallbackReviewProvenance
		marker     bool
		want       bool
	}{
		{name: "valid prefix", provenance: valid, marker: true, want: true},
		{name: "missing marker", provenance: valid},
		{name: "noncanonical threshold", provenance: func() canonicalFallbackReviewProvenance { p := valid; p.Threshold = "0.50"; return p }(), marker: true},
		{name: "wrong run", provenance: func() canonicalFallbackReviewProvenance { p := valid; p.RunID = uuid.New(); return p }(), marker: true},
		{name: "skipped prefix", provenance: func() canonicalFallbackReviewProvenance {
			p := valid
			p.References = []MatchingFallbackSealCalculationReference{second}
			return p
		}(), marker: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			evidence := map[string]any{"canonical_fallback_review": test.provenance, "review_proposal": "not authority"}
			if test.marker {
				evidence["provider_refresh_review"] = map[string]int{"version": 1}
			}
			encoded, err := json.Marshal(evidence)
			if err != nil {
				t.Fatal(err)
			}
			p, ok := decodeCanonicalFallbackReviewProvenance(encoded)
			ok = ok && canonicalFallbackReviewProvenanceMatches(p, seal)
			if ok != test.want {
				t.Fatalf("provenance valid = %v, want %v", ok, test.want)
			}
		})
	}
}

func TestCanonicalFallbackReviewReceiptEqual(t *testing.T) {
	receipt := MatchingFallbackLookupReceipt{RunID: uuid.New(), RequestID: uuid.New()}
	changed := receipt
	changed.RequestID = uuid.New()
	for _, test := range []struct {
		name string
		got  *MatchingFallbackLookupReceipt
		want bool
	}{
		{name: "matching", got: &receipt, want: true},
		{name: "missing", got: nil},
		{name: "different owner", got: &changed},
	} {
		t.Run(test.name, func(t *testing.T) {
			if ok := canonicalFallbackReviewReceiptEqual(receipt, test.got) == nil; ok != test.want {
				t.Fatalf("receipt equality = %v, want %v", ok, test.want)
			}
		})
	}
}

func TestCanonicalFallbackReviewProposalInventory(t *testing.T) {
	group, member, releaseID, trackID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	releaseKey := uuid.NewString()
	releases := []MatchingRelease{{ID: releaseID, ProviderKey: releaseKey, Name: "Album", Complete: true,
		Tracks: []MatchingReleaseTrack{{ID: trackID, Medium: 1, Position: 2}}}}
	proposal := map[string]any{"review_proposal": map[string]any{
		"version": 1, "group_id": group, "selected_release": nil,
		"releases": []any{map[string]any{"provider_release_id": releaseID, "release_id": releaseKey,
			"title": "Album", "tracklist_complete": true, "positions": []any{map[string]any{
				"track_id": trackID, "medium": 1, "position": 2, "displayed_number": "", "recording_id": "", "title": "",
			}}}},
		"files": []any{map[string]any{"file_member_id": member}},
	}}
	evidence, err := json.Marshal(proposal)
	if err != nil {
		t.Fatal(err)
	}
	evaluation := IncomingMatchEvaluation{Groups: []IncomingMatchGroupEvaluation{{GroupID: group,
		Members: []IncomingMatchMemberFence{{FileMemberID: member}}, Evidence: evidence}}}
	if err := validateCanonicalFallbackReviewProposal(evaluation, releases, MatchingLayoutDecision{Status: MatchingLayoutDecisionNone}); err != nil {
		t.Fatalf("valid inventory: %v", err)
	}
	releases[0].Tracks[0].Position++
	if err := validateCanonicalFallbackReviewProposal(evaluation, releases, MatchingLayoutDecision{Status: MatchingLayoutDecisionNone}); err == nil {
		t.Fatal("accepted changed track coordinates")
	}
}

func TestPublishCanonicalFallbackReviewRejectsMissingAuthority(t *testing.T) {
	var repository SetupManagerRepository
	changed, err := repository.PublishCanonicalFallbackMatchingReviewRefresh(context.Background(),
		MatchingCanonicalReviewDrift{}, CanonicalFallbackMatchingReviewScope{}, nil, IncomingMatchEvaluation{})
	if changed || !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("missing authority: changed=%v err=%v", changed, err)
	}
}
