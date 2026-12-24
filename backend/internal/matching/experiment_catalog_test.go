package matching

import (
	"cmp"
	"errors"
	"slices"
	"strconv"
	"testing"
)

const trialThreshold = 0.70

var errTrialBudget = errors.New("layout search incomplete")

type trialRow struct {
	folders []string
	scores  []experimentScore
}

type trialSource struct {
	id      string
	folders []string
	file    experimentFile
}

// Ordinals identify a position even when printed track numbers repeat.
type trialPosition struct {
	medium, ordinal int
	track           experimentTrack
	acousticByFile  map[string]float64
}

type trialRelease struct {
	id        string
	album     experimentAlbum
	positions []trialPosition
}

type trialResult struct {
	id       string
	selected map[string]trialPosition
	score    experimentScore
}

// previewTrial also serves manual selection. Only the catalog applies the
// album threshold. Inputs have unique stable file IDs and position ordinals.
func previewTrial(sources []trialSource, release trialRelease, threshold float64, budget int) (trialResult, error) {
	sources = slices.Clone(sources)
	slices.SortFunc(sources, func(a, b trialSource) int { return cmp.Compare(a.id, b.id) })
	positions := slices.Clone(release.positions)
	slices.SortFunc(positions, func(a, b trialPosition) int {
		return cmp.Or(cmp.Compare(a.medium, b.medium), cmp.Compare(a.ordinal, b.ordinal))
	})
	sizes := make(map[int]int)
	for _, p := range positions {
		sizes[p.medium]++
	}
	rows := make([]trialRow, len(sources))
	for i, source := range sources {
		folders := slices.Clone(source.folders)
		slices.Sort(folders)
		rows[i] = trialRow{folders: slices.Compact(folders), scores: make([]experimentScore, len(positions))}
		for j, p := range positions {
			track := p.track
			track.AcoustID = nil
			if value, ok := p.acousticByFile[source.id]; ok {
				track.AcoustID = &value
			}
			score, err := scoreTrack(source.file, track)
			if err != nil {
				return trialResult{}, err
			}
			rows[i].scores[j] = score
		}
	}
	layout, err := solveTrial(rows, threshold, budget)
	if err != nil {
		return trialResult{}, err
	}
	result := trialResult{id: release.id, selected: make(map[string]trialPosition)}
	files := make([]albumFile, len(sources))
	means := make([]albumMean, len(positions))
	for i, j := range layout {
		files[i].File = sources[i].file
		if j >= 0 {
			p := positions[j]
			result.selected[sources[i].id] = p
			files[i].Position = new(j)
			files[i].TrackTotal = new(sizes[p.medium])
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
	album := release.album
	album.Mean = nil
	album.Coverage = new(0.0)
	if u := mean.weight; u > 0 {
		free := len(files) - len(result.selected)
		album.Mean = new(mean.score().Value)
		album.Coverage = new(2 * float64(u) / float64(u+free+len(positions)))
	}
	result.score, err = scoreAlbum(files, album)
	return result, err
}

func freeTrackTotal(values []string, positions []trialPosition, sizes map[int]int) *int {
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
		if p.track.Disc == nil || *p.track.Disc != *disc {
			continue
		}
		if medium != nil && *medium != p.medium {
			return nil
		}
		medium = &p.medium
	}
	if medium == nil {
		return nil
	}
	for _, p := range positions {
		if p.medium == *medium && p.track.Disc != nil && *p.track.Disc != *disc {
			return nil
		}
	}
	return new(sizes[*medium])
}

func chooseTrial(sources []trialSource, releases []trialRelease, threshold float64, budget int) (*trialResult, error) {
	var best *trialResult
	for _, release := range releases {
		candidate, err := previewTrial(sources, release, threshold, budget)
		if err != nil {
			return nil, err
		}
		if len(candidate.selected) == 0 || candidate.score.Value < threshold {
			continue
		}
		if best == nil || candidate.score.Value > best.score.Value || candidate.score.Value == best.score.Value && candidate.id < best.id {
			best = &candidate
		}
	}
	return best, nil
}

func checkTrialCatalog(t *testing.T) {
	sources := []trialSource{
		{id: "c", folders: []string{"x"}},
		{id: "a", folders: []string{"x"}},
		{id: "b", folders: []string{"y"}},
		{id: "d", folders: []string{"x"}},
	}
	sources[0].file.Tags = map[string][]string{"TRACKTOTAL": {"1"}}
	release := trialRelease{id: "b", positions: []trialPosition{
		{medium: 2, ordinal: 1, acousticByFile: map[string]float64{"c": 1}},
		{medium: 1, ordinal: 2},
		{medium: 1, ordinal: 1, acousticByFile: map[string]float64{"a": .9, "b": .7, "d": .69}},
	}}
	const budget = 1000
	// Two copies average to .8, the other occupied position scores 1.
	// One file and one position remain free, so completeness is 4/6.
	expected := (8*.9 + 4*(4.0/6) + 1) / 13
	preview, err := previewTrial(sources, release, trialThreshold, budget)
	checkExperimentScore(t, preview.score, err, 13, expected)
	if len(preview.selected) != 3 || preview.selected["c"].medium != 2 || preview.selected["a"].medium != 1 || preview.selected["b"].medium != 1 {
		t.Fatalf("unexpected preview %+v", preview)
	}

	// A free file contributes DISCTOTAL even when its medium is unknown.
	multi := trialRelease{
		album: experimentAlbum{DiscTotal: new(2)},
		positions: []trialPosition{
			{medium: 7, ordinal: 1, track: experimentTrack{Disc: new(1), Number: new(1)}},
			{medium: 9, ordinal: 1, track: experimentTrack{Disc: new(2), Number: new(1)}},
			{medium: 9, ordinal: 2, track: experimentTrack{Disc: new(2), Number: new(2)}},
		},
	}
	checkFree := func(disc []string, weight int, value float64) {
		t.Helper()
		tags := map[string][]string{
			"DISCNUMBER": disc, "DISCTOTAL": {"2"},
			"TRACKNUMBER": {"9"}, "TRACKTOTAL": {"2"},
		}
		free := []trialSource{{id: "free", file: experimentFile{Tags: tags}}}
		got, err := previewTrial(free, multi, trialThreshold, budget)
		checkExperimentScore(t, got.score, err, weight, value)
	}
	checkFree([]string{"2/2"}, 6, 2.0/6)
	checkFree([]string{"1"}, 6, 1.0/6)
	checkFree(nil, 5, 1.0/5)
	checkFree([]string{"3"}, 5, 1.0/5)
	checkFree([]string{"1", "2"}, 5, 1.0/5)
	multi.positions[0].track.Disc = new(2) // Both media now claim disc 2.
	checkFree([]string{"2"}, 5, 1.0/5)

	// Higher surplus (.60 vs .50) loses on album score. The free file
	// d cannot be picked up from this runner-up.
	other := trialRelease{id: "0", positions: []trialPosition{
		{medium: 1, ordinal: 1, acousticByFile: map[string]float64{"d": 1}},
		{medium: 1, ordinal: 2, acousticByFile: map[string]float64{"a": 1}},
		{medium: 1, ordinal: 3},
	}}
	equal := release
	equal.id = "a"
	catalog := []trialRelease{release, other, equal}
	for range 2 {
		best, err := chooseTrial(sources, catalog, trialThreshold, budget)
		if err != nil || best == nil || best.id != "a" || len(best.selected) != 3 || best.score != preview.score {
			t.Fatalf("catalog winner %+v, %v", best, err)
		}
		slices.Reverse(sources)
		slices.Reverse(release.positions)
		slices.Reverse(catalog)
	}

	// An incomplete search cannot produce a catalog verdict.
	overlap := slices.Clone(sources)
	overlap[0].folders = []string{"x", "y"}
	if got, err := chooseTrial(overlap, catalog, trialThreshold, 1); got != nil || !errors.Is(err, errTrialBudget) {
		t.Fatalf("budget %+v, %v", got, err)
	}

	// A manual preview still shows a qualifying pair below the album threshold.
	weak := trialRelease{id: "weak", positions: []trialPosition{{acousticByFile: map[string]float64{"a": .7}}}}
	manual, err := previewTrial(sources, weak, trialThreshold, budget)
	if err != nil || len(manual.selected) != 1 || manual.score.Value >= trialThreshold {
		t.Fatalf("manual %+v, %v", manual, err)
	}
	if got, err := chooseTrial(sources, []trialRelease{weak}, trialThreshold, budget); err != nil || got != nil {
		t.Fatalf("automatic %+v, %v", got, err)
	}

	// Repeated addition of .7 in float64 can move the album below
	// threshold even though both mean and completeness are exactly .7.
	boundary := make([]trialSource, 14)
	exact := trialRelease{positions: make([]trialPosition, 26)}
	for i := range exact.positions {
		exact.positions[i].ordinal = i
		if i < len(boundary) {
			id := strconv.Itoa(i)
			boundary[i] = trialSource{id: id, folders: []string{"x"}}
			exact.positions[i].acousticByFile = map[string]float64{id: trialThreshold}
		}
	}
	if got, err := chooseTrial(boundary, []trialRelease{exact}, trialThreshold, budget); err != nil || got == nil || got.score.Value != trialThreshold {
		t.Fatalf("album threshold %+v, %v", got, err)
	}

	// Equal cells use file IDs first, then medium and position.
	tied := []trialSource{{id: "b", folders: []string{"x"}}, {id: "a", folders: []string{"x"}}}
	for i := range tied {
		tied[i].file.Filename = "Song.flac"
	}
	pair := trialRelease{positions: []trialPosition{{medium: 2, track: experimentTrack{Title: "Song"}}, {medium: 1, track: experimentTrack{Title: "Song"}}}}
	for range 2 {
		got, err := chooseTrial(tied, []trialRelease{pair}, 1, budget)
		if err != nil || got == nil || got.selected["a"].medium != 1 || got.selected["b"].medium != 2 {
			t.Fatalf("tie %+v, %v", got, err)
		}
		slices.Reverse(tied)
		slices.Reverse(pair.positions)
	}
}
