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

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type row struct {
	Kind           string
	Members        []uuid.UUID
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
	PolicyMismatch     int `json:"policy_mismatch"`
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
	assignments map[uuid.UUID]service.MatchingDecisionAssignment
}

func main() {
	selfCheck := len(os.Args) == 2 && os.Args[1] == "--self-check"
	conflicts := len(os.Args) == 2 && os.Args[1] == "--apply-conflicts"
	albumFirst := len(os.Args) == 2 && os.Args[1] == "--album-first"
	compilations := len(os.Args) == 2 && os.Args[1] == "--compilations"
	recovery := len(os.Args) == 2 && os.Args[1] == "--recovery"
	full := len(os.Args) == 2 && os.Args[1] == "--recovery-full"
	live := full || len(os.Args) == 2 && os.Args[1] == "--recovery-live"
	if len(os.Args) != 1 && !albumFirst && !compilations && !recovery && !live && !conflicts && !selfCheck {
		fmt.Fprintln(os.Stderr, "usage: matching-replay [--self-check | --album-first | --apply-conflicts | --compilations | --recovery | --recovery-live | --recovery-full]")
		os.Exit(2)
	}
	dsn := os.Getenv("MATCHING_REPLAY_DSN")
	if dsn == "" {
		fmt.Fprintln(os.Stderr, "matching-replay: MATCHING_REPLAY_DSN is required")
		os.Exit(1)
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
	members := make(map[uuid.UUID]struct{}, len(r.Members))
	for _, id := range r.Members {
		members[id] = struct{}{}
	}
	_, hasNil := members[uuid.Nil]
	baseline, ok := decodeDecision(r.Evidence, members)
	if !ok || hasNil || len(members) != len(r.Members) || len(members) == 0 {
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
	if baseline.PolicyVersion != matching.MatchingPolicyVersion {
		t.PolicyMismatch++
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
	// UUIDs are arrays, so compare using their byte order.
	slices.SortFunc(expected, compareUUID)
	slices.SortFunc(replayMembers, compareUUID)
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

func compareUUID(a, b uuid.UUID) int {
	return bytes.Compare(a[:], b[:])
}

type replayStatus int

const (
	replayed replayStatus = iota
	notComparable
	replayFailed
)

func (r row) replay(baseline decision) (evidence json.RawMessage, members []uuid.UUID, status replayStatus) {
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

func decodeDecision(raw json.RawMessage, members map[uuid.UUID]struct{}) (decision, bool) {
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
		assignments:                make(map[uuid.UUID]service.MatchingDecisionAssignment, len(d.Assignments)),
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
	d, err := service.DecodeMatchingDecision(raw)
	if err == nil {
		return d, true
	}
	// Previous policy versions with a compatible decision format remain
	// comparable; keep all other strict evidence validation intact.
	var envelope struct {
		EvaluationDecision json.RawMessage `json:"evaluation_decision"`
	}
	if json.Unmarshal(raw, &envelope) != nil || len(envelope.EvaluationDecision) == 0 {
		return service.MatchingEvaluationDecision{}, false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(envelope.EvaluationDecision, &fields) != nil {
		return service.MatchingEvaluationDecision{}, false
	}
	var policy string
	if rawPolicy, ok := fields["policy_version"]; !ok || json.Unmarshal(rawPolicy, &policy) != nil || policy == "" {
		return service.MatchingEvaluationDecision{}, false
	}
	normalizedPolicy, err := json.Marshal(matching.MatchingPolicyVersion)
	if err != nil {
		return service.MatchingEvaluationDecision{}, false
	}
	fields["policy_version"] = normalizedPolicy
	normalizedDecision, err := json.Marshal(fields)
	if err != nil {
		return service.MatchingEvaluationDecision{}, false
	}
	normalizedEvidence, err := json.Marshal(struct {
		EvaluationDecision json.RawMessage `json:"evaluation_decision"`
	}{normalizedDecision})
	if err != nil {
		return service.MatchingEvaluationDecision{}, false
	}
	d, err = service.DecodeMatchingDecision(normalizedEvidence)
	if err != nil {
		return service.MatchingEvaluationDecision{}, false
	}
	d.PolicyVersion = policy
	return d, true
}

func (d decision) automatic(id uuid.UUID) bool {
	_, assigned := d.assignments[id]
	return assigned && !d.reviewOnly && d.Outcome == service.MatchingDecisionOutcomeUnique
}

func (d decision) ambiguous() bool {
	return d.Outcome == service.MatchingDecisionOutcomeTie
}

func (t *totals) compareFile(id uuid.UUID, before, after decision) {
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
