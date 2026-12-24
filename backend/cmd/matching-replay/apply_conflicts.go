package main

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"slices"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type conflictCounts struct {
	Groups           int `json:"groups"`
	KnownAssignments int `json:"known_assignments_in_groups"`
	UnknownGroups    int `json:"groups_without_assignment_count,omitempty"`
}

// Counts overlap. In particular an occupied slot may be mapped to the same
// recording, but that is not permission to change its selected source.
type conflictReport map[string]conflictCounts

func runApplyConflicts(dsn string, output io.Writer) (exit int) {
	defer func() {
		if recover() != nil {
			exit = 1 // Do not print provider data, database errors or identities.
		}
	}()
	db := openReplayDatabase(dsn)
	defer func() { _ = db.Close() }()
	report := conflictReport{"review_required": {}}
	ctx := context.Background()
	err := persistence.ReadMatchingApplyDiagnostics(ctx, db, func(row persistence.MatchingApplyDiagnostic) {
		report.compare(ctx, row)
	})
	if err != nil || json.NewEncoder(output).Encode(report) != nil || report["replay_error"].Groups > 0 {
		return 1
	}
	return 0
}

func (report conflictReport) compare(ctx context.Context, row persistence.MatchingApplyDiagnostic) {
	members := make(map[uuid.UUID]struct{}, len(row.Members))
	for _, id := range row.Members {
		members[id] = struct{}{}
	}
	before, known := decodeDecision(row.Evidence, members)
	count := func(key string) {
		n := report[key]
		n.Groups++
		if known {
			n.KnownAssignments += len(before.Assignments)
		} else {
			n.UnknownGroups++
		}
		report[key] = n
	}
	count("review_required")
	if row.Unavailable != "" {
		count(row.Unavailable)
		return
	}
	if !known || before.reviewOnly || before.GroupID != row.Input.GroupID || before.SelectedRelease == nil ||
		before.PolicyVersion != matching.MatchingPolicyVersion || before.Outcome != service.MatchingDecisionOutcomeUnique {
		count("incompatible_decision")
		return
	}
	for key, observed := range map[string]bool{
		"target_changed": row.TargetChanged, "graph_changed": row.GraphChanged, "authority_changed": row.AuthorityChanged,
		"plan_invalid": !row.PlanValid, "position_occupied": row.PositionOccupied, "position_conflict": row.PositionConflict,
		"manual_binding": row.ManualBinding, "source_linked": row.SourceLinked, "source_selected": row.SourceSelected,
		"source_conflict": row.SourceConflict,
	} {
		if observed {
			count(key)
		}
	}
	result, err := service.CalculateArtistDeliveryResult(ctx, row.Input, row.RecoveryVersion)
	if err != nil {
		count("replay_error")
		return
	}
	slices.SortFunc(result.MemberIDs, compareUUID)
	if !slices.Equal(row.Members, result.MemberIDs) {
		count("different_members")
		return
	}
	after, ok := decodeDecision(result.Evidence, members)
	if !ok || after.GroupID != before.GroupID || after.PolicyVersion != before.PolicyVersion {
		count("replay_error")
		return
	}
	switch {
	case after.reviewOnly || after.Outcome != service.MatchingDecisionOutcomeUnique || after.SelectedRelease == nil:
		count("no_longer_unique")
	case *after.SelectedRelease != *before.SelectedRelease:
		count("edition_changed")
	case !maps.Equal(before.assignments, after.assignments) || before.SplitLeftovers != after.SplitLeftovers:
		count("assignments_changed")
	default:
		count("same_decision")
		if row.PlanValid && !row.TargetChanged && !row.AuthorityChanged && !row.GraphChanged &&
			!row.PositionOccupied && !row.PositionConflict && !row.ManualBinding && !row.SourceLinked &&
			!row.SourceSelected && !row.SourceConflict {
			count("same_without_observed_blocker")
		}
	}
}
