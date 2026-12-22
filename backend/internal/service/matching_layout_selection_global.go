package service

import (
	"context"
	"fmt"
	"math/big"
)

// SelectGlobalMatchingLayout selects from all supplied editions, without a
// shortlist limit. Release layouts must be deduplicated by provider key. The
// existing solver's assignments for all members rank by exact pair mean (80%)
// and unique edition positions occupied (20%). Only when no edition can assign
// every member may an eligible complete-edition split win, most files first.
// Score reports the winning weighted score; the exact pair sum is retained
// separately.
func SelectGlobalMatchingLayout(
	ctx context.Context, input MatchingGroupEvaluationInput, threshold float64,
) (MatchingLayoutSelection, error) {
	selection, _, err := SelectGlobalMatchingLayoutWithTie(ctx, input, threshold)
	return selection, err
}

// SelectGlobalMatchingLayoutWithTie returns the deterministic winner and
// whether another edition has the same exact rank before breaking ties by
// provider key. Recovery callers can send such ties to review instead.
func SelectGlobalMatchingLayoutWithTie(
	ctx context.Context, input MatchingGroupEvaluationInput, threshold float64,
) (MatchingLayoutSelection, bool, error) {
	if err := ctx.Err(); err != nil {
		return MatchingLayoutSelection{}, false, err
	}
	if !validMatchingConfidence(threshold) {
		return MatchingLayoutSelection{}, false, fmt.Errorf("matching layout selection threshold must be between 0 and 1")
	}
	for _, member := range input.Members {
		if input.ConflictingFingerprints[member.FileMemberID] {
			return MatchingLayoutSelection{
				Status: MatchingLayoutSelectionNone,
				Reason: "a member has conflicting saved fingerprint identities",
			}, false, nil
		}
	}
	for _, release := range input.ReleaseLayouts {
		if !release.Complete {
			return MatchingLayoutSelection{
				Status: MatchingLayoutSelectionIndeterminate,
				Reason: "an edition has no complete tracklist",
			}, false, nil
		}
	}

	layouts, scales, err := buildMatchingSelectionLayouts(input, threshold)
	if err != nil {
		return MatchingLayoutSelection{}, false, err
	}
	for _, layout := range layouts {
		if scales[layout.releaseID].overflow {
			return MatchingLayoutSelection{
				Status: MatchingLayoutSelectionIndeterminate,
				Reason: fmt.Sprintf("layout %q dynamic score range exceeds the exact solver", layout.releaseID),
			}, false, nil
		}
	}

	best, tied, err := rankGlobalMatchingLayouts(ctx, layouts, scales, nil)
	if err != nil || best.Status != MatchingLayoutSelectionNone {
		return best, tied, err
	}
	return rankGlobalMatchingLayouts(ctx, layouts, scales, matchingLayoutSplitEligible(input.ReleaseLayouts, input.Inputs))
}

func rankGlobalMatchingLayouts(
	ctx context.Context,
	layouts []*matchingExperimentLayout,
	scales map[string]matchingLayoutSelectionScale,
	splitEligible map[string]bool,
) (MatchingLayoutSelection, bool, error) {
	best := MatchingLayoutSelection{
		Status: MatchingLayoutSelectionNone,
		Reason: "no qualifying assignment covers all source files or an eligible edition",
	}
	var bestRank *big.Rat
	var tied bool
	// Layouts are ordered by provider key, so keep the earlier layout on ties.
	for _, layout := range layouts {
		if err := ctx.Err(); err != nil {
			return MatchingLayoutSelection{}, false, err
		}
		total := len(layout.positions)
		if total == 0 {
			continue
		}
		var outcome matchingLayoutSelectionOutcome
		var err error
		if splitEligible == nil {
			outcome, err = layout.selectMatchingLayout(ctx)
		} else {
			if total < 2 || total >= len(layout.rows) || !splitEligible[layout.releaseID] {
				continue
			}
			outcome, err = layout.selectFullEditionLayout(ctx)
		}
		if err != nil {
			return MatchingLayoutSelection{}, false, err
		}
		if outcome.indeterminate {
			return MatchingLayoutSelection{
				Status: MatchingLayoutSelectionIndeterminate,
				Reason: outcome.reason,
			}, false, nil
		}
		if !outcome.usable || len(outcome.choices) < len(best.Choices) {
			continue
		}
		// The choice ID includes both the medium and the track position.
		occupied := make(map[string]struct{}, len(outcome.choices))
		for _, choice := range outcome.choices {
			occupied[choice] = struct{}{}
		}
		sum := scales[layout.releaseID].exactSum(outcome.score)
		rank := globalMatchingLayoutRank(sum, len(outcome.choices), len(occupied), total)
		if bestRank != nil && len(outcome.choices) == len(best.Choices) {
			switch rank.Cmp(bestRank) {
			case -1:
				continue
			case 0:
				tied = true
				continue
			}
		}
		score, _ := rank.Float64()
		best = MatchingLayoutSelection{
			Status:    MatchingLayoutSelectionSelected,
			ReleaseID: layout.releaseID,
			Choices:   outcome.choices,
			Score:     score,
			// A full-edition receipt requires exactly one file per position.
			// Copies may cover 100% without authorizing that receipt.
			FullEdition: len(occupied) == total && len(outcome.choices) == total,
			exactScore:  sum,
		}
		bestRank, tied = rank, false
	}
	return best, tied, nil
}

func globalMatchingLayoutRank(sum *big.Rat, files, occupied, total int) *big.Rat {
	mean := new(big.Rat).Quo(sum, big.NewRat(int64(files), 1))
	mean.Mul(mean, big.NewRat(4, 5))
	coverage := big.NewRat(int64(occupied), int64(total))
	coverage.Mul(coverage, big.NewRat(1, 5))
	return mean.Add(mean, coverage)
}
