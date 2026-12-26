package matching

import (
	"context"
	"errors"
	"math"
	"math/big"
	"slices"
	"testing"
)

func TestExperimentLayout(t *testing.T) {
	t.Run("cancellation during scoring discards the layout", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		result, err := PreviewTrial(ctx, []TrialSource{{ID: "source"}}, TrialRelease{ID: "release", Positions: []TrialPosition{{}}}, TrialThreshold, 10, func(TrialSource, TrialPosition, ExperimentScore, []MatchingFactor) { cancel() })
		if !errors.Is(err, context.Canceled) || result.ID != "" {
			t.Fatalf("canceled layout: %+v, %v", result, err)
		}
	})
	row := func(folders string, values ...float64) trialRow {
		var r trialRow
		for _, folder := range folders {
			r.folders = append(r.folders, string(folder))
		}
		for _, value := range values {
			r.scores = append(r.scores, ExperimentScore{Value: value, Weight: 1})
		}
		return r
	}
	check := func(t *testing.T, rows []trialRow, threshold float64, want []int) {
		t.Helper()
		oracle := exhaustiveTrial(rows, threshold)
		if want != nil && !slices.Equal(oracle, want) {
			t.Fatalf("oracle %v, want %v", oracle, want)
		}
		want = oracle
		got, err := solveTrial(t.Context(), rows, threshold, 10000)
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("solveTrial(%v, %g) = (%v, %v), want %v", rows, threshold, got, err, want)
		}
	}

	for _, tc := range []struct {
		name string
		rows []trialRow
		want []int
	}{
		{"two beat one", []trialRow{
			row("a", .995, .99), row("a", .75, 0),
		}, []int{1, 0}},
		{"two beat three", []trialRow{
			row("a", .78, .99, 0), row("a", 0, .76, .98), row("a", 0, 0, .72),
		}, []int{1, 2, -1}},
		{"threshold breaks tie by count", []trialRow{
			row("a", .9, .9), row("a", .7, math.Nextafter(.7, 0)),
		}, []int{1, 0}},
		{"one ulp beats extra assignment", []trialRow{
			row("a", math.Nextafter(.9, 1), .9), row("a", .7, 0),
		}, []int{0, -1}},
		{"one ulp beats earlier position", []trialRow{
			row("a", .75, math.Nextafter(.75, 1)), row("a", .75, .75),
		}, []int{1, 0}},
		{"free sorts last", []trialRow{
			row("a", .7, .7), row("a", .7, .7), row("a", .7, .7),
		}, []int{0, 1, -1}},
		{"disjoint copies beat shared file", []trialRow{
			row("a", .9), row("ab", 1), row("b", .9),
		}, []int{0, -1, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check(t, tc.rows, .7, tc.want)
		})
	}

	t.Run("missing score at zero threshold", func(t *testing.T) {
		r := row("a", 0, 0)
		r.scores[0] = ExperimentScore{}
		check(t, []trialRow{r}, 0, []int{1})
	})

	t.Run("rounded sums hide a better assignment", func(t *testing.T) {
		// Both sums round to 1 after subtracting the threshold.
		for _, folders := range []string{"a", "ab"} {
			rows := []trialRow{
				row("a", .5, math.Nextafter(.5, 1)),
				row(folders, 1, 1), row("b", 0, 0),
			}
			check(t, rows, .25, []int{1, 0, -1})
		}
	})

	permutations := [][3]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}}
	for _, folders := range [][3]string{{"a", "a", "a"}, {"a", "ab", "b"}} {
		base := []trialRow{
			row(folders[0], .875, .875, .5),
			row(folders[1], 1, .75, .875),
			row(folders[2], .875, .875, .5),
		}
		for _, files := range permutations {
			for _, tracks := range permutations {
				rows := make([]trialRow, len(files))
				for i, file := range files {
					rows[i].folders = base[file].folders
					for _, track := range tracks {
						rows[i].scores = append(rows[i].scores, base[file].scores[track])
					}
				}
				check(t, rows, .75, nil)
			}
		}
	}

	t.Run("budget exhausted", func(t *testing.T) {
		rows := []trialRow{row("ab", 1, .8), row("bc", 1, .9), row("c", 1, .85)}
		if _, err := solveTrial(t.Context(), rows, .7, 1); !errors.Is(err, errTrialBudget) {
			t.Fatalf("budget 1: got %v, want %v", err, errTrialBudget)
		}
		check(t, rows, .7, nil)
	})
}

// Enumerate in lexical order, with the last digit of each radix meaning free.
// Keep the first optimum and compare the exact values of the input floats.
func exhaustiveTrial(rows []trialRow, threshold float64) []int {
	total := 1
	for _, r := range rows {
		total *= len(r.scores) + 1
	}
	limit := new(big.Rat).SetFloat64(threshold)
	var bestSum big.Rat
	bestCount := -1
	var best []int
	picks := make([]int, len(rows))
next:
	for code := range total {
		rest := code
		var sum, delta big.Rat
		count := 0
		for i := len(rows) - 1; i >= 0; i-- {
			r := rows[i]
			radix := len(r.scores) + 1
			col := rest % radix
			rest /= radix
			if col == len(r.scores) {
				picks[i] = -1
				continue
			}
			score := r.scores[col]
			if score.Weight == 0 || score.Value < threshold {
				continue next
			}
			for j := i + 1; j < len(rows); j++ {
				if picks[j] == col {
					for _, folder := range r.folders {
						if slices.Contains(rows[j].folders, folder) {
							continue next
						}
					}
				}
			}
			picks[i] = col
			count++
			delta.SetFloat64(score.Value)
			sum.Add(&sum, delta.Sub(&delta, limit))
		}
		if cmp := sum.Cmp(&bestSum); cmp > 0 || cmp == 0 && count > bestCount {
			bestSum.Set(&sum)
			bestCount = count
			best = slices.Clone(picks)
		}
	}
	return best
}
