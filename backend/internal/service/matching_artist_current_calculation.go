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
// the shared catalog selector. It supplies no cache or acquisition receipts
// as search evidence and returns no legacy publication fences.
func CalculateCurrentArtistResult(ctx context.Context, input persistence.CurrentArtistCalculationInput) (persistence.CurrentArtistCalculationResult, error) {
	if input.Witness.Recovery {
		return CalculateArtistDeliveryResult(ctx, input, policy.RecoveryPlanVersion)
	}
	return CalculateArtistDeliveryResult(ctx, input, 0)
}

// CalculateArtistDeliveryResult uses the same ranking for normal and recovery searches.
func CalculateArtistDeliveryResult(ctx context.Context, input persistence.CurrentArtistCalculationInput, recoveryVersion int) (persistence.CurrentArtistCalculationResult, error) {
	return calculateArtist(ctx, input, recoveryVersion, nil)
}

func calculateArtist(ctx context.Context, input persistence.CurrentArtistCalculationInput, recoveryVersion int, reserve func(string) error) (persistence.CurrentArtistCalculationResult, error) {
	var result persistence.CurrentArtistCalculationResult
	if recoveryVersion != 0 && recoveryVersion != policy.RecoveryPlanVersion {
		return result, fmt.Errorf("unsupported recovery version")
	}
	if input.GroupID == uuid.Nil {
		return result, fmt.Errorf("current artist calculation requires a group")
	}
	captures, shortlist, projection := input.ScoringCaptures, input.Witness.ReleaseIDs, input.Projection
	membersForCatalog := persistence.MatchingMembersFromCaptures(captures)
	accepted := mbcatalog.ArtistSelection{Witness: input.Witness, ReleaseIDs: shortlist, Projection: projection}
	candidates, err := (mbcatalog.Catalog{Artist: &accepted}).Candidates(ctx, membersForCatalog, domain.CacheOnly)
	if err != nil {
		return result, err
	}
	key, err := automaticScoreKey(captures, candidates, input.PairThreshold)
	if err != nil {
		return result, err
	}
	if reserve != nil && key != "" && len(candidates.Layouts) > 0 {
		if err := reserve(key); err != nil {
			return result, err
		}
	}
	layout, err := CalculateMatchingLayoutStage(ctx, captures, candidates, nil, input.PairThreshold)
	if err != nil {
		return result, err
	}
	core := matchingLayoutReviewCore(projection.Releases, nil, layout)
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
	}
	result, err = artistEvidence(input, recoveryVersion, key, decision, string(core.Decision), core.Reason)
	if err == nil && reserve != nil && key != "" && len(candidates.Layouts) > 0 {
		result.Scored = &persistence.ArtistScoreDecision{
			Key: key, Outcome: string(decision.Outcome), GroupDecision: string(core.Decision),
			Reason: core.Reason, Assignments: decision.Assignments, ReleaseID: layout.ProviderReleaseID,
		}
	}
	return result, err
}

// RebuildArtistEvidence projects every competitor from the locked input. It
// never reserves or scores, including when the old decision was negative.
func RebuildArtistEvidence(ctx context.Context, input persistence.CurrentArtistCalculationInput, recoveryVersion int, saved persistence.ArtistScoreDecision) (persistence.CurrentArtistCalculationResult, string, error) {
	key, err := MatchingApplyKey(ctx, input, persistence.IncomingMatchEvaluationHeader{
		ResultKind: persistence.MatchingArtistCurrentResultKind, CurrentArtistInput: &input.Witness,
	})
	if err != nil || key != saved.Key {
		return persistence.CurrentArtistCalculationResult{}, key, err
	}
	decision := MatchingEvaluationDecision{
		Version: matchingDecisionVersion, GroupID: input.GroupID,
		Outcome: MatchingEvaluationDecisionOutcome(saved.Outcome), Assignments: saved.Assignments,
	}
	if saved.ReleaseID != nil {
		for _, release := range input.Projection.Releases {
			if release.ID == *saved.ReleaseID {
				decision.SelectedRelease = &MatchingDecisionSelectedRelease{ProviderReleaseID: release.ID, ProviderReleaseKey: release.ProviderKey}
				break
			}
		}
		if decision.SelectedRelease == nil {
			return persistence.CurrentArtistCalculationResult{}, key, fmt.Errorf("current artist selection outside shortlist")
		}
	}
	result, err := artistEvidence(input, recoveryVersion, key, decision, saved.GroupDecision, saved.Reason)
	return result, key, err
}

func artistEvidence(input persistence.CurrentArtistCalculationInput, recoveryVersion int, key string, decision MatchingEvaluationDecision, groupDecision, reason string) (persistence.CurrentArtistCalculationResult, error) {
	var result persistence.CurrentArtistCalculationResult
	captures, shortlist, projection := input.ScoringCaptures, input.Witness.ReleaseIDs, input.Projection
	selected := ""
	if decision.SelectedRelease != nil {
		selected = decision.SelectedRelease.ProviderReleaseKey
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
	evidence, err := json.Marshal(map[string]any{
		"automatic_score_key": key,
		"schema_version":      1, "group_decision": groupDecision, "decision_reason": reason,
		"selected_release_key": selected, "evaluation_decision": decision,
		"review_proposal": makeMatchingReviewProposal(MatchingEvaluationSnapshot{
			Grouping: IncomingGroupingSnapshot{Files: view.Files}, Provider: projection,
		}, IncomingGroup{ID: input.GroupID}, members, shortlist, selected),
	})
	if err != nil {
		return result, fmt.Errorf("encode current artist result evidence: %w", err)
	}
	return persistence.CurrentArtistCalculationResult{
		RecoveryVersion: recoveryVersion,
		GroupID:         input.GroupID, ReleaseIDs: slices.Clone(shortlist), MemberIDs: memberIDs, Evidence: evidence,
	}, nil
}
