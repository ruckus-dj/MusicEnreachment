package persistence

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// prepareArtistMatchingLeftovers narrows only materialization. The caller has
// already locked and validated the full original target, including the omitted
// sources, and will save the links and fork in the same transaction.
func prepareArtistMatchingLeftovers(
	ctx context.Context, tx bun.Tx, header IncomingMatchEvaluationHeader, group IncomingMatchGroupEvaluation,
	decision persistedMatchingDecision, fence IncomingMatchProviderFence,
) (IncomingMatchGroupEvaluation, MatchingApplyInputSnapshotV2, error) {
	if header.FenceVersion != 2 || header.TargetRunID == uuid.Nil || len(header.TargetCaptureDigest) != 32 ||
		!decision.SplitLeftovers || len(decision.Assignments) == 0 || len(decision.Assignments) >= len(group.Members) {
		return group, MatchingApplyInputSnapshotV2{}, ErrIncomingMatchConflict
	}
	artist, err := hasAcceptedArtistResponses(ctx, tx, header.TargetRunID)
	if err != nil {
		return group, MatchingApplyInputSnapshotV2{}, err
	}
	if !artist {
		return group, MatchingApplyInputSnapshotV2{}, ErrIncomingMatchConflict
	}
	selected := decision.SelectedRelease
	var releases []MatchingRelease
	if err := readMatchingReleases(ctx, tx, fence.ProviderSourceID, fence.ProviderID, []string{selected.ProviderReleaseKey}, &releases); err != nil {
		return group, MatchingApplyInputSnapshotV2{}, err
	}
	if len(releases) != 1 || releases[0].ID != selected.ProviderReleaseID || !matchingReleaseAllowsLeftovers(releases[0]) {
		return group, MatchingApplyInputSnapshotV2{}, ErrIncomingMatchConflict
	}
	if err := matchingDecisionCoversWholeSelectedTracklist(decision, releases[0]); err != nil {
		return group, MatchingApplyInputSnapshotV2{}, fmt.Errorf("validate full artist edition: %v: %w", err, ErrIncomingMatchConflict)
	}
	assigned := make(map[uuid.UUID]bool, len(decision.Assignments))
	for _, assignment := range decision.Assignments {
		assigned[assignment.FileMemberID] = true
	}
	materialization := group
	materialization.Members = make([]IncomingMatchMemberFence, 0, len(assigned))
	omitted := make([]MatchingApplySnapshotOmittedMember, 0, len(group.Members)-len(assigned))
	for _, member := range group.Members {
		if assigned[member.FileMemberID] {
			materialization.Members = append(materialization.Members, member)
			continue
		}
		omitted = append(omitted, MatchingApplySnapshotOmittedMember{
			FileMemberID: member.FileMemberID, WorkID: member.WorkID, SourceSHA256: hex.EncodeToString(member.SourceSHA256),
		})
	}
	if len(materialization.Members) != len(assigned) || len(omitted) == 0 {
		return group, MatchingApplyInputSnapshotV2{}, ErrIncomingMatchConflict
	}
	return materialization, MatchingApplyInputSnapshotV2{
		Authority:     MatchingApplySnapshotAuthorityV2{GroupID: group.GroupID, TargetCaptureDigest: hex.EncodeToString(header.TargetCaptureDigest)},
		TargetCapture: header.TargetCapture,
		Omitted:       omitted,
	}, nil
}

func matchingReleaseAllowsLeftovers(release MatchingRelease) bool {
	var fields struct {
		Group struct {
			PrimaryType string `json:"primary-type"`
		} `json:"release-group"`
	}
	return len(release.Tracks) > 1 &&
		json.Unmarshal(release.Fields, &fields) == nil &&
		strings.EqualFold(strings.TrimSpace(fields.Group.PrimaryType), "album")
}
