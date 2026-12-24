package matching

import (
	"cmp"
	"errors"
	"slices"
)

const TrialThreshold = 0.70

var errTrialBudget = errors.New("layout search incomplete")

type trialRow struct {
	folders []string
	scores  []ExperimentScore
}

type TrialSource struct {
	ID      string
	Folders []string
	File    ExperimentFile
}

// Ordinals identify a position even when printed track numbers repeat.
type TrialPosition struct {
	Medium, Ordinal int
	RecordingMBID   string
	Track           ExperimentTrack
	AcousticByFile  map[string]float64
}

type TrialRelease struct {
	ID        string
	Album     ExperimentAlbum
	Positions []TrialPosition
}

type TrialResult struct {
	ID       string
	Selected map[string]TrialPosition
	Score    ExperimentScore
}

// previewTrial also serves manual selection. Only the catalog applies the
// album threshold. Inputs have unique stable file IDs and position ordinals.
func previewTrial(sources []TrialSource, release TrialRelease, threshold float64, budget int) (TrialResult, error) {
	sources = slices.Clone(sources)
	slices.SortFunc(sources, func(a, b TrialSource) int { return cmp.Compare(a.ID, b.ID) })
	positions := slices.Clone(release.Positions)
	slices.SortFunc(positions, func(a, b TrialPosition) int {
		return cmp.Or(cmp.Compare(a.Medium, b.Medium), cmp.Compare(a.Ordinal, b.Ordinal))
	})
	sizes := make(map[int]int)
	for _, p := range positions {
		sizes[p.Medium]++
	}
	rows := make([]trialRow, len(sources))
	for i, source := range sources {
		folders := slices.Clone(source.Folders)
		slices.Sort(folders)
		rows[i] = trialRow{folders: slices.Compact(folders), scores: make([]ExperimentScore, len(positions))}
		for j, p := range positions {
			track := p.Track
			track.AcoustID = nil
			if value, ok := p.AcousticByFile[source.ID]; ok {
				track.AcoustID = &value
			}
			score, err := scoreTrack(source.File, track)
			if err != nil {
				return TrialResult{}, err
			}
			rows[i].scores[j] = score
		}
	}
	layout, err := solveTrial(rows, threshold, budget)
	if err != nil {
		return TrialResult{}, err
	}
	result := TrialResult{ID: release.ID, Selected: make(map[string]TrialPosition)}
	files := make([]albumFile, len(sources))
	means := make([]albumMean, len(positions))
	for i, j := range layout {
		files[i].File = sources[i].File
		if j >= 0 {
			p := positions[j]
			result.Selected[sources[i].ID] = p
			files[i].Position = new(j)
			files[i].TrackTotal = new(sizes[p.Medium])
			means[j].add(rows[i].scores[j].Value, 1)
		} else if len(sizes) == 1 {
			files[i].TrackTotal = new(len(positions))
		} else {
			files[i].TrackTotal = freeTrackTotal(files[i].File.Tags["DISCNUMBER"], positions, sizes)
		}
	}
	var mean albumMean
	for i := range means {
		m := &means[i]
		if m.weight > 0 {
			mean.add(m.score().Value, 1)
		}
	}
	album := release.Album
	album.Mean = nil
	album.Coverage = new(0.0)
	if u := mean.weight; u > 0 {
		free := len(files) - len(result.Selected)
		album.Mean = new(mean.score().Value)
		album.Coverage = new(2 * float64(u) / float64(u+free+len(positions)))
	}
	result.Score, err = scoreAlbum(files, album)
	return result, err
}

func freeTrackTotal(values []string, positions []TrialPosition, sizes map[int]int) *int {
	var disc *int
	for _, value := range values {
		number, _ := PositionAndTotal([]string{value}, nil)
		if number == nil {
			continue
		}
		if disc != nil && *disc != *number {
			return nil
		}
		disc = number
	}
	if disc == nil {
		return nil
	}

	// Printed disc numbers need not match the internal medium indices.
	var medium *int
	for i := range positions {
		p := &positions[i]
		if p.Track.Disc == nil || *p.Track.Disc != *disc {
			continue
		}
		if medium != nil && *medium != p.Medium {
			return nil
		}
		medium = &p.Medium
	}
	if medium == nil {
		return nil
	}
	for _, p := range positions {
		if p.Medium == *medium && p.Track.Disc != nil && *p.Track.Disc != *disc {
			return nil
		}
	}
	return new(sizes[*medium])
}

// ChooseTrial returns the winning release or nil if none qualifies.
// An incomplete search returns an error without a winner.
func ChooseTrial(sources []TrialSource, releases []TrialRelease, threshold float64, budget int) (*TrialResult, error) {
	var best *TrialResult
	for _, release := range releases {
		candidate, err := previewTrial(sources, release, threshold, budget)
		if err != nil {
			return nil, err
		}
		if len(candidate.Selected) == 0 || candidate.Score.Value < threshold {
			continue
		}
		if best == nil || candidate.Score.Value > best.Score.Value || candidate.Score.Value == best.Score.Value && candidate.ID < best.ID {
			best = &candidate
		}
	}
	return best, nil
}
