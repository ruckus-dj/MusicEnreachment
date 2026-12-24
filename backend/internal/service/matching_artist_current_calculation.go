package service

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/google/uuid"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
)

// CalculateCurrentArtistResult scores the detached current artist input with
// the incoming two-pass selector. It supplies no cache or acquisition receipts
// as search evidence and returns no legacy publication fences.
func CalculateCurrentArtistResult(ctx context.Context, input persistence.CurrentArtistCalculationInput) (persistence.CurrentArtistCalculationResult, error) {
	if input.Witness.Recovery {
		return CalculateArtistDeliveryResult(ctx, input, policy.RecoveryPlanVersion)
	}
	return CalculateArtistDeliveryResult(ctx, input, 0)
}

// CalculateArtistDeliveryResult preserves normal artist ranking. Only recovery
// requires an edition winner independent of the final stable-ID tie break.
func CalculateArtistDeliveryResult(ctx context.Context, input persistence.CurrentArtistCalculationInput, recoveryVersion int) (persistence.CurrentArtistCalculationResult, error) {
	var result persistence.CurrentArtistCalculationResult
	if recoveryVersion != 0 && recoveryVersion != policy.RecoveryPlanVersion {
		return result, fmt.Errorf("unsupported recovery version")
	}
	if input.GroupID == uuid.Nil {
		return result, fmt.Errorf("current artist calculation requires a group")
	}
	captures, shortlist, projection := input.ScoringCaptures, input.Witness.ReleaseIDs, input.Projection
	membersForCatalog := persistence.MatchingMembersFromCaptures(captures)
	score := func(ids []string, snapshot persistence.ProviderMatchingSnapshot) ([]MatchingInput, error) {
		accepted := mbcatalog.ArtistSelection{Witness: input.Witness, ReleaseIDs: ids, Projection: snapshot}
		candidates, err := (mbcatalog.Catalog{Artist: &accepted}).Candidates(ctx, membersForCatalog, domain.CacheOnly)
		if err != nil {
			return nil, err
		}
		return scoreCatalog(ctx, captures, candidates, nil)
	}
	layout, err := calculateIncomingMatchingLayoutStage(ctx, captures, shortlist, projection.Releases, input.PairThreshold,
		func() ([]MatchingInput, error) { return score(shortlist, projection) })
	if err != nil {
		return result, err
	}
	tied := false
	if recoveryVersion != 0 && len(shortlist) > 1 && layout.Decision.Status == MatchingLayoutSelectionSelected {
		otherIDs, otherSnapshot := recoveryAlternatives(projection, layout.Decision.ReleaseID)
		other, err := calculateIncomingMatchingLayoutStage(ctx, captures, otherIDs, otherSnapshot.Releases, input.PairThreshold,
			func() ([]MatchingInput, error) {
				return score(otherIDs, otherSnapshot)
			})
		if err != nil {
			return result, err
		}
		tied = RecoveryLayoutsTied(layout.Decision, other.Decision)
		if other.Decision.Status == MatchingLayoutSelectionIndeterminate || tied {
			layout = MatchingLayoutStage{Decision: MatchingLayoutSelection{
				Status: MatchingLayoutSelectionNone, Reason: "recovery has no unambiguous edition winner",
			}}
		}
	}
	// Scoring copies retain the representative's observed raw tags for review,
	// but avoid treating equivalent location observations as conflicting tags.
	view, err := incomingFilesFromCaptures(captures)
	if err != nil {
		return result, err
	}
	members := make([]persistence.IncomingMatchMemberFence, 0, len(view.Files))
	memberIDs := make([]domain.MediaVariantID, 0, len(view.Files))
	for _, file := range view.Files {
		members = append(members, persistence.IncomingMatchMemberFence{FileMemberID: file.VariantID})
		memberIDs = append(memberIDs, file.VariantID)
	}
	core := matchingLayoutReviewCore(projection.Releases, nil, layout)
	if tied {
		core.Outcome = MatchingDecisionOutcomeTie
	}
	decision := MatchingEvaluationDecision{
		Version: matchingDecisionVersion, GroupID: input.GroupID,
		Outcome: core.Outcome, Assignments: []MatchingDecisionAssignment{},
	}
	if layout.ProviderReleaseID != nil {
		decision.SelectedRelease = &MatchingDecisionSelectedRelease{
			ProviderReleaseID: *layout.ProviderReleaseID, ProviderReleaseKey: layout.Decision.ReleaseID,
		}
		decision.Assignments = matchingLayoutReviewAssignments(projection.Releases, layout)
		if len(decision.Assignments) != len(layout.Assignments) {
			return result, fmt.Errorf("current artist calculation omitted selected assignments")
		}
		decision.SplitLeftovers = layout.SplitLeftovers
	}
	evidence, err := json.Marshal(map[string]any{
		"schema_version": 1, "group_decision": core.Decision, "decision_reason": core.Reason,
		"selected_release_key": layout.Decision.ReleaseID, "evaluation_decision": decision,
		"review_proposal": makeMatchingReviewProposal(MatchingEvaluationSnapshot{
			Grouping: IncomingGroupingSnapshot{Files: view.Files}, Provider: projection,
		}, IncomingGroup{ID: input.GroupID}, members, shortlist, layout.Decision.ReleaseID),
	})
	if err != nil {
		return result, fmt.Errorf("encode current artist result evidence: %w", err)
	}
	return persistence.CurrentArtistCalculationResult{
		RecoveryVersion: recoveryVersion,
		GroupID:         input.GroupID, ReleaseIDs: slices.Clone(shortlist), MemberIDs: memberIDs, Evidence: evidence,
	}, nil
}
