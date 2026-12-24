package persistence

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/uptrace/bun"
)

// matchingLeftoverReviewDiagnostic is the durable group diagnostic carried by
// every member of an automatically split leftover group. Its JSON shape matches
// the historical grouping diagnostics written by the service layer.
type matchingLeftoverReviewDiagnostic struct {
	VariantID domain.MediaVariantID `json:"VariantID"`
	Code      string                `json:"Code"`
	Values    []string              `json:"Values"`
}

const matchingLeftoverReviewDiagnosticCode = "matching_leftover_review_required"

// The caller has already validated the omitted members and their locations
// against the full target and holds the matching/source mutation locks.
func persistMatchingLeftoverGroup(ctx context.Context, tx bun.Tx, groupID uuid.UUID, seed string, omittedIDs []domain.MediaVariantID, locations []IncomingGroupingMemberLocation) error {
	if len(omittedIDs) == 0 {
		return nil
	}
	// Revalidate the omitted membership and freeze its removal.
	var currentRevision string
	if err := tx.NewRaw(`SELECT revision FROM incoming_group WHERE id=? FOR UPDATE`, groupID).Scan(ctx, &currentRevision); err != nil {
		return fmt.Errorf("persist matching leftover group: applied group is missing: %w", ErrIncomingMatchConflict)
	}
	var present []struct {
		VariantID domain.MediaVariantID `bun:"variant_id"`
		Ready     bool                  `bun:"ready"`
	}
	if err := tx.NewRaw(`SELECT variant_id, ready FROM incoming_group_member WHERE group_id=? AND variant_id IN (?) ORDER BY variant_id FOR UPDATE`,
		groupID, bun.List(omittedIDs)).Scan(ctx, &present); err != nil {
		return fmt.Errorf("persist matching leftover group: read omitted membership: %w", err)
	}
	if len(present) != len(omittedIDs) {
		return fmt.Errorf("persist matching leftover group: omitted membership changed: %w", ErrIncomingMatchConflict)
	}
	for _, member := range present {
		if !member.Ready {
			return fmt.Errorf("persist matching leftover group: omitted member is not ready: %w", ErrIncomingMatchConflict)
		}
	}

	// incoming_group_member_location cascades from the member row.
	if _, err := artistSearchWrite(tx, artistSearchGroupChildMutation,
		`DELETE FROM incoming_group_member WHERE group_id=? AND variant_id IN (?)`, groupID, bun.List(omittedIDs)).Exec(ctx); err != nil {
		return fmt.Errorf("persist matching leftover group: detach omitted members: %w", err)
	}
	if err := notifyIncomingGroups(ctx, tx, true, true, groupID); err != nil {
		return err
	}

	leftoverGroupID, err := uuid.NewRandom()
	if err != nil {
		return fmt.Errorf("persist matching leftover group: create group identity: %w", err)
	}
	diagnostics, err := json.Marshal(leftoverReviewDiagnostics(omittedIDs))
	if err != nil {
		return fmt.Errorf("persist matching leftover group: encode diagnostics: %w", err)
	}
	if err := insertIncomingGroupingGroup(ctx, tx, IncomingGroupingGroup{
		ID:          leftoverGroupID,
		Manual:      true,
		Revision:    matchingLeftoverGroupRevision(seed, omittedIDs),
		Members:     domain.MediaMembers(omittedIDs),
		Diagnostics: diagnostics,
		Locations:   locations,
	}); err != nil {
		return fmt.Errorf("persist matching leftover group: insert review group: %w", err)
	}
	if _, err := artistSearchWrite(tx, artistSearchGroupChildMutation, `INSERT INTO incoming_group_matching_authority(group_id,mode,revision,updated_at)
		VALUES (?,'manual',1,now())`, leftoverGroupID).Exec(ctx); err != nil {
		return fmt.Errorf("persist matching leftover group: persist review authority: %w", err)
	}
	// The applied group lost members and the new manual group has not yet been
	// through the grouping projection. Recompute both revisions on the next read.
	if err := markIncomingGroupingStale(ctx, tx); err != nil {
		return fmt.Errorf("persist matching leftover group: mark grouping stale: %w", err)
	}
	return wakeCurrentIncomingMatchingReconciliationWith(ctx, tx)
}

func leftoverReviewDiagnostics(memberIDs []domain.MediaVariantID) []matchingLeftoverReviewDiagnostic {
	diagnostics := make([]matchingLeftoverReviewDiagnostic, 0, len(memberIDs))
	for _, memberID := range memberIDs {
		diagnostics = append(diagnostics, matchingLeftoverReviewDiagnostic{VariantID: memberID, Code: matchingLeftoverReviewDiagnosticCode})
	}
	return diagnostics
}

// matchingLeftoverGroupRevision binds the transient persisted revision to the
// immutable target capture and exact omitted membership. A following grouping
// refresh replaces it with the canonical group revision.
func matchingLeftoverGroupRevision(seed string, omittedIDs []domain.MediaVariantID) string {
	ids := append([]domain.MediaVariantID(nil), omittedIDs...)
	sort.Slice(ids, func(i, j int) bool { return ids[i].String() < ids[j].String() })
	hash := sha256.New()
	_, _ = hash.Write([]byte("melo:matching-leftover:v1\x00" + seed + "\x00"))
	for _, id := range ids {
		_, _ = hash.Write(id[:])
	}
	return hex.EncodeToString(hash.Sum(nil))
}
