package service

import (
	"context"
	"fmt"
	"math"
	"path"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
)

const (
	matchingExperimentMaximumMembers = matchingLayoutMaximumMembers
	matchingExperimentScoreShift     = 53
)

type matchingExperimentPosition = matchingLayoutPosition
type matchingExperimentEdge = matchingLayoutEdge
type matchingExperimentRow = matchingLayoutRow

type matchingExperimentLayout struct {
	releaseID  string
	positions  []matchingExperimentPosition
	rows       []*matchingExperimentRow
	components [][]int
}

type matchingExperimentComponentResult struct {
	structuralFull          bool
	structuralIndeterminate bool
	structuralReason        string

	scoreFull          bool
	scoreIndeterminate bool
	scoreReason        string
	bestScore          uint64
	withinTie          bool
	uniquenessUnknown  bool
	// witness is a deterministic optimum even when withinTie is set.
	witness map[string]int
}

// matchingBuildLayouts validates and builds one layout per release. shifts
// overrides the integer scale exponent per release; a nil map uses the
// experiment's fixed 2^53 scale. An edge is eligible only when its assignment
// confidence reaches threshold.
func matchingBuildLayouts(
	input MatchingGroupEvaluationInput, threshold float64, shifts map[string]int,
) ([]*matchingExperimentLayout, int, error) {
	if !validMatchingConfidence(threshold) {
		return nil, 0, fmt.Errorf("matching layout threshold must be between 0 and 1")
	}
	if len(input.Members) == 0 {
		return nil, 0, fmt.Errorf("matching experiment layout comparison has no members")
	}
	if len(input.Members) > matchingExperimentMaximumMembers {
		return nil, 0, fmt.Errorf("matching experiment layout comparison member count exceeds the exact solver cap of %d", matchingExperimentMaximumMembers)
	}
	members := make(map[uuid.UUID]bool, len(input.Members))
	for _, member := range input.Members {
		if member.FileMemberID == uuid.Nil || members[member.FileMemberID] {
			return nil, 0, fmt.Errorf("matching experiment layout member identity is invalid or duplicated")
		}
		members[member.FileMemberID] = true
	}
	files := make(map[uuid.UUID]IncomingFile, len(input.Files))
	for _, file := range input.Files {
		if file.VariantID == uuid.Nil || files[file.VariantID].VariantID != uuid.Nil {
			return nil, 0, fmt.Errorf("matching experiment layout file identity is invalid or duplicated")
		}
		if !members[file.VariantID] {
			return nil, 0, fmt.Errorf("matching experiment layout files contain a foreign group member")
		}
		files[file.VariantID] = file
	}
	locations := make(map[uuid.UUID][]string, len(input.Members))
	for memberID := range members {
		file, exists := files[memberID]
		if !exists {
			return nil, 0, fmt.Errorf("matching experiment layout member is absent from files")
		}
		canonical, err := matchingExperimentCanonicalLocations(file)
		if err != nil {
			return nil, 0, err
		}
		locations[memberID] = canonical
	}

	type releaseLayout struct {
		id        string
		positions []matchingExperimentPosition
		byCoord   map[[2]int]int
		rows      map[uuid.UUID]*matchingExperimentRow
		order     []uuid.UUID
	}
	releases := make(map[string]*releaseLayout, len(input.ReleaseLayouts))
	for _, release := range input.ReleaseLayouts {
		if release.ProviderKey == "" || releases[release.ProviderKey] != nil {
			return nil, 0, fmt.Errorf("matching experiment layout release identity is invalid or duplicated")
		}
		built := &releaseLayout{
			id:      release.ProviderKey,
			byCoord: make(map[[2]int]int, len(release.Tracks)),
			rows:    make(map[uuid.UUID]*matchingExperimentRow, len(members)),
		}
		for _, track := range release.Tracks {
			if track.Medium < 0 || track.Position < 0 {
				return nil, 0, fmt.Errorf("matching experiment layout release %q position is invalid", release.ProviderKey)
			}
			built.positions = append(built.positions, matchingExperimentPosition{medium: track.Medium, position: track.Position})
		}
		sort.Slice(built.positions, func(i, j int) bool {
			if built.positions[i].medium != built.positions[j].medium {
				return built.positions[i].medium < built.positions[j].medium
			}
			return built.positions[i].position < built.positions[j].position
		})
		for index, position := range built.positions {
			coord := [2]int{position.medium, position.position}
			if _, exists := built.byCoord[coord]; exists {
				return nil, 0, fmt.Errorf("matching experiment layout release %q position is duplicated", release.ProviderKey)
			}
			built.byCoord[coord] = index
		}
		for memberID := range members {
			built.rows[memberID] = &matchingExperimentRow{
				id:             memberID.String(),
				locations:      append([]string(nil), locations[memberID]...),
				edgeByPosition: make(map[int]matchingExperimentEdge),
			}
			built.order = append(built.order, memberID)
		}
		sort.Slice(built.order, func(i, j int) bool { return built.order[i].String() < built.order[j].String() })
		releases[release.ProviderKey] = built
	}

	seenEdges := make(map[string]bool, len(input.Inputs))
	for _, candidate := range input.Inputs {
		if !members[candidate.FileID] {
			return nil, 0, fmt.Errorf("matching experiment layout edge references a foreign file member")
		}
		release, exists := releases[candidate.ReleaseID]
		if !exists {
			return nil, 0, fmt.Errorf("matching experiment layout edge references unknown release %q", candidate.ReleaseID)
		}
		position, exists := release.byCoord[[2]int{candidate.Medium, candidate.Track}]
		if !exists {
			return nil, 0, fmt.Errorf("matching experiment layout edge references unknown release position")
		}
		if candidate.ReleaseScore.Profile != matching.ReleaseMatchingProfile || candidate.AssignmentScore.Profile != matching.RecordingReleaseMatchingProfile {
			return nil, 0, fmt.Errorf("matching experiment layout edge has an invalid scoring profile")
		}
		if !validMatchingConfidence(candidate.ReleaseScore.Confidence) || !validMatchingConfidence(candidate.AssignmentScore.Confidence) {
			return nil, 0, fmt.Errorf("matching experiment layout edge has an invalid confidence")
		}
		if candidate.ReleaseScore.PolicyVersion != "" && candidate.ReleaseScore.PolicyVersion != matching.MatchingPolicyVersion ||
			candidate.AssignmentScore.PolicyVersion != "" && candidate.AssignmentScore.PolicyVersion != matching.MatchingPolicyVersion {
			return nil, 0, fmt.Errorf("matching experiment layout edge has an invalid scoring policy version")
		}
		identity := fmt.Sprintf("%s/%s/%d/%d", candidate.FileID, candidate.ReleaseID, candidate.Medium, candidate.Track)
		if seenEdges[identity] {
			return nil, 0, fmt.Errorf("matching experiment layout contains a duplicate file-release-position edge")
		}
		seenEdges[identity] = true

		row := release.rows[candidate.FileID]
		shift := matchingExperimentScoreShift
		if shifts != nil {
			shift = shifts[candidate.ReleaseID]
		}
		qualifying := candidate.AssignmentScore.Confidence >= threshold
		edge := matchingExperimentEdge{
			position:          position,
			candidateID:       matchingLayoutChoiceID(candidate.ReleaseID, candidate.Medium, candidate.Track),
			qualifying:        qualifying,
			releaseConfidence: candidate.ReleaseScore.Confidence,
		}
		if qualifying {
			edge.score = uint64(math.Ldexp(candidate.AssignmentScore.Confidence, shift))
		}
		row.edges = append(row.edges, edge)
		row.edgeByPosition[position] = edge
	}

	releaseIDs := make([]string, 0, len(releases))
	for releaseID := range releases {
		releaseIDs = append(releaseIDs, releaseID)
	}
	sort.Strings(releaseIDs)
	layouts := make([]*matchingExperimentLayout, 0, len(releaseIDs))
	for _, releaseID := range releaseIDs {
		release := releases[releaseID]
		layout := &matchingExperimentLayout{
			releaseID: release.id,
			positions: release.positions,
			rows:      make([]*matchingExperimentRow, 0, len(release.order)),
		}
		for _, memberID := range release.order {
			row := release.rows[memberID]
			sort.Slice(row.edges, func(i, j int) bool { return row.edges[i].position < row.edges[j].position })
			layout.rows = append(layout.rows, row)
		}
		layout.components = matchingLayoutComponents(layout.rows)
		layouts = append(layouts, layout)
	}
	return layouts, len(input.Members), nil
}

