package main

import (
	"context"
	"encoding/json"
	"io"
	"slices"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type recoveryReport struct {
	DatabaseErrors int            `json:"database_errors"`
	Rejected       int            `json:"rejected"`
	Empty          int            `json:"confirmed_empty"`
	Compilations   int            `json:"compilations"`
	NoInputs       int            `json:"no_inputs"`
	Planned        map[string]int `json:"planned_groups"`
	Inputs         map[string]int `json:"planned_inputs"`
}

func runRecovery(dsn string, output io.Writer) int {
	report := readRecovery(dsn)
	if json.NewEncoder(output).Encode(report) != nil || report.DatabaseErrors != 0 || report.Rejected != 0 {
		return 1
	}
	return 0
}

func readRecovery(dsn string) (report recoveryReport) {
	defer func() {
		if recover() != nil {
			report = recoveryReport{DatabaseErrors: 1}
		}
	}()
	db := openReplayDatabase(dsn)
	defer func() { _ = db.Close() }()
	report.Planned = make(map[string]int)
	report.Inputs = make(map[string]int)
	rejected, err := persistence.ReadEmptyArtistSearches(context.Background(), db, report.add)
	if err != nil {
		return recoveryReport{DatabaseErrors: 1}
	}
	report.Rejected += rejected
	return report
}

func (report *recoveryReport) add(group persistence.IncomingGroupingGroup, intent persistence.MatchingAcquisitionIntent) {
	tags, err := persistence.MatchingCapturedTagSets(intent.CapturedMembers)
	if err != nil || len(tags) == 0 {
		report.Rejected++
		return
	}
	// M07 uses the raw observation for grouping. Only retrieval sees the
	// saved encoding correction, exactly as in the original admission.
	files := make([]service.IncomingFile, len(tags))
	for i, member := range intent.CapturedMembers {
		file := &files[i]
		if member.CaptureAnalysisID == nil || !slices.Contains(group.Members, member.MemberID) ||
			json.Unmarshal(member.Tags, &file.Tags) != nil {
			report.Rejected++
			return
		}
		file.VariantID, file.CaptureAnalysisID = member.MemberID, *member.CaptureAnalysisID
		for _, location := range group.Locations {
			if location.VariantID == member.MemberID {
				file.Locations = append(file.Locations, service.IncomingLocation{
					RootID: location.RootID, RelativePath: location.RelativePath,
				})
			}
		}
	}
	sets, err := service.AssessIncomingCompilations(files)
	if err != nil {
		report.Rejected++
		return
	}
	report.Empty++
	compilation := len(sets) == 1 && sets[0].Outcome == service.IncomingCompilationStrongCandidate
	if compilation {
		report.Compilations++
	}
	stages := policy.PlanRecoverySearch(policy.RecoveryEmpty, tags, compilation)
	if len(stages) == 0 {
		report.NoInputs++
	}
	// Dry run: measure the maximum work if no earlier stage resolves the
	// group. Do not fetch anything or report a hypothetical search as a hit.
	result, err := policy.ExecuteRecoverySearch(stages, measureStage)
	if err != nil {
		report.Rejected++
		return
	}
	for _, step := range result.ByKey {
		report.Planned[step.Response.kind]++
		report.Inputs[step.Response.kind] += step.Response.inputs
	}
}

type stageCost struct {
	kind   string
	inputs int
}

func measureStage(stage policy.RecoveryStage) (policy.RecoveryStageResult[stageCost], error) {
	return policy.RecoveryStageResult[stageCost]{
		Response: stageCost{kind: stage.Kind, inputs: len(stage.Inputs)},
	}, nil
}
