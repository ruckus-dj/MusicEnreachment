package main

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestReplayCountsOnlyKnownResultsInBaseline(t *testing.T) {
	evidence := json.RawMessage(`{"evaluation_decision":{"version":1,"group_id":"11111111-1111-4111-8111-111111111111","policy_version":"` + matching.MatchingPolicyVersion + `","outcome":"review","assignments":[]}}`)
	var report totals
	for _, kind := range []string{persistence.MatchingProviderFencedResultKind, "invalid"} {
		report.addRow(row{Kind: kind, Evidence: evidence, Members: []uuid.UUID{uuid.New()}})
	}
	if report != (totals{ProviderFencedRows: 1, InvalidRows: 1, BaselineFiles: 1, BaselineReview: 1}) {
		t.Fatalf("unexpected replay counts: %+v", report)
	}
}
