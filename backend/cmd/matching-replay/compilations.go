package main

import (
	"context"
	"encoding/json"
	"io"
	"slices"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type compilationReport struct {
	DatabaseErrors int                   `json:"database_errors"`
	ReplayErrors   int                   `json:"replay_errors"`
	SkippedFolders int                   `json:"skipped_folders"`
	Excluded       compilationCounts     `json:"excluded"`
	Review         compilationCounts     `json:"review"`
	Strong         compilationCounts     `json:"strong_candidate"`
	Partition      compilationComparison `json:"partition"`
}

type compilationCounts struct {
	Groups         int `json:"groups"`
	BaselineGroups int `json:"baseline_groups"`
	Folders        int `json:"folders"`
	Files          int `json:"files"`
	LinkedFiles    int `json:"linked_files"`
}

type compilationComparison struct {
	BaselineGroups     int `json:"baseline_groups"`
	ProposedGroups     int `json:"proposed_groups"`
	UnchangedGroups    int `json:"unchanged_groups"`
	RemovedGroups      int `json:"removed_groups"`
	AddedGroups        int `json:"added_groups"`
	ChangedFiles       int `json:"changed_files"`
	ChangedLinkedFiles int `json:"changed_linked_files"`
}

func runCompilations(dsn string, output io.Writer) int {
	report := readCompilations(dsn)
	if json.NewEncoder(output).Encode(report) != nil || report.DatabaseErrors != 0 || report.ReplayErrors != 0 {
		return 1
	}
	return 0
}

func readCompilations(dsn string) (report compilationReport) {
	defer func() {
		if recover() != nil {
			// Never let a driver or calculation panic print snapshot or connection data.
			report = compilationReport{ReplayErrors: 1}
		}
	}()
	db := openReplayDatabase(dsn)
	defer func() { _ = db.Close() }()

	// ReadPartition reads persisted groups and metadata captures in a single
	// read-only, repeatable-read transaction; it never schedules a refresh.
	partition, err := persistence.NewIncomingGroupingRepository(db).ReadPartition(context.Background())
	if err != nil {
		return compilationReport{DatabaseErrors: 1}
	}
	replay, err := service.PrepareIncomingCompilationReplay(partition)
	if err != nil {
		return compilationReport{ReplayErrors: 1}
	}
	assessments, err := service.AssessIncomingCompilations(replay.Files)
	if err != nil {
		return compilationReport{ReplayErrors: 1}
	}
	return summarizeCompilations(replay, assessments)
}

type compilationFolder struct {
	root uuid.UUID
	dir  string
}

type compilationOutcomeTotals struct {
	counts  compilationCounts
	folders map[compilationFolder]bool
	groups  map[int]bool
}

func summarizeCompilations(
	replay service.IncomingCompilationReplay, assessments []service.IncomingCompilationAssessment,
) compilationReport {
	baselineByMember := make(map[uuid.UUID]int, len(replay.Files))
	for i, group := range replay.Baseline {
		for _, member := range group.Members {
			if _, duplicate := baselineByMember[member]; duplicate {
				return compilationReport{ReplayErrors: 1}
			}
			baselineByMember[member] = i
		}
	}
	outcomes := make(map[service.IncomingCompilationOutcome]*compilationOutcomeTotals)
	strong := make([][]uuid.UUID, 0)
	seen := make(map[uuid.UUID]bool, len(replay.Files))
	for _, assessment := range assessments {
		if len(assessment.Members) == 0 {
			return compilationReport{ReplayErrors: 1}
		}
		totals := outcomes[assessment.Outcome]
		if totals == nil {
			totals = &compilationOutcomeTotals{folders: make(map[compilationFolder]bool), groups: make(map[int]bool)}
			outcomes[assessment.Outcome] = totals
		}
		totals.counts.Groups++
		totals.folders[compilationFolder{root: assessment.RootID, dir: assessment.Folder}] = true
		for _, member := range assessment.Members {
			baseline, ok := baselineByMember[member]
			if !ok || seen[member] {
				return compilationReport{ReplayErrors: 1}
			}
			seen[member] = true
			totals.groups[baseline] = true
			totals.counts.Files++
			if replay.Linked[member] {
				totals.counts.LinkedFiles++
			}
		}
		switch assessment.Outcome {
		case service.IncomingCompilationStrongCandidate:
			strong = append(strong, assessment.Members)
		case service.IncomingCompilationReview, service.IncomingCompilationExcluded:
		default:
			return compilationReport{ReplayErrors: 1}
		}
	}
	if len(seen) != len(baselineByMember) || len(seen) != len(replay.Files) {
		return compilationReport{ReplayErrors: 1}
	}
	counts := func(outcome service.IncomingCompilationOutcome) compilationCounts {
		if totals := outcomes[outcome]; totals != nil {
			totals.counts.Folders = len(totals.folders)
			totals.counts.BaselineGroups = len(totals.groups)
			return totals.counts
		}
		return compilationCounts{}
	}
	return compilationReport{
		SkippedFolders: replay.SkippedFolders,
		Excluded:       counts(service.IncomingCompilationExcluded),
		Review:         counts(service.IncomingCompilationReview),
		Strong:         counts(service.IncomingCompilationStrongCandidate),
		Partition:      compareCompilationPartitions(replay, strong),
	}
}

func compareCompilationPartitions(
	replay service.IncomingCompilationReplay, strong [][]uuid.UUID,
) compilationComparison {
	// Replace only exact strong sets. Keep the remaining members of each
	// baseline group together, without pulling them into a proposed set.
	proposed := make(map[uuid.UUID][]uuid.UUID, len(replay.Files))
	for _, group := range strong {
		group := sortedCompilationMembers(group)
		for _, member := range group {
			proposed[member] = group
		}
	}
	comparison := compilationComparison{BaselineGroups: len(replay.Baseline), ProposedGroups: len(strong)}
	for _, group := range replay.Baseline {
		remainder := slices.DeleteFunc(slices.Clone(group.Members), func(member uuid.UUID) bool {
			return proposed[member] != nil
		})
		if len(remainder) != 0 {
			comparison.ProposedGroups++
			slices.SortFunc(remainder, compareUUID)
			for _, member := range remainder {
				proposed[member] = remainder
			}
		}
	}
	for _, group := range replay.Baseline {
		before := sortedCompilationMembers(group.Members)
		if slices.Equal(before, proposed[before[0]]) {
			comparison.UnchangedGroups++
			continue
		}
		comparison.ChangedFiles += len(before)
		for _, member := range before {
			if replay.Linked[member] {
				comparison.ChangedLinkedFiles++
			}
		}
	}
	comparison.RemovedGroups = comparison.BaselineGroups - comparison.UnchangedGroups
	comparison.AddedGroups = comparison.ProposedGroups - comparison.UnchangedGroups
	return comparison
}

func sortedCompilationMembers(members []uuid.UUID) []uuid.UUID {
	sorted := slices.Clone(members)
	slices.SortFunc(sorted, compareUUID)
	return sorted
}
