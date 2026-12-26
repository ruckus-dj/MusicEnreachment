// matching-replay audits persisted matching decisions using detached inputs.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"

	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type row struct {
	Kind           string
	Members        []domain.MediaVariantID
	Evidence       json.RawMessage
	databaseArtist *persistence.CurrentArtistCalculationInput
	historical     bool
}

type totals struct {
	Rows               int `json:"rows"`
	InvalidRows        int `json:"invalid_rows"`
	DatabaseErrors     int `json:"database_errors"`
	BaselineFiles      int `json:"baseline_files"`
	BaselineAutomatic  int `json:"baseline_automatic"`
	BaselineReview     int `json:"baseline_review"`
	BaselineAmbiguous  int `json:"baseline_ambiguous"`
	FallbackRows       int `json:"fallback_rows"`
	ProviderFencedRows int `json:"provider_fenced_rows"`
	NotComparable      int `json:"not_comparable"`
	ReplayErrors       int `json:"replay_errors"`
	ComparedRows       int `json:"compared_rows"`
	HistoricalRows     int `json:"historical_rows"`
	ComparedFiles      int `json:"compared_files"`
	EditionChanged     int `json:"edition_changed"`
	MediumChanged      int `json:"medium_changed"`
	PositionChanged    int `json:"position_changed"`
	AssignmentGained   int `json:"assignment_gained"`
	AssignmentLost     int `json:"assignment_lost"`
	AmbiguityGained    int `json:"ambiguity_gained"`
	AmbiguityLost      int `json:"ambiguity_lost"`
	AutomaticToReview  int `json:"automatic_to_review"`
	ReviewToAutomatic  int `json:"review_to_automatic"`
	AutomaticAtRisk    int `json:"automatic_at_risk"`
}

type decision struct {
	service.MatchingEvaluationDecision
	reviewOnly  bool
	assignments map[domain.MediaVariantID]service.MatchingDecisionAssignment
}

func main() {
	if len(os.Args) == 2 {
		switch os.Args[1] {
		case "--seal-a":
			os.Exit(runSeal(os.Stdin, os.Stdout))
		case "--freeze":
			os.Exit(runFreeze(os.Stdin, os.Stdout))
		case "--compare":
			os.Exit(runComparison(os.Stdin, os.Stdout))
		case "--compare-local":
			os.Exit(compareBatch(os.Stdin, os.Stdout, true))
		case "--experiment":
			os.Exit(runExperiment(os.Stdin, os.Stdout))
		}
	}
	capture := len(os.Args) == 2 && os.Args[1] == "--capture-a"
	selfCheck := len(os.Args) == 2 && os.Args[1] == "--self-check"
	conflicts := len(os.Args) == 2 && os.Args[1] == "--apply-conflicts"
	albumFirst := len(os.Args) == 2 && os.Args[1] == "--album-first"
	compilations := len(os.Args) == 2 && os.Args[1] == "--compilations"
	recovery := len(os.Args) == 2 && os.Args[1] == "--recovery"
	full := len(os.Args) == 2 && os.Args[1] == "--recovery-full"
	live := full || len(os.Args) == 2 && os.Args[1] == "--recovery-live"
	if len(os.Args) != 1 && !capture && !albumFirst && !compilations && !recovery && !live && !conflicts && !selfCheck {
		fmt.Fprintln(os.Stderr, "usage: matching-replay [--capture-a | --seal-a | --freeze | --compare | --compare-local | --experiment | --self-check | --album-first | --apply-conflicts | --compilations | --recovery | --recovery-live | --recovery-full]")
		os.Exit(2)
	}
	dsn := os.Getenv("MATCHING_REPLAY_DSN")
	if dsn == "" {
		fmt.Fprintln(os.Stderr, "matching-replay: MATCHING_REPLAY_DSN is required")
		os.Exit(1)
	}
	if capture {
		os.Exit(runCapture(dsn, os.Stdin, os.Stdout))
	}
	if selfCheck {
		os.Exit(runSelfCheck(dsn, os.Stdout))
	}
	if conflicts {
		os.Exit(runApplyConflicts(dsn, os.Stdout))
	}
	if albumFirst {
		os.Exit(runAlbumFirst(dsn, os.Stdout))
	}
	if compilations {
		os.Exit(runCompilations(dsn, os.Stdout))
	}
	if recovery || live {
		os.Exit(runRecovery(dsn, os.Stdout, live, full))
	}
	os.Exit(runDatabase(dsn, os.Stdout))
}

