package service

import (
	"context"
	"fmt"

	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

// CheckRecoveryEdition measures a single candidate against the original
// two-pass layout. Its result is not a decision among competitors.
func CheckRecoveryEdition(
	ctx context.Context,
	input persistence.RecoveryDiagnosticInput,
	snapshot persistence.ProviderMatchingSnapshot,
) (MatchingLayoutStage, []MatchingInput, error) {
	if len(snapshot.Releases) != 1 {
		return MatchingLayoutStage{}, nil, fmt.Errorf("expected a single diagnostic release")
	}
	return SelectRecoveryLayout(
		ctx,
		input,
		[]string{snapshot.Releases[0].ProviderKey},
		[]persistence.ProviderMatchingSnapshot{snapshot},
	)
}

// SelectRecoveryLayout compares the entire recovery shortlist in one incoming
// layout stage. Each ID must have its own fully hydrated snapshot in the same order.
func SelectRecoveryLayout(
	ctx context.Context,
	input persistence.RecoveryDiagnosticInput,
	ids []string,
	snapshots []persistence.ProviderMatchingSnapshot,
) (MatchingLayoutStage, []MatchingInput, error) {
	captures, threshold, err := persistence.DecodeMatchingLayoutTarget(
		input.Intent.LayoutTarget, input.Group.ID,
	)
	if err != nil {
		return MatchingLayoutStage{}, nil, err
	}
	if len(ids) != len(snapshots) {
		return MatchingLayoutStage{}, nil, fmt.Errorf("recovery shortlist has %d IDs but %d snapshots", len(ids), len(snapshots))
	}
	releases := make([]catalogdb.MatchingRelease, 0, len(snapshots))
	for i, snapshot := range snapshots {
		if len(snapshot.Releases) != 1 || snapshot.Releases[0].ProviderKey != ids[i] {
			return MatchingLayoutStage{}, nil, fmt.Errorf("expected a single recovery release %q in snapshot %d", ids[i], i)
		}
		releases = append(releases, snapshot.Releases[0])
	}

	var edges []MatchingInput
	stage, err := calculateIncomingMatchingLayoutStage(
		ctx, captures, ids, releases, threshold,
		func() ([]MatchingInput, error) {
			// Only the scored edges are joined; recording evidence stays local to the edition.
			var combined []MatchingInput
			for i, snapshot := range snapshots {
				candidateEdges, err := BuildLayoutMatchingInputs(captures, snapshot, nil, nil)
				if err != nil {
					return nil, fmt.Errorf("score recovery release %q: %w", ids[i], err)
				}
				combined = append(combined, candidateEdges...)
			}
			edges = combined
			return edges, nil
		},
	)
	return stage, edges, err
}

// RecoveryLayoutsTied reports whether the production selector would need its
// stable ID tie-break. Rounded float scores are not reliable for this check.
func RecoveryLayoutsTied(a, b MatchingLayoutSelection) bool {
	return a.Status == MatchingLayoutSelectionSelected && b.Status == MatchingLayoutSelectionSelected &&
		a.ReleaseID != b.ReleaseID && a.FullEdition == b.FullEdition && len(a.Choices) == len(b.Choices) &&
		a.exactScore != nil && b.exactScore != nil && a.exactScore.Cmp(b.exactScore) == 0
}

type MatchingReleaseHeader = domain.MatchingReleaseHeader
type MatchingRetrievalCandidate = domain.MatchingRetrievalCandidate

const MatchingReleaseShortlistLimit = persistence.MatchingReleaseShortlistLimit
