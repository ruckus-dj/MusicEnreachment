package main

import (
	"encoding/json"
	"io"
	"maps"
	"slices"

	mb "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type modeTotals struct {
	Automatic, Full, Partial, Manual int
	MixedAutomatic, MixedManual      int
	ReplayNanoseconds                int64
}

type changes struct {
	Lost, Gained, LostFromLaterPasses, Recording, Edition, Position int
}

type expenses struct {
	Execution, Lookup, Expansion cost
}

type comparisonReport struct {
	expenses
	ExcludedCosts                                        expenses
	FailedReplayNanoseconds                              int64
	Compared, NotComparable, ReplayErrors                int
	Excluded                                             map[string]int
	Artist, Fallback, Mixed, SplitAssignments            int
	Applied, ApplyFailed, Published, PublishFailed       int
	ControlFiles, Assigned, PublishKnown, PublishUnknown int
	AssignmentFiles, PublicationFiles, IntersectionFiles int
	PublicationExcluded                                  map[string]int
	ControlExcluded                                      map[string]int

	Modes   map[string]*modeTotals
	Changes map[string]*changes
	Local   []groupReview `json:",omitempty"`
}

type assignmentReview struct {
	Selected      *assignment
	Stage, Pass   int
	Reason, Apply string
}

type groupReview struct {
	Group               string
	Excluded            string
	Assignments         map[string]map[string]assignment
	PublicationExcluded map[string]string
	Publish             map[string]string
	Current             map[string]publication
	ControlExcluded     string
	Outcomes            map[string]assignmentReview
}

func runComparison(input io.Reader, output io.Writer) int {
	return compareBatch(input, output, false)
}

var contrasts = [][2]string{
	{"A", "AFirstPass"}, {"AFirstPass", "B"}, {"A", "B"}, {"A", "C"}, {"A", "D"}, {"A", "DWithoutScore"},
	{"B", "C"}, {"C", "D"}, {"B", "DWithoutScore"}, {"DWithoutScore", "D"},
}

func compareBatch(input io.Reader, output io.Writer, local bool) int {
	var rows []comparison
	if !decodeInput(input, &rows) || len(rows) == 0 {
		return 1
	}
	r := comparisonReport{Excluded: map[string]int{}, Modes: map[string]*modeTotals{}, Changes: map[string]*changes{}}
	r.PublicationExcluded = map[string]int{}
	r.ControlExcluded = map[string]int{}
	for _, name := range []string{"A", "AFirstPass", "B", "C", "D", "DWithoutScore"} {
		r.Modes[name] = new(modeTotals)
	}
	for _, pair := range contrasts {
		r.Changes[pair[0]+">"+pair[1]] = new(changes)
	}
	groups, files := map[string]int{}, map[string]int{}
	var threshold *float64
	for _, row := range rows {
		if row.Control.Origin != rows[0].Control.Origin || row.Control.Parameters != rows[0].Control.Parameters {
			return 1
		}
		if t := row.Control.Input.Threshold; t != nil {
			if threshold != nil && *t != *threshold {
				return 1
			}
			threshold = t
		}
		groups[row.Control.Group]++
		for _, src := range row.Control.Input.Sources {
			files[src.ID]++
		}
	}
	for _, row := range rows {
		review := groupReview{Group: row.Control.Group}
		trial, reason := row.prepare()
		review.Excluded = reason
		// A can be observed independently when preparation is absent.
		// A supplied freeze seal must still cover the entire row.
		switch {
		case reason == "invalid_control" || reason == "changed_control":
			review.ControlExcluded = reason
		case row.PreparedSeal != "" && row.PreparedSeal != row.preparedSeal():
			review.ControlExcluded = "changed_experiment"
		}
		if review.Excluded == "" && (row.PreparedSeal == "" || review.ControlExcluded != "") {
			review.Excluded = "changed_experiment"
		}
		if groups[row.Control.Group] != 1 {
			review.Excluded, review.ControlExcluded = "duplicate_group", "duplicate_group"
		} else {
			for _, src := range row.Control.Input.Sources {
				if files[src.ID] != 1 {
					review.Excluded, review.ControlExcluded = "duplicate_file", "duplicate_file"
					break
				}
			}
		}
		if review.Excluded == "" {
			elapsed := map[string]int64{}
			modes, err := replayModes(trial, row.results(), elapsed)
			if err != nil {
				review.Excluded = "replay"
				r.ReplayErrors++
				for _, ns := range elapsed {
					r.FailedReplayNanoseconds += ns
				}
			} else {
				r.add(row, modes, elapsed)
				review.Assignments = modes
			}
		}
		if review.Excluded != "" {
			r.ExcludedCosts.add(row)
			r.NotComparable++
			r.Excluded[review.Excluded]++
		}
		if review.ControlExcluded == "" {
			r.addControl(row.Control, &review)
		} else {
			r.ControlExcluded[review.ControlExcluded]++
		}
		if local {
			r.Local = append(r.Local, review)
		}
	}
	if json.NewEncoder(output).Encode(r) != nil {
		return 1
	}
	return 0
}

