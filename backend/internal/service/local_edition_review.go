package service

import (
	"context"
	"slices"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/catalog"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

// A settled generation has no outstanding provider search. Only a positive
// result warrants comparing the new contender with the ordinary Local winner.
func (service *IncomingMatchingReconciliation) reviewLocalEditions(ctx context.Context, groupID uuid.UUID, generation int64) error {
	changes, err := service.localFallback.ReadLocalEditionChanges(ctx, groupID, generation, true)
	if err != nil || changes == nil {
		return err
	}
	target, err := service.localFallback.CaptureMatchingLayoutTarget(ctx, groupID)
	if err != nil {
		return err
	}
	layout, err := service.changedLocalLayout(ctx, target, changes, true)
	if err != nil {
		return err
	}
	result := persistence.LocalCatalogResult{LayoutTarget: target.Evidence}
	if changes.RefreshMiss || layout.Stage.Decision.Status == MatchingLayoutSelectionSelected {
		result, _, err = localSearchResult(groupID, target, layout)
		if err != nil {
			return err
		}
	}
	result.Changes = changes
	return service.localFallback.SaveLocalCatalogResult(ctx, groupID, generation, result)
}

func scoreLocalEditions(ctx context.Context, target persistence.MatchingLayoutTarget, rows []catalogdb.MatchingRelease) (MatchingLocalLayoutStage, error) {
	if len(rows) == 0 {
		return MatchingLocalLayoutStage{Stage: MatchingLayoutStage{Decision: MatchingLayoutSelection{Status: MatchingLayoutSelectionNone}}}, nil
	}
	keys := make([]string, len(rows))
	for i, row := range rows {
		keys[i] = row.ProviderKey
	}
	candidates, err := (catalog.Candidates{Shortlist: keys, Layouts: rows}).Restore(uuid.Nil, catalogdb.SnapshotReader{ProviderCode: "local"})
	if err != nil {
		return MatchingLocalLayoutStage{}, err
	}
	stage, err := CalculateMatchingLayoutStage(ctx, target.Captures, candidates, nil, target.Threshold)
	if err != nil {
		return MatchingLocalLayoutStage{}, err
	}
	return MatchingLocalLayoutStage{Stage: stage, Assignments: matchingLayoutReviewAssignments(rows, stage)}, nil
}

func (service *IncomingMatchingReconciliation) changedLocalLayout(ctx context.Context, target persistence.MatchingLayoutTarget,
	changes *persistence.LocalEditionChanges, settled bool,
) (MatchingLocalLayoutStage, error) {
	var challenger *uuid.UUID
	if changes != nil && len(changes.Layouts.Releases) == 0 && settled && !changes.RefreshMiss {
		return MatchingLocalLayoutStage{}, nil
	}
	if changes != nil && len(changes.Layouts.Releases) > 0 {
		changed, err := scoreLocalEditions(ctx, target, publishableLocalRows(changes.Unpublishable, changes.Layouts.Releases))
		if err != nil {
			return changed, err
		}
		if changed.Stage.Decision.Status == MatchingLayoutSelectionIndeterminate {
			return changed, persistence.ErrIncomingMatchConflict
		}
		challenger = changed.Stage.ProviderReleaseID
		if challenger == nil && settled && !changes.RefreshMiss {
			return changed, nil
		}
	}
	ordinary, err := service.localCatalog.CalculateLayout(ctx, target.Captures, target.Threshold)
	if err != nil || changes == nil {
		return ordinary, err
	}
	// An older edition outside this batch can also lack an artist.
	changes.ShortlistIDs = ordinary.ReleaseIDs
	changes.Excluded, err = service.localFallback.UnpublishableLocalEditions(ctx, ordinary.ReleaseIDs)
	if err != nil {
		return ordinary, err
	}
	if winner := ordinary.Stage.ProviderReleaseID; winner != nil && changes.Excluded[*winner] {
		selection, err := service.localFallback.LocalEditionFinalists(ctx, ordinary.ReleaseIDs)
		if err != nil {
			return ordinary, err
		}
		if selection.HeaderDigest != ordinary.HeaderDigest || selection.Layouts.Digest != ordinary.LayoutDigest {
			return ordinary, persistence.ErrIncomingMatchConflict
		}
		valid, err := scoreLocalEditions(ctx, target, publishableLocalRows(changes.Excluded, selection.Layouts.Releases))
		if err != nil {
			return ordinary, err
		}
		ordinary.Stage, ordinary.Assignments = valid.Stage, valid.Assignments
	}
	if challenger == nil || slices.Contains(ordinary.ReleaseIDs, *challenger) {
		return ordinary, err
	}
	if ordinary.Stage.Decision.Status == MatchingLayoutSelectionIndeterminate {
		return ordinary, persistence.ErrIncomingMatchConflict
	}
	// The catalog shortlist is bounded. Keep its winner even when the new
	// edition was outside the header ranking, then use the same tie-break.
	ids := []uuid.UUID{*challenger}
	if incumbent := ordinary.Stage.ProviderReleaseID; incumbent != nil {
		ids = append(ids, *incumbent)
	}
	finalists, err := service.localFallback.LocalEditionFinalists(ctx, ids)
	if err != nil {
		return MatchingLocalLayoutStage{}, err
	}
	if finalists.HeaderDigest != ordinary.HeaderDigest {
		return MatchingLocalLayoutStage{}, persistence.ErrIncomingMatchConflict
	}
	changes.Ordinary = &persistence.LocalCatalogResult{HeaderDigest: ordinary.HeaderDigest, ReleaseIDs: ordinary.ReleaseIDs, LayoutDigest: ordinary.LayoutDigest}
	layout, err := scoreLocalEditions(ctx, target, finalists.Layouts.Releases)
	if err != nil {
		return layout, err
	}
	layout.HeaderDigest, layout.LayoutDigest, layout.ReleaseIDs = finalists.HeaderDigest, finalists.Layouts.Digest, ids
	return layout, nil
}

func publishableLocalRows(excluded map[uuid.UUID]bool, rows []catalogdb.MatchingRelease) []catalogdb.MatchingRelease {
	if len(excluded) == 0 {
		return rows
	}
	return slices.DeleteFunc(slices.Clone(rows), func(row catalogdb.MatchingRelease) bool {
		return excluded[row.ID]
	})
}
