package main

import (
	"cmp"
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
	Artist    []experimentRelease
	Fallback  [][]experimentRelease
	Threshold *float64
}

type experimentRelease struct {
	ID        string
	Album     matching.ExperimentAlbum
	Positions []struct {
		Medium, Ordinal int
		Track           matching.ExperimentTrack
		AcousticByFile  map[string]*float64
	}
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
		stages = [][]experimentRelease{in.Artist}
	}
	var releases []matching.TrialRelease
	seen := make(map[string]matching.TrialRelease)
	for _, stage := range stages {
		if stage == nil {
			return nil, false
		}
		for _, card := range stage {
			release, ok := card.trialRelease(files)
			if !ok {
				return nil, false
			}
			// A hit can recur in later stages. Never choose between conflicting cards.
			if previous, exists := seen[release.ID]; exists {
				if !reflect.DeepEqual(previous, release) {
					return nil, false
				}
				continue
			}
			seen[release.ID] = release
			releases = append(releases, release)
		}
	}
	return releases, true
}

func (card experimentRelease) trialRelease(files map[string]bool) (matching.TrialRelease, bool) {
	if card.ID == "" || len(card.Positions) == 0 || card.Album.Mean != nil || card.Album.Coverage != nil {
		return matching.TrialRelease{}, false
	}
	release := matching.TrialRelease{ID: card.ID, Album: card.Album, Positions: make([]matching.TrialPosition, len(card.Positions))}
	for i, p := range card.Positions {
		if p.Medium <= 0 || p.Ordinal <= 0 || p.Track.AcoustID != nil {
			return matching.TrialRelease{}, false
		}
		scores := make(map[string]float64, len(p.AcousticByFile))
		for id, score := range p.AcousticByFile {
			if !files[id] {
				return matching.TrialRelease{}, false
			}
			if score != nil {
				scores[id] = *score
			}
		}
		release.Positions[i] = matching.TrialPosition{
			Medium: p.Medium, Ordinal: p.Ordinal, Track: p.Track, AcousticByFile: scores,
		}
	}
	slices.SortFunc(release.Positions, func(a, b matching.TrialPosition) int {
		return cmp.Or(cmp.Compare(a.Medium, b.Medium), cmp.Compare(a.Ordinal, b.Ordinal))
	})
	for i, p := range release.Positions {
		if i > 0 && p.Medium == release.Positions[i-1].Medium && p.Ordinal == release.Positions[i-1].Ordinal {
			return matching.TrialRelease{}, false
		}
	}
	return release, true
}
