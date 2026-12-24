package main

import (
	"cmp"
	"encoding/json"
	"io"
	"slices"

	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

// Supply one prepared catalog, either the artist shortlist or all completed
// fallback stages. No saved decision participates in this calculation.
type experimentInput struct {
	Sources        []matching.TrialSource
	Artist         []experimentRelease
	Fallback       [][]experimentRelease
	Threshold      *float64
	Identification []domain.IdentificationResult
	Additional     []experimentRelease
}

type experimentRelease struct {
	ID        string
	Album     matching.ExperimentAlbum
	Positions []struct {
		Medium, Ordinal int
		RecordingMBID   string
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
	trial, ok := in.catalog()
	if !ok {
		return 1
	}
	trial.Threshold = threshold
	winner, err := trial.Replay(in.Identification)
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

func (in experimentInput) catalog() (*service.IdentificationTrial, bool) {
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
	trial := &service.IdentificationTrial{Sources: in.Sources}
	for i, stage := range append(stages, in.Additional) {
		if stage == nil && i < len(stages) {
			return nil, false
		}
		for _, card := range stage {
			release, ok := card.trialRelease(files)
			if !ok {
				return nil, false
			}
			if i < len(stages) {
				trial.Text = append(trial.Text, release)
			} else {
				trial.Additional = append(trial.Additional, release)
			}
		}
	}
	return trial, true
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
			Medium: p.Medium, Ordinal: p.Ordinal, Track: p.Track, RecordingMBID: p.RecordingMBID, AcousticByFile: scores,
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
