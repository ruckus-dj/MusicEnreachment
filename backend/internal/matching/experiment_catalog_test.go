package matching

import (
	"errors"
	"slices"
	"strconv"
	"testing"
)

func checkTrialCatalog(t *testing.T) {
	sources := []TrialSource{
		{ID: "c", Folders: []string{"x"}},
		{ID: "a", Folders: []string{"x"}},
		{ID: "b", Folders: []string{"y"}},
		{ID: "d", Folders: []string{"x"}},
	}
	sources[0].File.Tags = map[string][]string{"TRACKTOTAL": {"1"}}
	release := TrialRelease{ID: "b", Positions: []TrialPosition{
		{Medium: 2, Ordinal: 1, AcousticByFile: map[string]float64{"c": 1}},
		{Medium: 1, Ordinal: 2},
		{Medium: 1, Ordinal: 1, AcousticByFile: map[string]float64{"a": .9, "b": .7, "d": .69}},
	}}
	const budget = 1000
	// Two copies average to .8, the other occupied position scores 1.
	// One file and one position remain free, so completeness is 4/6.
	expected := (8*.9 + 4*(4.0/6) + 1) / 13
	preview, err := previewTrial(sources, release, TrialThreshold, budget)
	checkExperimentScore(t, preview.Score, err, 13, expected)
	if len(preview.Selected) != 3 || preview.Selected["c"].Medium != 2 || preview.Selected["a"].Medium != 1 || preview.Selected["b"].Medium != 1 {
		t.Fatalf("unexpected preview %+v", preview)
	}

	// A free file contributes DISCTOTAL even when its medium is unknown.
	multi := TrialRelease{
		Album: ExperimentAlbum{DiscTotal: new(2)},
		Positions: []TrialPosition{
			{Medium: 7, Ordinal: 1, Track: ExperimentTrack{Disc: new(1), Number: new(1)}},
			{Medium: 9, Ordinal: 1, Track: ExperimentTrack{Disc: new(2), Number: new(1)}},
			{Medium: 9, Ordinal: 2, Track: ExperimentTrack{Disc: new(2), Number: new(2)}},
		},
	}
	checkFree := func(disc []string, weight int, value float64) {
		t.Helper()
		tags := map[string][]string{
			"DISCNUMBER": disc, "DISCTOTAL": {"2"},
			"TRACKNUMBER": {"9"}, "TRACKTOTAL": {"2"},
		}
		free := []TrialSource{{ID: "free", File: ExperimentFile{Tags: tags}}}
		got, err := previewTrial(free, multi, TrialThreshold, budget)
		checkExperimentScore(t, got.Score, err, weight, value)
	}
	checkFree([]string{"2/2"}, 6, 2.0/6)
	checkFree([]string{"1"}, 6, 1.0/6)
	checkFree(nil, 5, 1.0/5)
	checkFree([]string{"3"}, 5, 1.0/5)
	checkFree([]string{"1", "2"}, 5, 1.0/5)
	multi.Positions[0].Track.Disc = new(2) // Both media now claim disc 2.
	checkFree([]string{"2"}, 5, 1.0/5)

	// Higher surplus (.60 vs .50) loses on album score. The free file
	// d cannot be picked up from this runner-up.
	other := TrialRelease{ID: "0", Positions: []TrialPosition{
		{Medium: 1, Ordinal: 1, AcousticByFile: map[string]float64{"d": 1}},
		{Medium: 1, Ordinal: 2, AcousticByFile: map[string]float64{"a": 1}},
		{Medium: 1, Ordinal: 3},
	}}
	equal := release
	equal.ID = "a"
	catalog := []TrialRelease{release, other, equal}
	for range 2 {
		best, err := ChooseTrial(sources, catalog, TrialThreshold, budget)
		if err != nil || best == nil || best.ID != "a" || len(best.Selected) != 3 || best.Score != preview.Score {
			t.Fatalf("catalog winner %+v, %v", best, err)
		}
		slices.Reverse(sources)
		slices.Reverse(release.Positions)
		slices.Reverse(catalog)
	}

	// An incomplete search cannot produce a catalog verdict.
	overlap := slices.Clone(sources)
	overlap[0].Folders = []string{"x", "y"}
	if got, err := ChooseTrial(overlap, catalog, TrialThreshold, 1); got != nil || !errors.Is(err, errTrialBudget) {
		t.Fatalf("budget %+v, %v", got, err)
	}

	// A manual preview still shows a qualifying pair below the album threshold.
	weak := TrialRelease{ID: "weak", Positions: []TrialPosition{{AcousticByFile: map[string]float64{"a": .7}}}}
	manual, err := previewTrial(sources, weak, TrialThreshold, budget)
	if err != nil || len(manual.Selected) != 1 || manual.Score.Value >= TrialThreshold {
		t.Fatalf("manual %+v, %v", manual, err)
	}
	if got, err := ChooseTrial(sources, []TrialRelease{weak}, TrialThreshold, budget); err != nil || got != nil {
		t.Fatalf("automatic %+v, %v", got, err)
	}

	// Repeated addition of .7 in float64 can move the album below
	// threshold even though both mean and completeness are exactly .7.
	boundary := make([]TrialSource, 14)
	exact := TrialRelease{Positions: make([]TrialPosition, 26)}
	for i := range exact.Positions {
		exact.Positions[i].Ordinal = i
		if i < len(boundary) {
			id := strconv.Itoa(i)
			boundary[i] = TrialSource{ID: id, Folders: []string{"x"}}
			exact.Positions[i].AcousticByFile = map[string]float64{id: TrialThreshold}
		}
	}
	if got, err := ChooseTrial(boundary, []TrialRelease{exact}, TrialThreshold, budget); err != nil || got == nil || got.Score.Value != TrialThreshold {
		t.Fatalf("album threshold %+v, %v", got, err)
	}

	// Equal cells use file IDs first, then medium and position.
	tied := []TrialSource{{ID: "b", Folders: []string{"x"}}, {ID: "a", Folders: []string{"x"}}}
	for i := range tied {
		tied[i].File.Filename = "Song.flac"
	}
	pair := TrialRelease{Positions: []TrialPosition{{Medium: 2, Track: ExperimentTrack{Title: "Song"}}, {Medium: 1, Track: ExperimentTrack{Title: "Song"}}}}
	for range 2 {
		got, err := ChooseTrial(tied, []TrialRelease{pair}, 1, budget)
		if err != nil || got == nil || got.Selected["a"].Medium != 1 || got.Selected["b"].Medium != 2 {
			t.Fatalf("tie %+v, %v", got, err)
		}
		slices.Reverse(tied)
		slices.Reverse(pair.Positions)
	}
}
