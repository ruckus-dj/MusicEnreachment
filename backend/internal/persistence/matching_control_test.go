package persistence

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

func TestMatchingControlDistinguishesUnknownInventoryFromInvalidKind(t *testing.T) {
	e := controlEvaluation{ResultKind: MatchingProviderFencedResultKind}
	if kind, err := e.classify(t.Context(), bun.Tx{}); err != nil || kind != "unknown" {
		t.Fatalf("provider-fenced inventory = %q, %v", kind, err)
	}
	// Missing replay input is not evidence that a completed search was empty.
	fallback := &CurrentFallbackInputV1{Completion: "exhausted",
		ScoredStages:      []CurrentFallbackScoredStageV1{{RankedReleaseIDs: []string{}}},
		TerminalInventory: &CurrentFallbackInventoryV1{},
	}
	e = controlEvaluation{ResultKind: MatchingFallbackCurrentResultKind, Fallback: fallback}
	if kind, err := e.classify(t.Context(), bun.Tx{}); err != nil || kind != "unknown" {
		t.Fatalf("missing terminal inventory = %q, %v", kind, err)
	}
	fallback.TerminalInventory.ReleaseIDs = []string{}
	if kind, err := e.classify(t.Context(), bun.Tx{}); err != nil || kind != "no_candidate" {
		t.Fatalf("empty terminal inventory = %q, %v", kind, err)
	}
	fallback.ScoredStages[0].RankedReleaseIDs = nil
	if kind, err := e.classify(t.Context(), bun.Tx{}); err != nil || kind != "unknown" {
		t.Fatalf("missing ranked candidates = %q, %v", kind, err)
	}
	const key = "11111111-1111-4111-8111-111111111111"
	e.Outcome = "unique"
	fallback.ScoredStages[0].RankedReleaseIDs = []string{key}
	if kind, err := e.classify(t.Context(), bun.Tx{}); err != nil || kind != "unknown" {
		t.Fatalf("unique outcome without a selected stage = %q, %v", kind, err)
	}
	selected := 99
	fallback.Completion = "full_edition"
	fallback.TerminalInventory = nil
	fallback.SelectedStageIndex = &selected
	e.GroupID = uuid.MustParse(key)
	e.Evidence = []byte(`{"fallback_full_edition":true,"evaluation_decision":{
		"version":1,"group_id":"` + key + `","outcome":"unique",
		"selected_release":{"provider_release_id":"` + key + `","provider_release_key":"` + key + `"},
		"assignments":[{"provider_track_id":"` + key + `","medium":1,"position":1,
		"file_member_id":"0000000000000000000000000000000000000000000000000000000000000000"}]}}`)
	if kind, err := e.classify(t.Context(), bun.Tx{}); err != nil || kind != "unknown" {
		t.Fatalf("selected absent stage = %q, %v", kind, err)
	}
	selected = 0
	if _, err := currentFallbackScope(IncomingMatchEvaluationHeader{
		GroupID: e.GroupID, ResultKind: e.ResultKind, CurrentFallbackInput: fallback, EvaluationEvidence: e.Evidence,
	}); err != nil {
		t.Fatalf("valid selection rejected: %v", err)
	}
	e.ResultKind = "invalid"
	if _, err := e.classify(t.Context(), bun.Tx{}); !errors.Is(err, errInvalidMatchingResultKind) {
		t.Fatalf("invalid result kind returned %v", err)
	}
}

func TestMatchingControlContentAndSnapshot(t *testing.T) {
	control := func(id byte) MatchingControl {
		c := MatchingControl{facts: make(map[controlFact]int), content: make(map[controlFact]int)}
		c.inventory("local_position")[controlFact{kind: "local_position", digest: [32]byte{id}}]++
		c.inventory("position_content")[controlFact{kind: "position_content"}]++
		return c
	}
	a, b := control(1), control(2)
	if !a.Equal(b) || a.SameSnapshot(b) || !a.SameSnapshot(control(1)) {
		t.Fatal("regenerated identity must affect only the snapshot")
	}
	b.inventory("position_content")[controlFact{kind: "position_content"}]++
	if a.Equal(b) || a.SameSnapshot(b) {
		t.Fatal("content comparison missed duplicate position")
	}
}
