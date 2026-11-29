package persistence

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// matchingLeftoverReviewDiagnostic is the durable group diagnostic carried by
// every member of an automatically split leftover group. Its JSON shape matches
// the historical grouping diagnostics written by the service layer.
type matchingLeftoverReviewDiagnostic struct {
	VariantID uuid.UUID `json:"VariantID"`
	Code      string    `json:"Code"`
	Values    []string  `json:"Values"`
}

const matchingLeftoverReviewDiagnosticCode = "matching_leftover_review_required"

type matchingLeftoverTargetCapture struct {
	SchemaVersion int       `json:"schema_version"`
	GroupID       uuid.UUID `json:"group_id"`
	Members       []struct {
		VariantID uuid.UUID                        `json:"variant_id"`
		Ready     bool                             `json:"ready"`
		Locations []IncomingGroupingMemberLocation `json:"locations"`
	} `json:"members"`
}

// persistFrozenMatchingLeftoverGroup atomically detaches the omitted members
// from the applied group and inserts them as a separate durable inbound group.
// The new group is a manual grouping correction with manual matching authority
// and an explicit matching_leftover_review_required diagnostic: grouping refresh
// retains it, automatic matching never selects it, and no automatic album
// publication is requested for the decision.
//
// It must run inside the materialization savepoint after the frozen decision has
// been materialized. Every validation failure wraps ErrIncomingMatchConflict so
// the apply operation settles as review_required instead of partially applying.
func persistFrozenMatchingLeftoverGroup(ctx context.Context, tx bun.Tx, snapshot MatchingApplyInputSnapshotV2) error {
	if len(snapshot.Omitted) == 0 {
		return nil
	}
	groupID := snapshot.Authority.GroupID
	if groupID == uuid.Nil {
		return fmt.Errorf("persist matching leftover group: authority is incomplete: %w", ErrIncomingMatchConflict)
	}
	seed := snapshot.Authority.TargetCaptureDigest
	if seed == "" {
		canonical, err := canonicalMatchingJSON(snapshot.TargetCapture)
		if err != nil {
			return fmt.Errorf("persist matching leftover group: original target capture is invalid: %w", ErrIncomingMatchConflict)
		}
		digest := sha256.Sum256(canonical)
		seed = hex.EncodeToString(digest[:])
	}
	var target matchingLeftoverTargetCapture
	if err := json.Unmarshal(snapshot.TargetCapture, &target); err != nil || target.SchemaVersion != 2 || target.GroupID != groupID || len(target.Members) == 0 {
		return fmt.Errorf("persist matching leftover group: original target capture is invalid: %w", ErrIncomingMatchConflict)
	}
	targetMembers := make(map[uuid.UUID]struct {
		ready     bool
		locations []IncomingGroupingMemberLocation
	}, len(target.Members))
	for _, member := range target.Members {
		if member.VariantID == uuid.Nil {
			return fmt.Errorf("persist matching leftover group: original target member is invalid: %w", ErrIncomingMatchConflict)
		}
		if _, duplicate := targetMembers[member.VariantID]; duplicate {
			return fmt.Errorf("persist matching leftover group: original target member is duplicated: %w", ErrIncomingMatchConflict)
		}
		targetMembers[member.VariantID] = struct {
			ready     bool
			locations []IncomingGroupingMemberLocation
		}{member.Ready, member.Locations}
	}

	omittedIDs := make([]uuid.UUID, 0, len(snapshot.Omitted))
	locations := make([]IncomingGroupingMemberLocation, 0, len(snapshot.Omitted))
	seen := make(map[uuid.UUID]bool, len(snapshot.Omitted))
	for _, member := range snapshot.Omitted {
		memberTarget, ok := targetMembers[member.FileMemberID]
		if !ok || !memberTarget.ready || member.FileMemberID == uuid.Nil || member.WorkID == uuid.Nil || seen[member.FileMemberID] {
			return fmt.Errorf("persist matching leftover group: omitted member is outside the captured ready set: %w", ErrIncomingMatchConflict)
		}
		workPresent := false
		for _, location := range memberTarget.locations {
			workPresent = workPresent || location.WorkID == member.WorkID
		}
		if !workPresent {
			return fmt.Errorf("persist matching leftover group: omitted member work identity differs from the original capture: %w", ErrIncomingMatchConflict)
		}
		sourceSHA, err := memberSourceHash(snapshot.TargetCapture, member.FileMemberID)
		if err != nil || sourceSHA != member.SourceSHA256 {
			return fmt.Errorf("persist matching leftover group: omitted member source SHA-256 differs from the original capture: %w", ErrIncomingMatchConflict)
		}
		if len(memberTarget.locations) == 0 {
			return fmt.Errorf("persist matching leftover group: omitted member has no location fence: %w", ErrIncomingMatchConflict)
		}
		seen[member.FileMemberID] = true
		omittedIDs = append(omittedIDs, member.FileMemberID)
		locations = append(locations, memberTarget.locations...)
	}

	// Revalidate the original membership under its row lock. The frozen apply
	// already locked the captured group, so this also freezes the removal.
	var currentRevision string
	if err := tx.NewRaw(`SELECT revision FROM incoming_group WHERE id=? FOR UPDATE`, groupID).Scan(ctx, &currentRevision); err != nil {
		return fmt.Errorf("persist matching leftover group: applied group is missing: %w", ErrIncomingMatchConflict)
	}
	var present []struct {
		VariantID uuid.UUID `bun:"variant_id"`
		Ready     bool      `bun:"ready"`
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
	if _, err := tx.NewRaw(`DELETE FROM incoming_group_member WHERE group_id=? AND variant_id IN (?)`, groupID, bun.List(omittedIDs)).Exec(ctx); err != nil {
		return fmt.Errorf("persist matching leftover group: detach omitted members: %w", err)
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
		Members:     omittedIDs,
		Diagnostics: diagnostics,
		Locations:   locations,
	}); err != nil {
		return fmt.Errorf("persist matching leftover group: insert review group: %w", err)
	}
	if _, err := tx.NewRaw(`INSERT INTO incoming_group_matching_authority(group_id,mode,revision,updated_at)
		VALUES (?,'manual',1,now())`, leftoverGroupID).Exec(ctx); err != nil {
		return fmt.Errorf("persist matching leftover group: persist review authority: %w", err)
	}
	// The applied group lost members and the new manual group has not yet been
	// through the grouping projection. Recompute both revisions on the next read.
	if _, err := tx.NewRaw(`UPDATE incoming_grouping_state SET needs_refresh=true, updated_at=now() WHERE singleton=true`).Exec(ctx); err != nil {
		return fmt.Errorf("persist matching leftover group: mark grouping stale: %w", err)
	}
	return wakeCurrentIncomingMatchingReconciliationWith(ctx, tx)
}

func leftoverReviewDiagnostics(memberIDs []uuid.UUID) []matchingLeftoverReviewDiagnostic {
	diagnostics := make([]matchingLeftoverReviewDiagnostic, 0, len(memberIDs))
	for _, memberID := range memberIDs {
		diagnostics = append(diagnostics, matchingLeftoverReviewDiagnostic{VariantID: memberID, Code: matchingLeftoverReviewDiagnosticCode})
	}
	return diagnostics
}

// matchingLeftoverGroupRevision binds the transient persisted revision to the
// immutable target capture and exact omitted membership. A following grouping
// refresh replaces it with the canonical group revision.
func matchingLeftoverGroupRevision(seed string, omittedIDs []uuid.UUID) string {
	ids := append([]uuid.UUID(nil), omittedIDs...)
	sort.Slice(ids, func(i, j int) bool { return ids[i].String() < ids[j].String() })
	hash := sha256.New()
	_, _ = hash.Write([]byte("melo:matching-leftover:v1\x00" + seed + "\x00"))
	for _, id := range ids {
		_, _ = hash.Write(id[:])
	}
	return hex.EncodeToString(hash.Sum(nil))
}
