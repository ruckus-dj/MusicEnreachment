package main

import (
	"context"
	"encoding/json"
	"io"
	"slices"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

type recoveryReport struct {
	DatabaseErrors int            `json:"database_errors"`
	Rejected       int            `json:"rejected"`
	Empty          int            `json:"confirmed_empty"`
	Compilations   int            `json:"compilations"`
	NoInputs       int            `json:"no_inputs"`
	Planned        map[string]int `json:"planned_groups"`
	Inputs         map[string]int `json:"planned_inputs"`
	ISRC           isrcReport     `json:"isrc"`
	Live           *liveReport    `json:"live,omitempty"`
}

type isrcReport struct {
	WithLocalHits int `json:"groups_with_local_hits"`
	Candidates    int `json:"candidate_editions"`
	OnePosition   int `json:"single_position_editions"`
	Partial       int `json:"partial_multi_position_editions"`
	Full          int `json:"full_multi_position_editions"`
	MultipleFull  int `json:"groups_with_multiple_full_editions"`
	FullDistinct  int `json:"groups_full_with_multiple_codes"`
	MaxCoverage   int `json:"max_file_position_pairs"`
	Missing       int `json:"missing_codes"`
	Searches      int `json:"planned_recording_searches"`
	Deferred      int `json:"deferred_codes"`
}

func (report *isrcReport) add(plan policy.ISRCRecoveryPlan, files int) {
	report.Missing += len(plan.MissingCodes)
	if search := plan.RecordingSearch; search != nil {
		report.Searches++
		report.Deferred += max(0, len(plan.MissingCodes)-search.Limit)
	}
	if len(plan.Candidates) == 0 {
		return
	}
	report.WithLocalHits++
	report.Candidates += len(plan.Candidates)
	full := 0
	distinct := false
	for _, candidate := range plan.Candidates {
		report.MaxCoverage = max(report.MaxCoverage, candidate.Coverage)
		// One hit covers a singleton group, but is still weak evidence. Count
		// all competing full editions independently of the coverage buckets.
		if candidate.Coverage == files {
			full++
			distinct = distinct || candidate.Codes > 1
		}
		switch {
		case candidate.Coverage == 1:
			report.OnePosition++
		case candidate.Coverage < files:
			report.Partial++
		default:
			report.Full++
		}
	}
	if full > 1 {
		report.MultipleFull++
	}
	if distinct {
		report.FullDistinct++
	}
}

func runRecovery(dsn string, output io.Writer, live bool) int {
	report := readRecovery(dsn, live)
	if json.NewEncoder(output).Encode(report) != nil || report.DatabaseErrors != 0 || report.Rejected != 0 ||
		(report.Live != nil && report.Live.Errors != 0) {
		return 1
	}
	return 0
}

func readRecovery(dsn string, live bool) (report recoveryReport) {
	defer func() {
		if recover() != nil {
			report = recoveryReport{DatabaseErrors: 1}
		}
	}()
	db := openReplayDatabase(dsn)
	defer func() { _ = db.Close() }()
	report.Planned = make(map[string]int)
	report.Inputs = make(map[string]int)
	ctx := context.Background()
	var inputs []persistence.RecoveryDiagnosticInput
	rejected, err := persistence.ReadEmptyArtistSearches(ctx, db, func(input persistence.RecoveryDiagnosticInput) {
		inputs = append(inputs, input)
	})
	if err != nil {
		return recoveryReport{DatabaseErrors: 1}
	}
	report.Rejected += rejected
	// No network call may hold the diagnostic database snapshot open.
	var probe *liveProbe
	if live && len(inputs) > 0 {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
		registry := settings.New(persistence.NewSettingsRepository(db), nil)
		probe, err = newLiveProbe(ctx, registry, persistence.NewProviderCacheRepository(db))
		if err != nil {
			report.Live = &liveReport{Errors: 1}
		} else {
			report.Live = &probe.stats
		}
	}
	for _, input := range inputs {
		report.add(input, probe)
	}
	return report
}

func (report *recoveryReport) add(input persistence.RecoveryDiagnosticInput, probe *liveProbe) {
	group, intent, tags := input.Group, input.Intent, input.Tags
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
	for _, stage := range stages {
		report.Planned[stage.Kind]++
		report.Inputs[stage.Kind] += len(stage.Inputs)
	}
	// Candidate coverage is not a layout decision. Continue through later
	// stages even when a local release covers every file.
	result, err := policy.ExecuteRecoverySearch(stages, func(stage policy.RecoveryStage) (policy.RecoveryStageResult[stageCost], error) {
		cost := stageCost{kind: stage.Kind}
		switch stage.Kind {
		case "isrc":
			plan := policy.PlanISRCRecovery(tags, input.Positions)
			cost.isrc = &plan
		case "participants", "album":
			if probe != nil {
				search := probe.participants
				if stage.Kind == "album" {
					search = probe.albums
				}
				ids, err := search(input, stage)
				if err != nil {
					return policy.RecoveryStageResult[stageCost]{}, err
				}
				cost.shortlist = ids
			}
		}
		return policy.RecoveryStageResult[stageCost]{Response: cost}, nil
	})
	if err != nil {
		if probe != nil {
			probe.stats.Errors++
		} else {
			report.Rejected++
		}
	}
	for _, step := range result.ByKey {
		if len(step.Response.shortlist) > 0 && probe != nil {
			layouts := &probe.stats.ParticipantLayouts
			if step.Response.kind == "album" {
				probe.stats.AlbumShortlisted += len(step.Response.shortlist)
				layouts = &probe.stats.AlbumLayouts
			} else {
				probe.stats.Shortlisted += len(step.Response.shortlist)
			}
			if err := probe.compare(input, step.Response.shortlist, layouts); err != nil {
				probe.stats.Errors++
			}
		}
		if plan := step.Response.isrc; plan != nil {
			report.ISRC.add(*plan, len(tags))
		}
	}
}

type stageCost struct {
	kind      string
	isrc      *policy.ISRCRecoveryPlan
	shortlist []string
}