func (t totals) write(output io.Writer) int {
	if json.NewEncoder(output).Encode(t) != nil || t.DatabaseErrors != 0 {
		return 1
	}
	return 0
}

func (t *totals) addRow(r row) {
	members := make(map[domain.MediaVariantID]struct{}, len(r.Members))
	for _, id := range r.Members {
		members[id] = struct{}{}
	}

	baseline, ok := decodeDecision(r.Evidence, members)
	if !ok || len(members) != len(r.Members) || len(members) == 0 {
		t.InvalidRows++
		return
	}
	switch r.Kind {
	case persistence.MatchingArtistCurrentResultKind:
	case persistence.MatchingFallbackCurrentResultKind:
		t.FallbackRows++
	case persistence.MatchingProviderFencedResultKind:
		t.ProviderFencedRows++
	default:
		t.InvalidRows++
		return
	}
	for _, id := range r.Members {
		t.BaselineFiles++
		if baseline.automatic(id) {
			t.BaselineAutomatic++
		} else {
			t.BaselineReview++
		}
		if baseline.ambiguous() {
			t.BaselineAmbiguous++
		}
	}
	if r.Kind != persistence.MatchingArtistCurrentResultKind {
		return
	}
	if r.databaseArtist == nil {
		t.NotComparable++
		return
	}
	evidence, replayMembers, status := r.replay(baseline)
	switch status {
	case notComparable:
		t.NotComparable++
		return
	case replayFailed:
		t.ReplayErrors++
		return
	}
	expected := r.Members
	slices.SortFunc(expected, compareMediaID)
	slices.SortFunc(replayMembers, compareMediaID)
	if !slices.Equal(expected, replayMembers) {
		t.NotComparable++
		return
	}
	replayed, ok := decodeDecision(evidence, members)
	if !ok {
		t.ReplayErrors++
		return
	}
	// Authority restrictions are outside pure scoring and are held fixed.
	replayed.reviewOnly = baseline.reviewOnly
	t.ComparedRows++
	if r.historical {
		t.HistoricalRows++
	}
	for _, id := range expected {
		t.compareFile(id, baseline, replayed)
	}
}

func compareMediaID(a, b domain.MediaVariantID) int {
	return bytes.Compare(a[:], b[:])
}

type replayStatus int

const (
	replayed replayStatus = iota
	notComparable
	replayFailed
)

func (r row) replay(baseline decision) (evidence json.RawMessage, members []domain.MediaVariantID, status replayStatus) {
	// Don't let an unexpected panic from a malformed detached graph dump data.
	defer func() {
		if recover() != nil {
			evidence, members, status = nil, nil, replayFailed
		}
	}()
	if r.databaseArtist == nil || r.databaseArtist.GroupID != baseline.GroupID {
		return nil, nil, notComparable
	}
	result, err := service.CalculateCurrentArtistResult(context.Background(), *r.databaseArtist)
	if err != nil {
		return nil, nil, replayFailed
	}
	return result.Evidence, result.MemberIDs, replayed
}

