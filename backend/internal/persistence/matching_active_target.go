package persistence

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/uptrace/bun"
)

// ErrIncomingMatchingTargetInactive means no automatic target remains.
// Files may already be linked or reserved for manual review.
var ErrIncomingMatchingTargetInactive = errors.New("incoming matching target is inactive")

// Only the exact free subset is reserved. The raw group and automatic
// authority stay intact for publication and Local recheck of assigned files.
func reserveMatchingRemainder(ctx context.Context, tx bun.Tx, groupID uuid.UUID, omitted []domain.MediaVariantID) error {
	fence, err := readIncomingActiveGroupFence(ctx, tx, groupID, false)
	if err != nil {
		return err
	}
	if err := requireActiveIncomingMembers(IncomingMembershipActivity{ActiveReady: fence.ActiveMembers}, omitted); err != nil {
		return ErrIncomingMatchConflict
	}
	if _, err := artistSearchWrite(tx, artistSearchGenerationMutation, `INSERT INTO incoming_matching_generation(group_id,review_member_ids)
		VALUES (?,ARRAY[?]::bytea[]) ON CONFLICT (group_id) DO UPDATE SET review_member_ids=ARRAY(
			SELECT DISTINCT unnest(incoming_matching_generation.review_member_ids || EXCLUDED.review_member_ids)
		)`, groupID, bun.List(omitted)).Exec(ctx); err != nil {
		return fmt.Errorf("reserve unassigned matching members: %w", err)
	}
	return notifyIncomingGroups(ctx, tx, false, false, groupID)
}

func requireCurrentMatchingMembers(activity IncomingMembershipActivity, allowManual bool) error {
	if activity.ReviewOnly && !allowManual {
		return ErrIncomingMatchingTargetInactive
	}
	return requireActiveIncomingMembers(activity, activity.ActiveReady)
}

// requireActiveIncomingMembers binds the exact ready subset. A formerly active
// member becoming dormant never licenses applying just the surviving subset of
// an old evaluation. A new capture must be evaluated for that subset instead.
func requireActiveIncomingMembers(activity IncomingMembershipActivity, memberIDs []domain.MediaVariantID) error {
	if len(activity.ActiveReady) == 0 {
		return fmt.Errorf("incoming matching target has no active ready member: %w", ErrIncomingMatchingTargetInactive)
	}
	if len(activity.ActiveReady) != len(memberIDs) {
		return fmt.Errorf("incoming matching target membership changed: %w", ErrIncomingMatchConflict)
	}
	active := make(map[domain.MediaVariantID]struct{}, len(activity.ActiveReady))
	for _, memberID := range activity.ActiveReady {
		active[memberID] = struct{}{}
	}
	for _, memberID := range memberIDs {
		if _, ok := active[memberID]; !ok {
			return fmt.Errorf("incoming matching target has a stale member: %w", ErrIncomingMatchConflict)
		}
		delete(active, memberID)
	}
	return nil
}
