package service

import (
	"context"
	"encoding/json"
	"math"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

type matchingReviewSnapshotReader struct {
	snapshot *persistence.IncomingMatchReviewSnapshot
	captures []persistence.IncomingGroupingCapture
	provider persistence.ProviderMatchingSnapshot
}

func (reader matchingReviewSnapshotReader) GetReviewSnapshot(context.Context, uuid.UUID) (*persistence.IncomingMatchReviewSnapshot, error) {
	return reader.snapshot, nil
}

func (reader matchingReviewSnapshotReader) ReadMatchingReviewInputs(context.Context, uuid.UUID, string, []string, []string) ([]persistence.IncomingGroupingCapture, persistence.ProviderMatchingSnapshot, error) {
	return reader.captures, reader.provider, nil
}

func TestMatchingReviewProjectsReleaseAndAssignmentConfidenceSeparately(t *testing.T) {
	groupID, releaseID := uuid.New(), uuid.New()
	memberID, unscored := domain.MediaVariantID{1}, domain.MediaVariantID{2}
	trackA, trackB := uuid.New(), uuid.New()
	release := reviewProposalRelease{
		ProviderReleaseID: releaseID, ReleaseID: "release-key", Title: "Album", TracklistComplete: true,
		Positions: []MatchingReviewLayoutPosition{
			{TrackID: trackA, Medium: 1, Position: 1, DisplayedNumber: "A1", RecordingID: "recording-a", Title: "Track A"},
			{TrackID: trackB, Medium: 2, Position: 1, DisplayedNumber: "B1", RecordingID: "recording-b", Title: "Track B"},
		},
	}
	proposal, err := json.Marshal(map[string]any{
		"version": 1, "group_id": groupID, "selected_release": release, "releases": []reviewProposalRelease{release},
		"files": []any{map[string]any{"file_member_id": memberID}, map[string]any{"file_member_id": unscored}},
	})
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := json.Marshal(map[string]any{"review_proposal": json.RawMessage(proposal)})
	if err != nil {
		t.Fatal(err)
	}
	reader := matchingReviewSnapshotReader{
		snapshot: &persistence.IncomingMatchReviewSnapshot{
			Header:  &persistence.IncomingMatchEvaluationHeader{EvaluationRevision: "revision", EvaluationEvidence: evidence},
			Members: []domain.MediaVariantID{memberID, unscored},
		},
		captures: []persistence.IncomingGroupingCapture{{
			VariantID: &memberID, CaptureAnalysisID: new(uuid.New()), Ready: true, ProbeResult: json.RawMessage(matchingAudioProbe), Fingerprint: new("fp"),
			Tags: json.RawMessage(`{}`), AcoustIDScores: map[string]float64{"recording-a": 0, "recording-b": .875},
		}},
		provider: persistence.ProviderMatchingSnapshot{Releases: []catalogdb.MatchingRelease{{
			ID: releaseID, ProviderKey: "release-key", Name: "Album", Complete: true,
			Tracks: []catalogdb.MatchingReleaseTrack{
				{ID: trackB, Medium: 2, Position: 1, RecordingProviderKey: "recording-b", RecordingTitle: "Track B"},
				{ID: trackA, Medium: 1, Position: 1, RecordingProviderKey: "recording-a", RecordingTitle: "Track A"},
			},
		}}},
	}
	review := NewMatchingReviewService(reader)
	got, err := review.Get(t.Context(), groupID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Evaluated || !got.ProposalAvailable || string(got.Proposal) != string(proposal) || !slices.Equal(got.Members, reader.snapshot.Members) || len(got.Candidates) != 1 {
		t.Fatalf("unexpected review state: %+v", got)
	}
	candidate := got.Candidates[0]
	// Only B1 is assigned, so coverage is 2/3.
	const releaseScore = (8*.875 + 4*2.0/3) / 12
	if candidate.FileMemberID != memberID || candidate.ReleaseID != releaseID || math.Abs(candidate.ReleaseConfidence-releaseScore) > 1e-12 ||
		len(candidate.Positions) != 2 || len(candidate.Edges) != 2 {
		t.Fatalf("unexpected candidate: %+v", candidate)
	}
	for i, want := range release.Positions {
		pos := candidate.Positions[i]
		score := []float64{0, .875}[i]
		if pos.TrackID != want.TrackID || pos.Medium != want.Medium || pos.Position != want.Position || pos.DisplayedNumber != want.DisplayedNumber ||
			pos.AssignmentConfidence == nil || *pos.AssignmentConfidence != score {
			t.Fatalf("assignment for %s = %+v", want.DisplayedNumber, pos)
		}
		var edge struct {
			Version    int                    `json:"schema_version"`
			Medium     int                    `json:"medium"`
			Position   int                    `json:"position"`
			Release    matching.MatchingScore `json:"release_profile"`
			Assignment matching.MatchingScore `json:"assignment_profile"`
		}
		if err := json.Unmarshal(candidate.Edges[i], &edge); err != nil || edge.Version != 1 || edge.Medium != pos.Medium || edge.Position != pos.Position ||
			edge.Release.Profile != matching.ReleaseMatchingProfile || edge.Release.Confidence != candidate.ReleaseConfidence ||
			edge.Assignment.Profile != matching.RecordingReleaseMatchingProfile || edge.Assignment.Confidence != score || edge.Assignment.TotalWeight == 0 {
			t.Fatalf("edge for %s = %s, %v", want.DisplayedNumber, candidate.Edges[i], err)
		}
	}

	delete(reader.captures[0].AcoustIDScores, "recording-a")
	reader.provider.Releases[0].Tracks[0].ID = uuid.New() // Same B1 coordinates, different track.
	again, err := review.Get(t.Context(), groupID)
	if err != nil || len(again.Candidates) != 1 || len(again.Candidates[0].Positions) != 1 ||
		again.Candidates[0].Positions[0].TrackID != trackA || again.Candidates[0].Positions[0].AssignmentConfidence != nil {
		t.Fatalf("missing score or replaced track projected incorrectly: %+v, %v", again, err)
	}
}

func TestMatchingReviewRoundTripsAllGroupScopedWriterLayouts(t *testing.T) {
	member := domain.MediaVariantID{1}
	group := IncomingGroup{ID: uuid.New(), Revision: "group-r1", Members: domain.MediaMembers([]domain.MediaVariantID{member})}
	makeRelease := func(key, title string, tracks ...catalogdb.MatchingReleaseTrack) catalogdb.MatchingRelease {
		return catalogdb.MatchingRelease{ID: uuid.New(), ProviderKey: key, Name: title, Complete: true, Tracks: tracks}
	}
	releaseA := makeRelease("release-a", "Release A",
		catalogdb.MatchingReleaseTrack{ID: uuid.New(), Medium: 1, Position: 1, DisplayedNumber: "A1", RecordingProviderKey: "same-recording", RecordingTitle: "First"},
		catalogdb.MatchingReleaseTrack{ID: uuid.New(), Medium: 2, Position: 1, DisplayedNumber: "B1", RecordingProviderKey: "same-recording", RecordingTitle: "Second"},
	)
	releaseB := makeRelease("release-b", "Release B", catalogdb.MatchingReleaseTrack{ID: uuid.New(), Medium: 1, Position: 1, DisplayedNumber: "1", RecordingProviderKey: "recording-b", RecordingTitle: "Other"})
	outOfScope := makeRelease("release-c", "Other group", catalogdb.MatchingReleaseTrack{ID: uuid.New(), Medium: 1, Position: 1, RecordingProviderKey: "other"})
	provider := persistence.ProviderMatchingSnapshot{
		Source:   persistence.ProviderSource{ID: uuid.New(), ProviderID: uuid.New(), Namespace: "mb", Endpoint: "https://mb.example", ConfigurationIdentity: "config"},
		Releases: []catalogdb.MatchingRelease{releaseA, releaseB, outOfScope},
	}
	inputs := []MatchingInput{
		syntheticMatchingInput(member, "release-a", 1, 1, .8, .8),
		syntheticMatchingInput(member, "release-b", 1, 1, .8, .8),
	}
	snapshotInput := MatchingEvaluationSnapshot{Provider: provider, Grouping: IncomingGroupingSnapshot{Files: []IncomingFile{{
		VariantID: member, Locations: []IncomingLocation{{RootID: uuid.New(), RelativePath: "album/track.flac"}},
	}}}}
	result, decision, _, err := renderMatchingGroupResult(snapshotInput, "groups-r1", group,
		[]persistence.IncomingMatchMemberFence{{FileMemberID: member, WorkID: uuid.New()}}, inputs,
		[]string{"release-a", "release-b"}, map[string]*string{}, MatchingLayoutStage{PairThreshold: .7, Decision: MatchingLayoutSelection{Status: MatchingLayoutSelectionNone}})
	if err != nil {
		t.Fatal(err)
	}
	if decision != MatchingDecisionReview {
		t.Fatalf("decision = %q, want review without a selected release", decision)
	}
	var groupEvidence struct {
		Proposal json.RawMessage `json:"review_proposal"`
	}
	if err := json.Unmarshal(result.Groups[0].Evidence, &groupEvidence); err != nil {
		t.Fatal(err)
	}
	snapshot := &persistence.IncomingMatchReviewSnapshot{
		Header:  &persistence.IncomingMatchEvaluationHeader{EvaluationRevision: "writer-revision", EvaluationEvidence: result.Groups[0].Evidence},
		Members: []domain.MediaVariantID{member},
	}
	reader := matchingReviewSnapshotReader{
		snapshot: snapshot,
		captures: []persistence.IncomingGroupingCapture{{
			VariantID: &member, CaptureAnalysisID: new(uuid.New()), Ready: true, ProbeResult: json.RawMessage(matchingAudioProbe), Fingerprint: new("fp"),
			Tags: json.RawMessage(`{"TITLE":["First"]}`),
		}},
		provider: provider,
	}
	evidence := string(snapshot.Header.EvaluationEvidence)
	review := NewMatchingReviewService(reader)
	got, err := review.Get(t.Context(), group.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.ProposalAvailable || len(got.Releases) != 2 || len(got.Candidates) != 2 || got.Candidates[0].ReleaseID != releaseA.ID || got.Candidates[1].ReleaseID != releaseB.ID {
		t.Fatalf("review layouts = %+v, proposal=%s", got.Releases, groupEvidence.Proposal)
	}
	if got.Releases[0].ReleaseID != "release-a" || len(got.Releases[0].Positions) != 2 || got.Releases[0].Positions[0].DisplayedNumber != "A1" || got.Releases[0].Positions[1].DisplayedNumber != "B1" {
		t.Fatalf("release A layout was not fully projected: %+v", got.Releases[0])
	}
	if got.Releases[0].Positions[0].RecordingID != got.Releases[0].Positions[1].RecordingID || got.Releases[0].Positions[0].Medium == got.Releases[0].Positions[1].Medium {
		t.Fatalf("same recording at distinct media coordinates was not preserved: %+v", got.Releases[0].Positions)
	}
	for _, release := range got.Releases {
		if release.ReleaseID == "release-c" {
			t.Fatal("layout from another group's provider snapshot leaked into saved review")
		}
	}
	firstJSON, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	again, err := review.Get(t.Context(), group.ID)
	if err != nil {
		t.Fatal(err)
	}
	secondJSON, err := json.Marshal(again)
	if err != nil {
		t.Fatal(err)
	}
	if string(firstJSON) != string(secondJSON) {
		t.Fatalf("GET changed with identical inputs: %s != %s", firstJSON, secondJSON)
	}

	if positions := got.Candidates[0].Positions; len(positions) != 2 ||
		positions[0].TrackID != got.Releases[0].Positions[0].TrackID ||
		positions[1].TrackID != got.Releases[0].Positions[1].TrackID {
		t.Fatalf("expected both A1 and B1 to be eligible on release A: %+v", positions)
	}
	provider.Releases[0].Name = "Changed after evaluation"
	provider.Releases[0].Tracks[0].ID = uuid.New()
	updated, err := review.Get(t.Context(), group.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(updated.Releases) != 2 || updated.Releases[0].Title != provider.Releases[0].Name ||
		!slices.Equal(updated.Releases[0].Positions, got.Releases[0].Positions) {
		t.Fatalf("expected refreshed title and saved positions: %+v", updated.Releases)
	}
	if len(updated.Candidates) != 2 || updated.Candidates[0].ReleaseID != releaseA.ID ||
		len(updated.Candidates[0].Positions) != 1 || updated.Candidates[0].Positions[0].TrackID != got.Releases[0].Positions[1].TrackID ||
		len(updated.Candidates[0].Edges) != 1 || updated.Candidates[1].ReleaseID != releaseB.ID {
		t.Fatalf("expected only B1 to remain eligible on release A: %+v", updated.Candidates)
	}
	if string(snapshot.Header.EvaluationEvidence) != evidence {
		t.Fatal("GET modified saved evaluation evidence")
	}
}

func TestMatchingReviewRoundTripsSelectedReleaseAndAlternativeLayouts(t *testing.T) {
	member := domain.MediaVariantID{1}
	group := IncomingGroup{ID: uuid.New(), Revision: "group-r1", Members: domain.MediaMembers([]domain.MediaVariantID{member})}
	selectedID, alternativeID := uuid.New(), uuid.New()
	selectedTrack, edgeLessTrack := uuid.New(), uuid.New()
	provider := persistence.ProviderMatchingSnapshot{
		Source: persistence.ProviderSource{ID: uuid.New(), ProviderID: uuid.New(), Namespace: "mb", Endpoint: "https://mb.example", ConfigurationIdentity: "config"},
		Releases: []catalogdb.MatchingRelease{
			{ID: selectedID, ProviderKey: "selected", Name: "Selected", Complete: true, Tracks: []catalogdb.MatchingReleaseTrack{
				{ID: selectedTrack, Medium: 1, Position: 1, DisplayedNumber: "A1", RecordingProviderKey: "same-recording", RecordingTitle: "First"},
				{ID: edgeLessTrack, Medium: 2, Position: 1, DisplayedNumber: "B1", RecordingProviderKey: "same-recording", RecordingTitle: "Second"},
			}},
			{ID: alternativeID, ProviderKey: "alternative", Name: "Alternative", Complete: true, Tracks: []catalogdb.MatchingReleaseTrack{{ID: uuid.New(), Medium: 1, Position: 1, RecordingProviderKey: "other"}}},
		},
	}
	snapshotInput := MatchingEvaluationSnapshot{Provider: provider, Grouping: IncomingGroupingSnapshot{Files: []IncomingFile{{
		VariantID: member, Locations: []IncomingLocation{{RootID: uuid.New(), RelativePath: "album/track.flac"}},
	}}}}
	result, decision, _, err := renderMatchingGroupResult(snapshotInput, "groups-r1", group,
		[]persistence.IncomingMatchMemberFence{{FileMemberID: member, WorkID: uuid.New()}},
		[]MatchingInput{syntheticMatchingInput(member, "selected", 1, 1, .95, .9)},
		[]string{"alternative", "selected"}, map[string]*string{}, MatchingLayoutStage{PairThreshold: .7, Decision: MatchingLayoutSelection{Status: MatchingLayoutSelectionSelected, ReleaseID: "selected"}, Assignments: []MatchingLayoutAssignment{{FileMemberID: member, ProviderTrackID: selectedTrack}}})
	if err != nil {
		t.Fatal(err)
	}
	if decision != MatchingDecisionSelected {
		t.Fatalf("decision = %q, want selected", decision)
	}
	snapshot := &persistence.IncomingMatchReviewSnapshot{
		Header:  &persistence.IncomingMatchEvaluationHeader{EvaluationRevision: "writer-revision", EvaluationEvidence: result.Groups[0].Evidence},
		Members: []domain.MediaVariantID{member},
	}
	got, err := NewMatchingReviewService(matchingReviewSnapshotReader{snapshot: snapshot}).Get(t.Context(), group.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.ProposalAvailable || len(got.Releases) != 2 || got.Releases[0].ProviderReleaseID != alternativeID {
		t.Fatalf("selected/alternative layouts = %+v", got.Releases)
	}
	selected := got.Releases[1]
	if selected.ReleaseID != "selected" || len(selected.Positions) != 2 || selected.Positions[1].TrackID != edgeLessTrack || selected.Positions[0].RecordingID != selected.Positions[1].RecordingID {
		t.Fatalf("selected full layout did not retain edge-less multimedias: %+v", selected)
	}
}

func TestMatchingReviewMarksUnsupportedOrIncompleteProposalUnavailable(t *testing.T) {
	groupID, memberID := uuid.New(), domain.MediaVariantID{2}
	for _, test := range []struct {
		name     string
		proposal string
	}{
		{name: "unsupported version", proposal: `{"version":2,"group_id":"` + groupID.String() + `","files":[{"file_member_id":"` + memberID.String() + `","raw_tags":{},"diagnostics":[]}]}`},
		{name: "incomplete selected layout", proposal: `{"version":1,"group_id":"` + groupID.String() + `","selected_release":{"provider_release_id":"` + uuid.NewString() + `","release_id":"release","tracklist_complete":false,"positions":[]},"files":[{"file_member_id":"` + memberID.String() + `","raw_tags":{},"diagnostics":[]}]}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			encoded, err := json.Marshal(map[string]any{"review_proposal": json.RawMessage(test.proposal)})
			if err != nil {
				t.Fatal(err)
			}
			got, err := NewMatchingReviewService(matchingReviewSnapshotReader{snapshot: &persistence.IncomingMatchReviewSnapshot{
				Header: &persistence.IncomingMatchEvaluationHeader{EvaluationEvidence: encoded}, Members: []domain.MediaVariantID{memberID},
			}}).Get(context.Background(), groupID)
			if err != nil {
				t.Fatalf("review should remain readable: %v", err)
			}
			if !got.Evaluated || got.ProposalAvailable || len(got.Members) != 1 {
				t.Fatalf("invalid proposal was not safely marked unavailable: %+v", got)
			}
		})
	}
}

func TestMatchingReviewDistinguishesUnevaluatedAndEvaluatedEmpty(t *testing.T) {
	groupID := uuid.New()
	unevaluated, err := NewMatchingReviewService(matchingReviewSnapshotReader{}).Get(context.Background(), groupID)
	if err != nil {
		t.Fatal(err)
	}
	if unevaluated.Evaluated || len(unevaluated.Candidates) != 0 || len(unevaluated.Members) != 0 {
		t.Fatalf("unevaluated group response = %+v", unevaluated)
	}

	evaluatedEmpty, err := NewMatchingReviewService(matchingReviewSnapshotReader{snapshot: &persistence.IncomingMatchReviewSnapshot{
		Header:  &persistence.IncomingMatchEvaluationHeader{EvaluationRevision: "empty-revision", EvaluationEvidence: json.RawMessage(`{}`)},
		Members: []domain.MediaVariantID{},
	}}).Get(context.Background(), groupID)
	if err != nil {
		t.Fatal(err)
	}
	if !evaluatedEmpty.Evaluated || evaluatedEmpty.EvaluationRevision != "empty-revision" || evaluatedEmpty.ProposalAvailable || len(evaluatedEmpty.Candidates) != 0 || len(evaluatedEmpty.Members) != 0 {
		t.Fatalf("evaluated-empty group response = %+v", evaluatedEmpty)
	}
}

func TestMatchingReviewRejectsDuplicateLayoutCoordinatesButAllowsRepeatedRecording(t *testing.T) {
	groupID, memberID, firstTrack, secondTrack := uuid.New(), domain.MediaVariantID{2}, uuid.New(), uuid.New()
	proposal := func(secondMedium int) json.RawMessage {
		value := map[string]any{
			"version": 1, "group_id": groupID,
			"selected_release": map[string]any{"provider_release_id": uuid.New(), "release_id": "release", "tracklist_complete": true,
				"positions": []any{
					map[string]any{"track_id": firstTrack, "medium": 1, "position": 1, "recording_id": "same-recording"},
					map[string]any{"track_id": secondTrack, "medium": secondMedium, "position": 1, "recording_id": "same-recording"},
				}},
			"files": []any{map[string]any{"file_member_id": memberID, "raw_tags": map[string][]string{}, "diagnostics": []any{}}},
		}
		encoded, _ := json.Marshal(map[string]any{"review_proposal": value})
		return encoded
	}
	for _, test := range []struct {
		name         string
		secondMedium int
		available    bool
	}{{"same coordinates", 1, false}, {"different medium", 2, true}} {
		t.Run(test.name, func(t *testing.T) {
			got, err := NewMatchingReviewService(matchingReviewSnapshotReader{snapshot: &persistence.IncomingMatchReviewSnapshot{
				Header: &persistence.IncomingMatchEvaluationHeader{EvaluationEvidence: proposal(test.secondMedium)}, Members: []domain.MediaVariantID{memberID},
			}}).Get(context.Background(), groupID)
			if err != nil {
				t.Fatal(err)
			}
			if got.ProposalAvailable != test.available {
				t.Fatalf("proposal_available = %v, want %v", got.ProposalAvailable, test.available)
			}
		})
	}
}

func TestMatchingReviewProjectsOnlySavedUniqueAutomaticAssignment(t *testing.T) {
	groupID, otherGroupID := uuid.New(), uuid.New()
	releaseID, otherReleaseID := uuid.New(), uuid.New()
	memberA, memberB, unsavedMember := domain.MediaVariantID{1}, domain.MediaVariantID{2}, domain.MediaVariantID{3}
	trackA, trackB, unsavedTrack := uuid.New(), uuid.New(), uuid.New()
	proposal := func(t *testing.T, version int) json.RawMessage {
		t.Helper()
		encoded, err := json.Marshal(map[string]any{
			"version": version, "group_id": groupID,
			"selected_release": map[string]any{
				"provider_release_id": releaseID, "release_id": "release", "title": "Album", "tracklist_complete": true,
				"positions": []any{
					map[string]any{"track_id": trackA, "medium": 1, "position": 1, "displayed_number": "1", "recording_id": "recording-a", "title": "Track A"},
					map[string]any{"track_id": trackB, "medium": 1, "position": 2, "displayed_number": "2", "recording_id": "recording-b", "title": "Track B"},
				},
			},
			"files": []any{
				map[string]any{"file_member_id": memberA, "raw_tags": map[string][]string{}, "diagnostics": []any{}},
				map[string]any{"file_member_id": memberB, "raw_tags": map[string][]string{}, "diagnostics": []any{}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return encoded
	}
	uniqueDecision := func() MatchingEvaluationDecision {
		return MatchingEvaluationDecision{
			Version: matchingDecisionVersion, GroupID: groupID,
			Outcome:         MatchingDecisionOutcomeUnique,
			SelectedRelease: &MatchingDecisionSelectedRelease{ProviderReleaseID: releaseID, ProviderReleaseKey: "release"},
			Assignments: []MatchingDecisionAssignment{
				{FileMemberID: memberA, ProviderTrackID: trackA, Medium: 1, Position: 1},
				{FileMemberID: memberB, ProviderTrackID: trackB, Medium: 1, Position: 2},
			},
		}
	}
	review := func(t *testing.T, proposal json.RawMessage, decision MatchingEvaluationDecision) MatchingReview {
		t.Helper()
		evidence, err := json.Marshal(map[string]any{
			"review_proposal": json.RawMessage(proposal), "evaluation_decision": decision,
		})
		if err != nil {
			t.Fatal(err)
		}
		got, err := NewMatchingReviewService(matchingReviewSnapshotReader{snapshot: &persistence.IncomingMatchReviewSnapshot{
			Header:  &persistence.IncomingMatchEvaluationHeader{EvaluationRevision: "revision", EvaluationEvidence: evidence},
			Members: []domain.MediaVariantID{memberA, memberB},
		}}).Get(t.Context(), groupID)
		if err != nil {
			t.Fatalf("review should remain readable: %v", err)
		}
		return got
	}

	t.Run("validated unique decision", func(t *testing.T) {
		got := review(t, proposal(t, 1), uniqueDecision())
		if !got.ProposalAvailable || len(got.Releases) != 0 {
			t.Fatalf("saved review changed: %+v", got)
		}
		assignment := got.AutomaticAssignment
		if assignment == nil || assignment.ProviderReleaseID != releaseID || len(assignment.Assignments) != 2 {
			t.Fatalf("automatic assignment = %+v", assignment)
		}
		if assignment.Assignments[0] != (MatchingReviewTrackAssignment{FileMemberID: memberA, ProviderTrackID: trackA}) ||
			assignment.Assignments[1] != (MatchingReviewTrackAssignment{FileMemberID: memberB, ProviderTrackID: trackB}) {
			t.Fatalf("saved exact pairs were not projected in order: %+v", assignment.Assignments)
		}
	})

	for _, test := range []struct {
		name      string
		proposal  func(t *testing.T) json.RawMessage
		mutate    func(*MatchingEvaluationDecision)
		available bool
	}{
		{
			name: "non unique outcome",
			mutate: func(decision *MatchingEvaluationDecision) {
				decision.Outcome, decision.SelectedRelease, decision.Assignments = MatchingDecisionOutcomeTie, nil, nil
			},
			available: true,
		},
		{
			name:      "another group",
			mutate:    func(decision *MatchingEvaluationDecision) { decision.GroupID = otherGroupID },
			available: true,
		},
		{
			name: "another selected release",
			mutate: func(decision *MatchingEvaluationDecision) {
				decision.SelectedRelease.ProviderReleaseID = otherReleaseID
			},
			available: true,
		},
		{
			name:      "unsaved file member",
			mutate:    func(decision *MatchingEvaluationDecision) { decision.Assignments[0].FileMemberID = unsavedMember },
			available: true,
		},
		{
			name:      "unsaved provider track",
			mutate:    func(decision *MatchingEvaluationDecision) { decision.Assignments[0].ProviderTrackID = unsavedTrack },
			available: true,
		},
		{
			name:      "missing assignments",
			mutate:    func(decision *MatchingEvaluationDecision) { decision.Assignments = nil },
			available: true,
		},
		{
			name:      "unsupported decision version",
			mutate:    func(decision *MatchingEvaluationDecision) { decision.Version = matchingDecisionVersion + 1 },
			available: true,
		},
		{
			name:      "unsaved proposal layout",
			proposal:  func(t *testing.T) json.RawMessage { return proposal(t, 2) },
			mutate:    func(*MatchingEvaluationDecision) {},
			available: false,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			decision := uniqueDecision()
			test.mutate(&decision)
			saved := proposal(t, 1)
			if test.proposal != nil {
				saved = test.proposal(t)
			}
			got := review(t, saved, decision)
			if got.AutomaticAssignment != nil {
				t.Fatalf("out-of-scope automatic assignment was projected: %+v", got.AutomaticAssignment)
			}
			if got.ProposalAvailable != test.available {
				t.Fatalf("proposal_available = %v, want %v", got.ProposalAvailable, test.available)
			}
		})
	}
}
