package service

import (
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

func TestMatchingApplyRecoveryRejectsTiedCompetitorWithoutRunHistory(t *testing.T) {
	t.Parallel()
	input := persistence.CurrentArtistCalculationInput{
		GroupID: uuid.New(), PairThreshold: .7,
		ScoringCaptures: []persistence.IncomingGroupingCapture{matchingLayoutIncomingCapture(domain.MediaVariantID{1}, uuid.New(), 1)},
		Witness:         persistence.CurrentArtistInputV1{ReleaseIDs: []string{"a", "b"}},
		Projection: persistence.ProviderMatchingSnapshot{Releases: []catalogdb.MatchingRelease{
			matchingLayoutIncomingRelease("a", 1, "{}"), matchingLayoutIncomingRelease("b", 1, "{}"),
		}},
	}
	addDirectRecordings(&input.Projection)
	header := persistence.IncomingMatchEvaluationHeader{ResultKind: persistence.MatchingArtistCurrentResultKind, CurrentArtistInput: &input.Witness}
	for _, tc := range []struct {
		recovery bool
		want     MatchingEvaluationDecisionOutcome
	}{
		{false, MatchingDecisionOutcomeUnique}, {true, MatchingDecisionOutcomeTie},
	} {
		header.CurrentArtistInput.Recovery = tc.recovery
		raw, err := RecalculateMatchingApply(t.Context(), input, header)
		if err != nil {
			t.Fatal(err)
		}
		decision, err := DecodeMatchingDecision(raw)
		if err != nil || decision.Outcome != tc.want {
			t.Fatalf("recovery=%t: got %q, want %q, err=%v", tc.recovery, decision.Outcome, tc.want, err)
		}
	}
}
