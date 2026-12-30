package matching

import (
	"cmp"
	"context"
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

// TrackFor scores only acoustic evidence for this file and Recording.
// A measured zero is distinct from a missing observation.
func (p TrialPosition) TrackFor(fileID string) ExperimentTrack {
	track := p.Track
	track.AcoustID = nil
	if value, ok := p.AcousticByFile[fileID]; ok {
		track.AcoustID = &value
	}
	return track
}

type TrialRelease struct {
	ID        string
	Album     ExperimentAlbum
	Positions []TrialPosition
}

type TrialResult struct {
	ID         string
	Selected   map[string]TrialPosition
	PairScores map[string]float64 `json:"-"`
	Score      ExperimentScore
}

// previewTrial also serves manual selection. Only the catalog applies the
// album threshold. Inputs have unique stable file IDs and position ordinals.
func previewTrial(sources []TrialSource, release TrialRelease, threshold float64, budget int) (TrialResult, error) {
	return PreviewTrial(context.Background(), sources, release, threshold, budget, nil)
}

type ObservePair func(TrialSource, TrialPosition, ExperimentScore, []MatchingFactor)

// PreviewTrial applies only the pair threshold. Review can observe the matrix
// while it is being built without recomputing scores or storing it in the result.
func PreviewTrial(ctx context.Context, sources []TrialSource, release TrialRelease, threshold float64, budget int, observe ObservePair) (TrialResult, error) {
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
			if err := ctx.Err(); err != nil {
				return TrialResult{}, err
			}
			track := p.TrackFor(source.ID)
			var factors *[]MatchingFactor
			if observe != nil {
				factors = new([]MatchingFactor)
			}
			score, err := ScoreTrack(source.File, track, factors)
			if err != nil {
				return TrialResult{}, err
			}
			rows[i].scores[j] = score
			if observe != nil {
				p.Track = track
				observe(source, p, score, *factors)
			}
		}
	}
	layout, err := solveTrial(ctx, rows, threshold, budget)
	if err != nil {
		return TrialResult{}, err
	}
	result := TrialResult{ID: release.ID, Selected: make(map[string]TrialPosition), PairScores: make(map[string]float64)}
	files := make([]albumFile, len(sources))
	means := make([]albumMean, len(positions))
	for i, j := range layout {
		files[i].File = sources[i].File
		if j >= 0 {
			p := positions[j]
			result.Selected[sources[i].ID] = p
			result.PairScores[sources[i].ID] = rows[i].scores[j].Value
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

// UnambiguousDisc returns the printed disc number usable for an unmatched file.
func UnambiguousDisc(values []string) *int {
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
	return disc
}

func freeTrackTotal(values []string, positions []TrialPosition, sizes map[int]int) *int {
	disc := UnambiguousDisc(values)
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

// TrialRanking resolves equal album scores by stable release identity and
// retains the tie for callers that require an unambiguous recovery.
type TrialRanking struct {
	Best *TrialResult
	Tied bool
}

func (ranking *TrialRanking) Consider(candidate TrialResult, threshold float64) {
	if len(candidate.Selected) == 0 || candidate.Score.Value < threshold {
		return
	}
	if ranking.Best == nil || candidate.Score.Value > ranking.Best.Score.Value {
		ranking.Best, ranking.Tied = &candidate, false
	} else if candidate.Score.Value == ranking.Best.Score.Value {
		ranking.Tied = true
		if candidate.ID < ranking.Best.ID {
			ranking.Best = &candidate
		}
	}
}

// ChooseTrial returns the winning release or nil if none qualifies.
// An incomplete search returns an error without a winner.
func ChooseTrial(sources []TrialSource, releases []TrialRelease, threshold float64, budget int) (*TrialResult, error) {
	var ranking TrialRanking
	for _, release := range releases {
		candidate, err := previewTrial(sources, release, threshold, budget)
		if err != nil {
			return nil, err
		}
		ranking.Consider(candidate, threshold)
	}
	return ranking.Best, nil
}