func (row comparison) prepare() (*service.IdentificationTrial, string) {
	c := row.Control
	if c.Complete && (row.Seal == "" || row.Seal != digest(c)) {
		return nil, "changed_control"
	}
	if !c.valid() {
		return nil, "invalid_control"
	}
	if !row.Complete || row.Additional == nil || !row.Lookup.valid() || !row.Expansion.valid() {
		return nil, "incomplete_search"
	}
	var ids mb.TrialIDs
	seen := map[string]bool{}
	for _, result := range row.Identification {
		if _, ok := c.A[result.FileID]; !ok || seen[result.FileID] || result.Source != c.Versions[result.FileID] {
			return nil, "identification"
		}
		switch result.State {
		case domain.IdentificationReady:
			for _, hit := range result.Candidates {
				if hit.Score != nil && !(*hit.Score >= 0 && *hit.Score <= 1) {
					return nil, "identification_invalid"
				}
				if err := ids.Add(hit.RecordingIDs, hit.ReleaseIDs); err != nil {
					return nil, "identification_invalid"
				}
			}
		case domain.IdentificationPending, domain.IdentificationCancelled, domain.IdentificationFailed, domain.IdentificationSkipped:
			return nil, "identification_" + string(result.State)
		default:
			return nil, "identification_invalid"
		}
		seen[result.FileID] = true
	}
	if len(seen) != len(c.A) {
		return nil, "identification"
	}
	in := c.Input
	in.Additional = row.Additional
	trial, ok := in.catalog()
	if !ok || !validCards(trial.Additional, row.AdditionalCounts) {
		return nil, "additional_cards"
	}
	// Check conflicts even for additional releases filtered out by M13.
	counts := maps.Clone(c.PositionCounts)
	maps.Copy(counts, row.AdditionalCounts)
	if !validCards(slices.Concat(trial.Text, trial.Additional), counts) {
		return nil, "additional_cards"
	}
	trial.Threshold = *in.Threshold
	return trial, ""
}

func (row comparison) results() []domain.IdentificationResult {
	var results []domain.IdentificationResult
	for _, result := range row.Identification {
		results = append(results, domain.IdentificationResult{
			FileID: result.FileID, Code: "acoustid", State: result.State, Candidates: result.Candidates,
		})
	}
	return results
}

func (e *expenses) add(row comparison) {
	e.Execution.add(row.Control.Execution)
	e.Lookup.add(row.Lookup)
	e.Expansion.add(row.Expansion)
}

func (c *cost) add(other *cost) {
	if !other.valid() {
		return
	}
	c.Requests += other.Requests
	c.Milliseconds += other.Milliseconds
	c.Errors += other.Errors
}

func (r *comparisonReport) add(row comparison, modes map[string]map[string]assignment, elapsed map[string]int64) {
	c := row.Control
	r.Compared++
	if c.Input.Artist != nil {
		r.Artist++
	} else {
		r.Fallback++
	}
	if c.Mixed {
		r.Mixed++
	}
	r.expenses.add(row)
	modes["AFirstPass"] = map[string]assignment{}
	modes["A"] = map[string]assignment{}
	for id, a := range c.A {
		if a.Selected != nil {
			modes["A"][id] = *a.Selected
			if a.Pass > 0 {
				r.SplitAssignments++
			} else {
				modes["AFirstPass"][id] = *a.Selected
			}
		}
	}
	r.AssignmentFiles += len(c.A)
	for name, selected := range modes {
		m := r.Modes[name]
		m.ReplayNanoseconds += elapsed[name]
		m.Automatic += len(selected)
		m.Manual += len(c.A) - len(selected)
		if len(selected) == len(c.A) {
			m.Full++
		} else if len(selected) > 0 {
			m.Partial++
		}
		if c.Mixed {
			m.MixedAutomatic += len(selected)
			m.MixedManual += len(c.A) - len(selected)
		}
	}
	for _, pair := range contrasts {
		d := r.Changes[pair[0]+">"+pair[1]]
		for id, a := range c.A {
			before, had := modes[pair[0]][id]
			after, has := modes[pair[1]][id]
			switch {
			case had && !has:
				d.Lost++
				if pair[0] == "A" && a.Pass > 0 {
					d.LostFromLaterPasses++
				}
			case !had && has:
				d.Gained++
			case had && has:
				if before.Edition != after.Edition {
					d.Edition++
				}
				if before.Recording != after.Recording {
					d.Recording++
				}
				if before.Medium != after.Medium || before.Ordinal != after.Ordinal {
					d.Position++
				}
			}
		}
	}
}

func (r *comparisonReport) addControl(c control, review *groupReview) {
	r.ControlFiles += len(c.A)
	review.PublicationExcluded = map[string]string{}
	review.Publish = map[string]string{}
	review.Current = map[string]publication{}
	review.Outcomes = map[string]assignmentReview{}
	for id, a := range c.A {
		if a.Selected != nil {
			r.Assigned++
		}
		// Expose the pass, stage, reason and apply outcome independently of
		// the experiment. Keep unverified publication claims out of review.
		review.Outcomes[id] = assignmentReview{a.Selected, a.Stage, a.Pass, a.Reason, a.Apply}
		switch a.Apply {
		case "done":
			r.Applied++
		case "failed":
			r.ApplyFailed++
		}
		status, reason := c.publicationEvidence(id)
		if status == "" {
			r.PublishUnknown++
		} else {
			r.PublishKnown++
			review.Publish[id] = status
		}
		switch status {
		case "done":
			r.Published++
		case "failed":
			r.PublishFailed++
		}
		if reason != "" {
			review.PublicationExcluded[id] = reason
			r.PublicationExcluded[reason]++
			continue
		}
		review.Current[id] = *a.Current
		r.PublicationFiles++
		if review.Excluded == "" {
			r.IntersectionFiles++
		}
	}
}
