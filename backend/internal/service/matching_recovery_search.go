package service

import (
	"context"
	"fmt"

	"github.com/ruckus/MusicEnreachment/backend/internal/catalog"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

// CheckRecoveryEdition measures a single candidate against the catalog
// layout. Its result is not a decision among competitors.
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

	candidates := catalog.Candidates{Layouts: releases, Shortlist: ids}
	for _, snapshot := range snapshots {
		edition, err := (catalog.Candidates{Layouts: snapshot.Releases}).Restore(snapshot.Source.ProviderID, catalogdb.SnapshotReader{ProviderCode: "musicbrainz"})
		if err != nil {
			return MatchingLayoutStage{}, nil, err
		}
		candidates.Releases = append(candidates.Releases, edition.Releases...)
	}
	return calculateMatchingLayout(ctx, captures, candidates, matchingScoringOptions{threshold: threshold}, true)
}

// RecoveryLayoutsTied reports whether the production selector would need its
// stable ID tie-break.
func RecoveryLayoutsTied(a, b MatchingLayoutSelection) bool {
	return a.Status == MatchingLayoutSelectionSelected && b.Status == MatchingLayoutSelectionSelected &&
		a.ReleaseID != b.ReleaseID && a.Score == b.Score
}

type MatchingReleaseHeader = domain.MatchingReleaseHeader
type MatchingRetrievalCandidate = domain.MatchingRetrievalCandidate

const MatchingReleaseShortlistLimit = persistence.MatchingReleaseShortlistLimit