func decodeDecision(raw json.RawMessage, members map[domain.MediaVariantID]struct{}) (decision, bool) {
	d, ok := decodeMatchingDecision(raw)
	if !ok {
		return decision{}, false
	}
	var envelope struct {
		ManualAuthority json.RawMessage `json:"manual_authority"`
		RefreshReview   json.RawMessage `json:"provider_refresh_review"`
	}
	if json.Unmarshal(raw, &envelope) != nil {
		return decision{}, false
	}
	result := decision{
		MatchingEvaluationDecision: d,
		reviewOnly:                 len(envelope.ManualAuthority) != 0 || len(envelope.RefreshReview) != 0,
		assignments:                make(map[domain.MediaVariantID]service.MatchingDecisionAssignment, len(d.Assignments)),
	}
	for _, assignment := range d.Assignments {
		if _, ok := members[assignment.FileMemberID]; !ok || d.SelectedRelease == nil {
			return decision{}, false
		}
		result.assignments[assignment.FileMemberID] = assignment
	}
	return result, true
}

func decodeMatchingDecision(raw json.RawMessage) (service.MatchingEvaluationDecision, bool) {
	// Historical A is an observation, never an apply authorization. Validate
	// the archived shape here and keep the live decoder strict.
	var envelope struct {
		Decision json.RawMessage `json:"evaluation_decision"`
	}
	if json.Unmarshal(raw, &envelope) != nil {
		return service.MatchingEvaluationDecision{}, false
	}
	var saved struct {
		service.MatchingEvaluationDecision
		Split bool `json:"split_leftovers"`
	}
	decoder := json.NewDecoder(bytes.NewReader(envelope.Decision))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&saved) == nil && saved.Version == 1 {
		if saved.Split && saved.Outcome != service.MatchingDecisionOutcomeUnique {
			return service.MatchingEvaluationDecision{}, false
		}
		saved.Version = persistence.MatchingDecisionVersion
		normalized, err := json.Marshal(map[string]any{"evaluation_decision": saved.MatchingEvaluationDecision})
		if err != nil {
			return service.MatchingEvaluationDecision{}, false
		}
		d, err := service.DecodeMatchingDecision(normalized)
		d.Version = 1
		return d, err == nil
	}
	d, err := service.DecodeMatchingDecision(raw)
	return d, err == nil
}

func (d decision) automatic(id domain.MediaVariantID) bool {
	_, assigned := d.assignments[id]
	return assigned && !d.reviewOnly && d.Outcome == service.MatchingDecisionOutcomeUnique
}

func (d decision) ambiguous() bool {
	return d.Outcome == service.MatchingDecisionOutcomeTie
}

func (t *totals) compareFile(id domain.MediaVariantID, before, after decision) {
	t.ComparedFiles++
	oldSlot, wasAssigned := before.assignments[id]
	newSlot, isAssigned := after.assignments[id]
	var assignmentChanged bool
	switch {
	case wasAssigned && isAssigned:
		editionChanged := before.SelectedRelease.ProviderReleaseKey != after.SelectedRelease.ProviderReleaseKey
		mediumChanged := oldSlot.Medium != newSlot.Medium
		positionChanged := oldSlot.Position != newSlot.Position
		if editionChanged {
			t.EditionChanged++
		}
		if mediumChanged {
			t.MediumChanged++
		}
		if positionChanged {
			t.PositionChanged++
		}
		assignmentChanged = editionChanged || mediumChanged || positionChanged
	case wasAssigned:
		t.AssignmentLost++
	case isAssigned:
		t.AssignmentGained++
	}
	if before.ambiguous() && !after.ambiguous() {
		t.AmbiguityLost++
	}
	if !before.ambiguous() && after.ambiguous() {
		t.AmbiguityGained++
	}
	wasAutomatic, isAutomatic := before.automatic(id), after.automatic(id)
	if wasAutomatic && !isAutomatic {
		t.AutomaticToReview++
	}
	if !wasAutomatic && isAutomatic {
		t.ReviewToAutomatic++
	}
	if wasAutomatic && (!isAutomatic || assignmentChanged) {
		t.AutomaticAtRisk++
	}
}
