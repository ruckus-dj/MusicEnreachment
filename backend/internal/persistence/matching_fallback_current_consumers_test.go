package persistence

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/matchingpolicy"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

func TestCurrentFallbackPartialSelectionOnlyAfterExhaustion(t *testing.T) {
	t.Parallel()
	groupID, memberID, releaseID, trackID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	key, recording := uuid.NewString(), uuid.NewString()
	stage := 0
	policy := matchingpolicy.CurrentVersion
	evidence, err := json.Marshal(map[string]any{
		"fallback_full_edition": false,
		"evaluation_decision": map[string]any{
			"version": 1, "group_id": groupID, "policy_version": policy, "outcome": "unique",
			"selected_release": map[string]any{"provider_release_id": releaseID, "provider_release_key": key},
			"assignments": []FrozenMatchingAssignment{
				{FileMemberID: memberID, ProviderTrackID: trackID, Medium: 1, Position: 1},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	header := IncomingMatchEvaluationHeader{
		ResultKind: MatchingFallbackCurrentResultKind, GroupID: groupID, PolicyVersion: policy, EvaluationEvidence: evidence,
		CurrentFallbackInput: &CurrentFallbackInputV1{
			Completion: "exhausted", SelectedStageIndex: &stage,
			ScoredStages:      []CurrentFallbackScoredStageV1{{StageIndex: stage, RankedReleaseIDs: []string{key}}},
			TerminalInventory: &CurrentFallbackInventoryV1{StageIndex: stage, ReleaseIDs: []string{key}},
		},
	}
	layout := catalogdb.MatchingRelease{
		ID: releaseID, ProviderKey: key, Complete: true,
		Tracks: []catalogdb.MatchingReleaseTrack{
			{ID: trackID, RecordingProviderKey: recording, Medium: 0, Position: 0},
			{ID: uuid.New(), RecordingProviderKey: uuid.NewString(), Medium: 0, Position: 1},
		},
	}
	decision, full, err := currentFallbackSelectedDecision(header)
	if err != nil || full || !fallbackDecisionFitsCurrentRelease(decision, false, layout) ||
		fallbackDecisionFitsCurrentRelease(decision, true, layout) {
		t.Fatalf("exhausted partial selection is valid for apply only: full=%v decision=%+v err=%v", full, decision, err)
	}
	later := stage + 1
	input := header.CurrentFallbackInput
	input.ScoredStages = append(input.ScoredStages, CurrentFallbackScoredStageV1{
		StageIndex: later, RankedReleaseIDs: []string{key},
	})
	input.TerminalInventory.StageIndex = later
	input.SelectedStageIndex = &later
	if _, _, err := currentFallbackSelectedDecision(header); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("later stage accepted for a winner also seen in the first stage: %v", err)
	}
	input.SelectedStageIndex = &stage
	if _, _, err := currentFallbackSelectedDecision(header); err != nil {
		t.Fatalf("first stage provenance rejected for a winner seen again later: %v", err)
	}
	header.CurrentFallbackInput.Completion, header.CurrentFallbackInput.TerminalInventory = "full_edition", nil
	if _, _, err := currentFallbackSelectedDecision(header); !errors.Is(err, ErrIncomingMatchConflict) {
		t.Fatalf("early selection accepted without full coverage assertion: %v", err)
	}
}
