package main

import (
	"encoding/json"
	"io"
	"reflect"
	"slices"

	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
)

// Supply one prepared catalog, either the artist shortlist or all completed
// fallback stages. No saved decision participates in this calculation.
type experimentInput struct {
	Sources   []matching.TrialSource
	Artist    []matching.TrialRelease
	Fallback  [][]matching.TrialRelease
	Threshold *float64
}

type experimentPosition struct {
	Medium, Ordinal int
}

type experimentOutput struct {
	ID       string
	Score    float64
	Selected map[string]experimentPosition
}

func runExperiment(input io.Reader, output io.Writer) int {
	var in experimentInput
	decoder := json.NewDecoder(input)
	decoder.DisallowUnknownFields()
	if decoder.Decode(&in) != nil || decoder.Decode(new(any)) != io.EOF {
		return 1
	}
	threshold := matching.TrialThreshold
	if in.Threshold != nil {
		threshold = *in.Threshold
	}
	releases, ok := in.catalog()
	if !ok || threshold < 0 || threshold > 1 {
		return 1
	}
	// Limit branching search per edition. An incomplete search is an error,
	// distinct from a completed calculation with no qualifying edition.
	const nodeBudget = 1_000_000
	winner, err := matching.ChooseTrial(in.Sources, releases, threshold, nodeBudget)
	if err != nil {
		return 1
	}
	var result *experimentOutput
	if winner != nil {
		result = &experimentOutput{ID: winner.ID, Score: winner.Score.Value, Selected: make(map[string]experimentPosition)}
		for id, p := range winner.Selected {
			result.Selected[id] = experimentPosition{p.Medium, p.Ordinal}
		}
	}
	if json.NewEncoder(output).Encode(result) != nil {
		return 1
	}
	return 0
}

func (in experimentInput) catalog() ([]matching.TrialRelease, bool) {
	if len(in.Sources) == 0 || (in.Artist == nil) == (in.Fallback == nil) {
		return nil, false
	}
	files := make(map[string]bool)
	for _, source := range in.Sources {
		if source.ID == "" || files[source.ID] || len(source.Folders) == 0 || slices.Contains(source.Folders, "") {
			return nil, false
		}
		files[source.ID] = true
	}
	stages := in.Fallback
	if in.Artist != nil {
		stages = [][]matching.TrialRelease{in.Artist}
	}
	var releases []matching.TrialRelease
	seen := make(map[string]matching.TrialRelease)
	for _, stage := range stages {
		if stage == nil {
			return nil, false
		}
		for _, release := range stage {
			// A hit can recur in later stages. Never choose between conflicting cards.
			if previous, exists := seen[release.ID]; exists {
				if !reflect.DeepEqual(previous, release) {
					return nil, false
				}
				continue
			}
			if !validExperimentRelease(release, files) {
				return nil, false
			}
			seen[release.ID] = release
			releases = append(releases, release)
		}
	}
	return releases, true
}

func validExperimentRelease(release matching.TrialRelease, files map[string]bool) bool {
	if release.ID == "" || len(release.Positions) == 0 || release.Album.Mean != nil || release.Album.Coverage != nil {
		return false
	}
	seen := make(map[experimentPosition]bool)
	for _, p := range release.Positions {
		key := experimentPosition{p.Medium, p.Ordinal}
		if p.Medium <= 0 || p.Ordinal <= 0 || seen[key] || p.Track.AcoustID != nil {
			return false
		}
		seen[key] = true
		for id := range p.AcousticByFile {
			if !files[id] {
				return false
			}
		}
	}
	return true
}
