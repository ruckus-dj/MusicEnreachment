package main

import (
	"encoding/json"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

// Database identities only bind the execution witness to a saved first pass.
// They never become stable file keys or part of the detached control.
type captureEvidence struct {
	Control                                      control
	GroupID, RunID, Revision, Policy             string
	Members                                      map[string]string
	Mixed                                        *bool
	BeforeSplit, WithoutAcoustID                 bool
	BuildVerified, ProbesVerified, CardsVerified bool
	OutcomesVerified, CurrentVerified            bool
}

type captureResult struct {
	Control  control
	Excluded string
}

func runCapture(dsn string, input io.Reader, output io.Writer) int {
	var batch []captureEvidence
	if !decodeInput(input, &batch) || len(batch) == 0 {
		return 1
	}
	groups := make([]string, 0, len(batch))
	seen := map[string]bool{}
	for _, e := range batch {
		if seen[e.GroupID] {
			return 1
		}
		seen[e.GroupID] = true
		if captureID(e.GroupID) {
			groups = append(groups, e.GroupID)
		}
	}
	rows, err := readCapture(dsn, groups)
	if err != nil {
		return 1
	}
	byGroup := map[string]captureEvaluation{}
	for _, m := range rows {
		byGroup[m.GroupID] = m
	}
	results := make([]captureResult, len(batch))
	for i, e := range batch {
		results[i] = prepareCapture(e, byGroup[e.GroupID])
	}
	if json.NewEncoder(output).Encode(results) != nil {
		return 1
	}
	return 0
}

func captureID(s string) bool {
	id, err := uuid.Parse(s)
	return err == nil && id != uuid.Nil && id.String() == s
}

func prepareCapture(e captureEvidence, saved captureEvaluation) captureResult {
	c := e.Control
	// Keep the policy in the sealed parameters even for excluded rows in a batch.
	params, _ := json.Marshal([]string{e.Policy, c.Parameters})
	settings := strings.TrimSpace(c.Parameters)
	c.Parameters = string(params)
	exclude := func(reason string) captureResult {
		c = control{Origin: c.Origin, Group: c.Group, Parameters: c.Parameters, Execution: c.Execution}
		return captureResult{Control: c, Excluded: reason}
	}
	if !captureID(e.GroupID) || !captureID(e.RunID) || !captureID(e.Revision) {
		return exclude("missing_execution_binding")
	}
	if !e.BuildVerified || c.Revision == "" {
		return exclude("unverified_build")
	}
	if !e.ProbesVerified {
		return exclude("unverified_probe")
	}
	if !e.CardsVerified || !c.Complete {
		return exclude("unverified_cards")
	}
	if !e.BeforeSplit || e.Mixed == nil || *e.Mixed != c.Mixed {
		return exclude("unverified_group")
	}
	if !e.WithoutAcoustID || settings == "" || e.Policy != "matching-rapidfuzz-v1" {
		return exclude("unverified_parameters")
	}
	if !e.OutcomesVerified {
		return exclude("unverified_outcomes")
	}
	if !e.CurrentVerified {
		return exclude("unverified_current")
	}
	if saved.GroupID == "" {
		return exclude("missing_evaluation")
	}
	if saved.RunID != e.RunID || saved.Revision != e.Revision || saved.GroupID != e.GroupID {
		return exclude("different_evaluation")
	}
	threshold, err := strconv.ParseFloat(saved.Threshold, 64)
	if err != nil || c.Input.Threshold == nil || threshold != *c.Input.Threshold || saved.Policy != e.Policy {
		return exclude("different_parameters")
	}
	if len(saved.Hashes) != len(e.Members) || len(e.Members) != len(c.Versions) {
		return exclude("different_members")
	}
	files := map[string]string{}
	for file, v := range c.Versions {
		id := e.Members[file]
		hash, ok := saved.Hashes[id]
		if !ok || !captureID(id) || files[id] != "" {
			return exclude("different_members")
		}
		if !digestValid(hash) {
			return exclude("missing_source_sha256")
		}
		if hash != v.SHA256 {
			return exclude("different_source_sha256")
		}
		files[id] = file
	}
	if !c.valid() {
		return exclude("invalid_control")
	}
	if !saved.sameCandidates(c.Input) {
		return exclude("different_candidates")
	}
	if !saved.sameDecision(c.A, files) {
		return exclude("different_decision")
	}
	return captureResult{Control: c}
}

func sameIDs(cards []experimentRelease, ids []string) bool {
	if ids == nil || len(cards) != len(ids) {
		return false
	}
	actual := make([]string, len(cards))
	for i, card := range cards {
		actual[i] = card.ID
	}
	slices.Sort(actual)
	return slices.Equal(actual, ids)
}

func (s captureEvaluation) sameCandidates(in experimentInput) bool {
	if in.Artist != nil {
		return s.Kind == "artist_current_v1" && sameIDs(in.Artist, s.Artist)
	}
	if s.Kind != "fallback_current_v1" || len(s.Fallback) != len(in.Fallback) || (s.Completion != "full_edition" && s.Completion != "exhausted") {
		return false
	}
	for i, stage := range s.Fallback {
		if stage.Index == nil || *stage.Index != i || !sameIDs(in.Fallback[i], stage.IDs) {
			return false
		}
	}
	return true
}

// Only the first pass survives here. Later passes must be witnessed separately.
func (s captureEvaluation) sameDecision(outcomes map[string]observation, files map[string]string) bool {
	// The saved member key is a UUID, independent of the application's SHA key.
	var d struct {
		Version int
		GroupID string `json:"group_id"`
		Policy  string `json:"policy_version"`
		Outcome string
		Split   bool `json:"split_leftovers"`
		Release *struct {
			ID  string `json:"provider_release_id"`
			Key string `json:"provider_release_key"`
		} `json:"selected_release"`
		Assignments []struct {
			Member           string `json:"file_member_id"`
			Track            string `json:"provider_track_id"`
			Medium, Position int
		}
	}
	if !decodeInput(strings.NewReader(s.Decision), &d) || d.Version != 1 || d.GroupID != s.GroupID || d.Policy != s.Policy || d.Assignments == nil {
		return false
	}
	switch d.Outcome {
	case "unique":
		if len(d.Assignments) == 0 || d.Release == nil || !captureID(d.Release.ID) {
			return false
		}
	case "tie", "infeasible", "review":
		if d.Release != nil || len(d.Assignments) != 0 || d.Split {
			return false
		}
	default:
		return false
	}
	stage := 1
	if s.Kind == "fallback_current_v1" {
		if (s.Selected != nil) != (len(d.Assignments) > 0) || (s.Completion == "full_edition" && s.Selected == nil) || (d.Split && s.Completion != "full_edition") {
			return false
		}
		if s.Selected != nil {
			stage = *s.Selected + 1
			for i, candidate := range s.Fallback {
				if slices.Contains(candidate.IDs, d.Release.Key) {
					if i != *s.Selected {
						return false
					}
					break
				}
			}
		}
	}
	if d.Outcome == "unique" && d.Split != (len(d.Assignments) < len(files)) {
		return false
	}
	for _, p := range d.Assignments {
		file, ok := files[p.Member]
		a := outcomes[file]
		if !ok || !captureID(p.Track) || a.Pass != 0 || a.Stage != stage || a.Selected == nil || a.Selected.Edition != d.Release.Key || a.Selected.Medium != p.Medium || a.Selected.Ordinal != p.Position {
			return false
		}
		delete(files, p.Member)
	}
	for _, file := range files {
		a := outcomes[file]
		if d.Split != (a.Pass > 0) || a.Pass == 0 && a.Selected != nil {
			return false
		}
	}
	return true
}