func matchingExperimentCanonicalLocations(file IncomingFile) ([]string, error) {
	if len(file.Locations) == 0 {
		return nil, fmt.Errorf("matching experiment layout member %s has no containing folder", file.VariantID)
	}
	seen := make(map[string]bool, len(file.Locations))
	result := make([]string, 0, len(file.Locations))
	for _, location := range file.Locations {
		if location.RootID == uuid.Nil {
			return nil, fmt.Errorf("matching experiment layout member %s has an empty containing folder root", file.VariantID)
		}
		parent := strings.TrimPrefix(path.Clean("/"+path.Dir(location.RelativePath)), "/")
		key := location.RootID.String() + "\x00" + parent
		if seen[key] {
			continue
		}
		seen[key] = true
		result = append(result, key)
	}
	sort.Strings(result)
	return result, nil
}

func (layout *matchingExperimentLayout) evaluateComponent(ctx context.Context, indexes []int) (matchingExperimentComponentResult, error) {
	rows := make([]*matchingExperimentRow, len(indexes))
	for i, index := range indexes {
		rows[i] = layout.rows[index]
	}
	var result matchingExperimentComponentResult

	if matchingLayoutGreedyWitness(rows, len(layout.positions), false) {
		// A complete Cartesian layout is normally witnessed here without
		// entering either exact solver.
		result.structuralFull = true
	} else if matchingLayoutPairwiseConflicting(rows) {
		_, _, full := matchingLayoutHungarianAssignment(ctx, rows, len(layout.positions), false, -1, -1)
		if err := ctx.Err(); err != nil {
			return matchingExperimentComponentResult{}, err
		}
		result.structuralFull = full
	} else {
		found, indeterminate, reason, err := matchingLayoutAnyAssignment(ctx, rows, len(layout.positions), false)
		if err != nil {
			return matchingExperimentComponentResult{}, err
		}
		result.structuralFull = found
		result.structuralIndeterminate = indeterminate
		result.structuralReason = reason
	}
	if !result.structuralFull {
		return result, nil
	}

	if matchingLayoutPairwiseConflicting(rows) {
		choices, score, full := matchingLayoutHungarianAssignment(ctx, rows, len(layout.positions), true, -1, -1)
		if err := ctx.Err(); err != nil {
			return matchingExperimentComponentResult{}, err
		}
		if !full {
			return result, nil
		}
		result.scoreFull = true
		result.bestScore = score
		result.witness = make(map[string]int, len(rows))
		for i, row := range rows {
			result.witness[row.id] = choices[i]
		}
		if len(rows) > matchingLayoutMaximumCliqueRows {
			result.uniquenessUnknown = true
			return result, nil
		}
		for row, position := range choices {
			if err := ctx.Err(); err != nil {
				return matchingExperimentComponentResult{}, err
			}
			_, alternative, full := matchingLayoutHungarianAssignment(ctx, rows, len(layout.positions), true, row, position)
			if err := ctx.Err(); err != nil {
				return matchingExperimentComponentResult{}, err
			}
			if full && alternative == score {
				result.withinTie = true
				break
			}
		}
		return result, nil
	}

	outcome, err := matchingLayoutBranchAndBound(ctx, rows, len(layout.positions))
	if err != nil {
		return matchingExperimentComponentResult{}, err
	}
	if outcome.indeterminate {
		result.scoreIndeterminate = true
		result.scoreReason = outcome.reason
		return result, nil
	}
	if !outcome.found {
		return result, nil
	}
	result.scoreFull = true
	result.bestScore = outcome.bestScore
	result.withinTie = outcome.withinTie
	if len(outcome.choices) != len(rows) {
		return matchingExperimentComponentResult{}, fmt.Errorf("matching layout assignment witness has %d rows, want %d", len(outcome.choices), len(rows))
	}
	result.witness = make(map[string]int, len(rows))
	for i, row := range rows {
		result.witness[row.id] = outcome.choices[i]
	}
	return result, nil
}
