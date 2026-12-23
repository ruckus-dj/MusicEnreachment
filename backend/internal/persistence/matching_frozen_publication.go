package persistence

import (
	"errors"
	"sort"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

// FrozenMatchingEvaluation is the selected layout and assignments built from
// the provider projection supplied to Local recheck.
type FrozenMatchingEvaluation struct {
	Outcome         string                     `json:"outcome"`
	Decision        string                     `json:"decision"`
	Reason          string                     `json:"reason"`
	SelectedRelease string                     `json:"selected_release,omitempty"`
	Assignments     []FrozenMatchingAssignment `json:"assignments"`
}

type FrozenMatchingAssignment struct {
	FileMemberID    uuid.UUID `json:"file_member_id"`
	ProviderTrackID uuid.UUID `json:"provider_track_id"`
	Medium          int       `json:"medium"`
	Position        int       `json:"position"`
}

// FrozenMatchingReviewReleases converts accepted zero-based provider ordinals
// to the one-based representation used by review and apply.
func FrozenMatchingReviewReleases(releases []catalogdb.MatchingRelease) []catalogdb.MatchingRelease {
	copied := append([]catalogdb.MatchingRelease(nil), releases...)
	for i := range copied {
		copied[i].Tracks = append([]catalogdb.MatchingReleaseTrack(nil), releases[i].Tracks...)
		for j := range copied[i].Tracks {
			copied[i].Tracks[j].Medium++
			copied[i].Tracks[j].Position++
		}
	}
	return copied
}

// BuildFrozenMatchingLayoutEvaluation projects a sealed result onto a
// one-based review inventory. Coordinates are display data, not identity.
func BuildFrozenMatchingLayoutEvaluation(decision *MatchingLayoutDecision, releases []catalogdb.MatchingRelease) (FrozenMatchingEvaluation, error) {
	result := FrozenMatchingEvaluation{Outcome: "review", Decision: "review", Assignments: []FrozenMatchingAssignment{}}
	if decision == nil {
		result.Reason = "no provider query was available"
		return result, nil
	}
	if err := decision.validate(); err != nil {
		return FrozenMatchingEvaluation{}, err
	}
	result.Reason = decision.Reason
	if decision.Status != MatchingLayoutDecisionSelected {
		return result, nil
	}
	var selected *catalogdb.MatchingRelease
	for i := range releases {
		if releases[i].ID != *decision.ProviderReleaseID {
			continue
		}
		if selected != nil {
			return FrozenMatchingEvaluation{}, errors.New("sealed layout release is duplicated in the review inventory")
		}
		selected = &releases[i]
	}
	if selected == nil || selected.ProviderKey == "" || !selected.Complete {
		return FrozenMatchingEvaluation{}, errors.New("sealed layout release is absent or incomplete in the review inventory")
	}
	tracks := make(map[uuid.UUID]catalogdb.MatchingReleaseTrack, len(selected.Tracks))
	for _, track := range selected.Tracks {
		if track.ID == uuid.Nil || track.Medium < 1 || track.Position < 1 || tracks[track.ID].ID != uuid.Nil {
			return FrozenMatchingEvaluation{}, errors.New("sealed layout release has an invalid track identity or coordinate")
		}
		tracks[track.ID] = track
	}
	result.Outcome, result.Decision, result.SelectedRelease = "unique", "apply", selected.ProviderKey
	for _, assignment := range decision.Assignments {
		track, ok := tracks[assignment.ProviderTrackID]
		if !ok {
			return FrozenMatchingEvaluation{}, errors.New("sealed layout assignment is outside the selected release")
		}
		result.Assignments = append(result.Assignments, FrozenMatchingAssignment{
			FileMemberID: assignment.FileMemberID, ProviderTrackID: track.ID, Medium: track.Medium, Position: track.Position,
		})
	}
	sort.Slice(result.Assignments, func(i, j int) bool {
		return result.Assignments[i].FileMemberID.String() < result.Assignments[j].FileMemberID.String()
	})
	return result, nil
}

// FrozenMatchingReviewInventory preserves the full captured target and provider
// layouts. It is intentionally not a projection of only selected candidates.
