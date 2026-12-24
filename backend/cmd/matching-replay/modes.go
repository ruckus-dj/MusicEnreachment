package main

import (
	"fmt"
	"slices"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

func replayModes(trial *service.IdentificationTrial, results []domain.IdentificationResult, elapsed map[string]int64) (map[string]map[string]assignment, error) {
	// Keep identification present even in B so Replay applies the same MBID
	// validation, normalization and tie breaking in every mode.
	withoutScore := slices.Clone(results)
	for i := range withoutScore {
		result := &withoutScore[i]
		result.Candidates = slices.Clone(result.Candidates)
		for j := range result.Candidates {
			result.Candidates[j].Score = nil
		}
	}
	out := make(map[string]map[string]assignment)
	for _, mode := range []struct {
		name    string
		results []domain.IdentificationResult
		expand  bool
	}{
		{"B", withoutScore, false},
		{"C", results, false},
		{"D", results, true},
		{"DWithoutScore", withoutScore, true},
	} {
		run := *trial
		if !mode.expand {
			run.Additional = nil
		}
		start := time.Now()
		winner, err := run.Replay(mode.results)
		elapsed[mode.name] = time.Since(start).Nanoseconds()
		if err != nil {
			return nil, fmt.Errorf("mode %s: %w", mode.name, err)
		}
		selected := make(map[string]assignment)
		if winner != nil {
			for id, p := range winner.Selected {
				selected[id] = assignment{
					Edition: winner.ID, Recording: p.RecordingMBID,
					Medium: p.Medium, Ordinal: p.Ordinal,
				}
			}
		}
		out[mode.name] = selected
	}
	return out, nil
}
