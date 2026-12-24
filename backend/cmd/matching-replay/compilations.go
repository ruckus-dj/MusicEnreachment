package main

import (
	"context"
	"encoding/json"
	"io"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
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
	Reconciled     compilationComparison `json:"with_saved_groups"`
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
	replay, err := service.PrepareIncomingAlbumSequenceReplay(partition)
	if err != nil {
		return compilationReport{ReplayErrors: 1}
	}
	assessments, err := service.AssessIncomingAlbumSequences(replay.Files)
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
	replay service.IncomingAlbumSequenceReplay, assessments []service.IncomingAlbumSequenceAssessment,
) compilationReport {
	baselineByMember := make(map[domain.IncomingMemberID]int, len(replay.Files))
	for i, group := range replay.Baseline {
		for _, member := range group.Members {
			if _, duplicate := baselineByMember[member]; duplicate {
				return compilationReport{ReplayErrors: 1}
			}
			baselineByMember[member] = i
		}
	}
	outcomes := make(map[service.IncomingAlbumSequenceOutcome]*compilationOutcomeTotals)
	seen := make(map[domain.IncomingMemberID]bool, len(replay.Files))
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
		case service.IncomingAlbumSequenceStrongCandidate, service.IncomingAlbumSequenceReview, service.IncomingAlbumSequenceExcluded:
		default:
			return compilationReport{ReplayErrors: 1}
		}
	}
	if len(seen) != len(baselineByMember) || len(seen) != len(replay.Files) {
		return compilationReport{ReplayErrors: 1}
	}
	counts := func(outcome service.IncomingAlbumSequenceOutcome) compilationCounts {
		if totals := outcomes[outcome]; totals != nil {
			totals.counts.Folders = len(totals.folders)
			totals.counts.BaselineGroups = len(totals.groups)
			return totals.counts
		}
		return compilationCounts{}
	}
	// Execute the production rule on detached inputs rather than imitating
	// the partition by replacing sets in the baseline.
	fresh, err := service.GroupIncomingFiles(replay.Files)
	if err != nil {
		return compilationReport{ReplayErrors: 1}
	}
	return compilationReport{
		SkippedFolders: replay.SkippedFolders,
		Excluded:       counts(service.IncomingAlbumSequenceExcluded),
		Review:         counts(service.IncomingAlbumSequenceReview),
		Strong:         counts(service.IncomingAlbumSequenceStrongCandidate),
		Partition:      compareCompilationPartitions(replay.FreshBaseline, fresh, replay.Linked),
		Reconciled:     compareCompilationPartitions(replay.Baseline, replay.Reconciled, replay.Linked),
	}
}

func compareCompilationPartitions(
	baseline, groups []service.IncomingGroup, linked map[domain.IncomingMemberID]bool,
) compilationComparison {
	proposed := make(map[domain.IncomingMemberID][]domain.IncomingMemberID)
	for _, group := range groups {
		members := sortedCompilationMembers(group.Members)
		for _, member := range members {
			proposed[member] = members
		}
	}
	comparison := compilationComparison{BaselineGroups: len(baseline), ProposedGroups: len(groups)}
	for _, group := range baseline {
		before := sortedCompilationMembers(group.Members)
		if slices.Equal(before, proposed[before[0]]) {
			comparison.UnchangedGroups++
			continue
		}
		comparison.ChangedFiles += len(before)
		for _, member := range before {
			if linked[member] {
				comparison.ChangedLinkedFiles++
			}
		}
	}
	comparison.RemovedGroups = comparison.BaselineGroups - comparison.UnchangedGroups
	comparison.AddedGroups = comparison.ProposedGroups - comparison.UnchangedGroups
	return comparison
}

func sortedCompilationMembers(members []domain.IncomingMemberID) []domain.IncomingMemberID {
	sorted := slices.Clone(members)
	slices.SortFunc(sorted, func(a, b domain.IncomingMemberID) int { return strings.Compare(a.String(), b.String()) })
	return sorted
}
