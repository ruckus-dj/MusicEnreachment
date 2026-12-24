package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/uptrace/bun"
)

// IncomingActiveRevision binds a revision from the raw grouping projection to
// the exact ready subset that can still be matched. Keeping the raw revision
// inside this witness avoids a second version of the capture identity hash.
func IncomingActiveRevision(raw string, readyCount int, active []domain.IncomingMemberID) string {
	if len(active) == readyCount {
		return raw
	}
	members := slices.Clone(active)
	slices.SortFunc(members, func(a, b domain.IncomingMemberID) int { return strings.Compare(a.String(), b.String()) })
	hash := sha256.New()
	_, _ = hash.Write([]byte("melo:incoming-active:v1\x00" + raw + "\x00"))
	for _, member := range members {
		_, _ = hash.Write([]byte(member.String()))
	}
	return hex.EncodeToString(hash.Sum(nil))
}

type incomingActiveGroupFence struct {
	RawRevision          string
	ActiveRevision       string
	ActiveMembers        []domain.MediaVariantID
	ActiveUnreadyMembers []domain.IncomingMemberID
}

func incomingEvaluationMatchesActiveMembers(ctx context.Context, db bun.IDB, header IncomingMatchEvaluationHeader, fence incomingActiveGroupFence) (bool, error) {
	if header.ResultKind == MatchingProviderFencedResultKind {
		return incomingEvaluationMatchesRevisionAndMembers(ctx, db, header, fence)
	}
	// Current display reads use the actual active membership.
	if header.CurrentArtistInput == nil && header.CurrentFallbackInput == nil {
		return false, nil
	}
	return incomingEvaluationMembersEqual(ctx, db, header.GroupID, fence.ActiveMembers)
}

func incomingEvaluationMatchesRevisionAndMembers(ctx context.Context, db bun.IDB, header IncomingMatchEvaluationHeader, fence incomingActiveGroupFence) (bool, error) {
	revision := fence.RawRevision
	if header.MatchingAuthorityMode == "manual_review" {
		revision = fence.ActiveRevision
	}
	if revision != header.GroupRevision {
		return false, nil
	}
	return incomingEvaluationMembersEqual(ctx, db, header.GroupID, fence.ActiveMembers)
}

func incomingEvaluationMembersEqual(ctx context.Context, db bun.IDB, groupID uuid.UUID, members []domain.MediaVariantID) (bool, error) {
	if len(members) == 0 {
		return false, nil
	}
	var evaluated []domain.MediaVariantID
	if err := db.NewRaw(`SELECT file_member_id FROM incoming_match_evaluation_member WHERE group_id=? ORDER BY file_member_id`, groupID).Scan(ctx, &evaluated); err != nil {
		return false, fmt.Errorf("read members of incoming evaluation: %w", err)
	}
	return slices.Equal(evaluated, members), nil
}

// The caller holds the exact source evidence before taking the group row lock.
// Raw membership remains the witness for historical seals and unlink scope.
func readIncomingActiveGroupFence(ctx context.Context, tx bun.Tx, groupID uuid.UUID, locking bool) (incomingActiveGroupFence, error) {
	query := `SELECT revision FROM incoming_group WHERE id=? FOR SHARE`
	if locking {
		query = `SELECT revision FROM incoming_group WHERE id=? FOR NO KEY UPDATE`
	}
	return readIncomingActiveGroupFenceWithQuery(ctx, tx, groupID, query)
}

func readIncomingActiveGroupFenceWithQuery(ctx context.Context, tx bun.Tx, groupID uuid.UUID, query string) (incomingActiveGroupFence, error) {
	var fence incomingActiveGroupFence
	if groupID == uuid.Nil {
		return fence, ErrIncomingMatchConflict
	}
	if err := tx.NewRaw(query, groupID).Scan(ctx, &fence.RawRevision); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fence, ErrIncomingMatchConflict
		}
		return fence, fmt.Errorf("read incoming active group revision: %w", err)
	}
	activity, err := ReadIncomingMembershipActivity(ctx, tx, groupID)
	if err != nil {
		return fence, err
	}
	fence.ActiveMembers = activity.ActiveReady
	fence.ActiveRevision = IncomingActiveRevision(fence.RawRevision, activity.ReadyCount, domain.MediaMembers(activity.ActiveReady))
	ready := make(map[domain.IncomingMemberID]bool, len(fence.ActiveMembers))
	for _, id := range fence.ActiveMembers {
		ready[domain.MediaMember(id)] = true
	}
	for _, id := range activity.ActiveMembers {
		if !ready[id] {
			fence.ActiveUnreadyMembers = append(fence.ActiveUnreadyMembers, id)
		}
	}
	return fence, nil
}

func activeIncomingGroupMemberIDs(fence incomingActiveGroupFence) []domain.IncomingMemberID {
	members := make([]domain.IncomingMemberID, 0, len(fence.ActiveMembers)+len(fence.ActiveUnreadyMembers))
	members = append(members, domain.MediaMembers(fence.ActiveMembers)...)
	members = append(members, fence.ActiveUnreadyMembers...)
	slices.SortFunc(members, func(a, b domain.IncomingMemberID) int { return strings.Compare(a.String(), b.String()) })
	return members
}

func activeIncomingGroupingGroup(group IncomingGroupingGroup, fence incomingActiveGroupFence) IncomingGroupingGroup {
	active := make(map[domain.IncomingMemberID]bool, len(fence.ActiveMembers)+len(fence.ActiveUnreadyMembers))
	for _, id := range activeIncomingGroupMemberIDs(fence) {
		active[id] = true
	}
	group.Members = domain.MediaMembers(fence.ActiveMembers)
	group.UnreadyMembers = fence.ActiveUnreadyMembers
	locations := make([]IncomingGroupingMemberLocation, 0, len(group.Locations))
	for _, location := range group.Locations {
		if active[location.VariantID] {
			locations = append(locations, location)
		}
	}
	group.Locations = locations
	return group
}
