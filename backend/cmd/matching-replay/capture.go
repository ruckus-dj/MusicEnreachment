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
	PublishVerified                              bool
	CurrentByFile                                map[string]bool
}

type captureResult struct {
	Control             control
	Excluded            string
	PublicationExcluded map[string]string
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
		if byGroup[m.GroupID].GroupID != "" {
			return 1
		}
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
	if c.CurrentVerified || c.PublishVerified || c.CurrentByFile != nil || c.CaptureSeal != "" {
		return exclude("invalid_control")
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
		if !ok || file == "" || !captureID(id) || files[id] != "" {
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
	c.CurrentVerified = e.CurrentVerified
	c.PublishVerified = e.PublishVerified
	c.CurrentByFile = e.CurrentByFile
	c.CaptureSeal = c.captureSeal()
	if c.CaptureSeal == "" || !c.valid() {
		return exclude("invalid_control")
	}
	if !saved.sameCandidates(c.Input) {
		return exclude("different_candidates")
	}
	if !saved.sameDecision(c.A, files) {
		return exclude("different_decision")
	}
	if saved.Kind == "fallback_current_v1" {
		// A full edition covers each position exactly once, even without a split.
		positions := map[experimentPosition]bool{}
		edition, assigned := "", 0
		for _, a := range c.A {
			if p := a.Selected; a.Pass == 0 && p != nil {
				edition = p.Edition
				positions[experimentPosition{p.Medium, p.Ordinal}] = true
				assigned++
			}
		}
		full := assigned > 0 && assigned == len(positions) && assigned == c.PositionCounts[edition]
		if full != (saved.Completion == "full_edition") {
			return exclude("different_decision")
		}
	}
	return captureResult{Control: c, PublicationExcluded: c.publicationExcluded()}
}

func sameIDs(cards []experimentRelease, ids []string) bool {
	if cards == nil || ids == nil || len(cards) != len(ids) {
		return false
	}
	actual := make([]string, len(cards))
	for i, card := range cards {
		actual[i] = card.ID
	}
	slices.Sort(actual)
	for i, id := range ids {
		if !captureID(id) || id != actual[i] || i > 0 && id == ids[i-1] {
			return false
		}
	}
	return true
}

func (s captureEvaluation) validRoute() bool {
	if s.Kind == "artist_current_v1" {
		return s.Artist != nil && s.Fallback == nil && s.Selected == nil && s.Completion == ""
	}
	if s.Kind != "fallback_current_v1" || s.Artist != nil || len(s.Fallback) == 0 ||
		(s.Completion != "full_edition" && s.Completion != "exhausted") {
		return false
	}
	for i, stage := range s.Fallback {
		if stage.Index == nil || *stage.Index != i || stage.IDs == nil {
			return false
		}
	}
	return true
}

func (s captureEvaluation) sameCandidates(in experimentInput) bool {
	if !s.validRoute() {
		return false
	}
	if s.Artist != nil {
		return in.Fallback == nil && sameIDs(in.Artist, s.Artist)
	}
	if in.Artist != nil || len(s.Fallback) != len(in.Fallback) {
		return false
	}
	for i, stage := range s.Fallback {
		if !sameIDs(in.Fallback[i], stage.IDs) {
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
	if !s.validRoute() || !decodeInput(strings.NewReader(s.Decision), &d) || d.Version != 1 || d.GroupID != s.GroupID ||
		d.Policy != s.Policy || d.Assignments == nil || len(files) == 0 || len(files) != len(outcomes) {
		return false
	}
	switch d.Outcome {
	case "unique":
		if len(d.Assignments) == 0 || d.Release == nil || !captureID(d.Release.ID) || !captureID(d.Release.Key) ||
			d.Split != (len(d.Assignments) < len(files)) || d.Split && len(d.Assignments) < 2 {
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
	hasCandidates := len(s.Artist) > 0
	if s.Artist != nil {
		if d.Release != nil && !slices.Contains(s.Artist, d.Release.Key) {
			return false
		}
	} else {
		if (s.Selected != nil) != (d.Release != nil) ||
			s.Completion == "full_edition" && s.Selected == nil || d.Split && s.Completion != "full_edition" {
			return false
		}
		stage = 0
		for i, candidate := range s.Fallback {
			hasCandidates = hasCandidates || len(candidate.IDs) > 0
			if d.Release != nil && slices.Contains(candidate.IDs, d.Release.Key) {
				stage = i + 1
				break
			}
		}
		if s.Selected != nil && (stage == 0 || *s.Selected != stage-1) {
			return false
		}
	}
	// Copies may share a slot, but the provider track and slot must agree
	// in both directions. Split assignments may never share a slot.
	tracks := map[string]experimentPosition{}
	slots := map[experimentPosition]string{}
	assigned := map[string]bool{}
	for _, p := range d.Assignments {
		file, ok := files[p.Member]
		a := outcomes[file]
		if !ok || assigned[p.Member] || !captureID(p.Track) || p.Medium <= 0 || p.Position <= 0 ||
			a.Pass != 0 || a.Stage != stage || a.Selected == nil || a.Reason != "" ||
			a.Selected.Edition != d.Release.Key || a.Selected.Medium != p.Medium || a.Selected.Ordinal != p.Position {
			return false
		}
		pos := experimentPosition{p.Medium, p.Position}
		if prev, seen := tracks[p.Track]; seen && (d.Split || prev != pos) {
			return false
		}
		if prev, seen := slots[pos]; seen && prev != p.Track {
			return false
		}
		tracks[p.Track], slots[pos], assigned[p.Member] = pos, p.Track, true
	}
	seen := map[string]bool{}
	nextPass := false
	reason := ""
	for member, file := range files {
		a, ok := outcomes[file]
		if !ok || seen[file] || file == "" || !captureID(member) {
			return false
		}
		seen[file] = true
		if assigned[member] {
			continue
		}
		if d.Split {
			if a.Pass <= 0 {
				return false
			}
			nextPass = nextPass || a.Pass == 1
			continue
		}
		if a.Pass != 0 || a.Stage != 0 || a.Selected != nil || reason != "" && a.Reason != reason {
			return false
		}
		reason = a.Reason
		if !hasCandidates {
			if d.Outcome == "tie" || a.Reason != "no_candidates" {
				return false
			}
		} else if a.Reason != "review" && (d.Outcome != "infeasible" || a.Reason != "rejected") {
			return false
		}
	}
	return !d.Split || nextPass
}
