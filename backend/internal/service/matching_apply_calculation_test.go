package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

func TestMatchingApplyRecoverySelectsStableIDWithoutRunHistory(t *testing.T) {
	t.Parallel()
	input := persistence.CurrentArtistCalculationInput{
		GroupID: uuid.New(), PairThreshold: .7,
		ScoringCaptures: []persistence.IncomingGroupingCapture{matchingLayoutIncomingCapture(domain.MediaVariantID{1}, uuid.New(), 1)},
		Witness:         persistence.CurrentArtistInputV1{ReleaseIDs: []string{"a", "b"}},
		Projection: persistence.ProviderMatchingSnapshot{Releases: []catalogdb.MatchingRelease{
			matchingLayoutIncomingRelease("a", 1, "{}"), matchingLayoutIncomingRelease("b", 1, "{}"),
		}},
	}
	addDirectRecordings(&input.Projection)
	header := persistence.IncomingMatchEvaluationHeader{ResultKind: persistence.MatchingArtistCurrentResultKind, CurrentArtistInput: &input.Witness}
	// Stage provenance does not authorize another attempt at the same layout.
	fallback := persistence.IncomingMatchEvaluationHeader{ResultKind: persistence.MatchingFallbackCurrentResultKind,
		CurrentFallbackInput: &persistence.CurrentFallbackInputV1{ScoredStages: []persistence.CurrentFallbackScoredStageV1{
			{StageIndex: 2, RankedReleaseIDs: []string{"b"}}, {StageIndex: 3, RankedReleaseIDs: []string{"a"}},
		}},
	}
	key, err := MatchingApplyKey(t.Context(), input, header)
	if err != nil || key == "" {
		t.Fatal("missing Artist projection", err)
	}
	same, err := MatchingApplyKey(t.Context(), input, fallback)
	if err != nil || same != key {
		t.Fatalf("the same graph acquired two score keys: %v", err)
	}
	reservations := 0
	reserve := func(k string) error {
		if k == "" {
			t.Fatal("reserved an empty projection")
		}
		reservations++
		return nil
	}
	scored, err := calculateArtist(t.Context(), input, 0, reserve)
	if err != nil || reservations != 1 || scored.Scored == nil || scored.Scored.Key != key || scored.Scored.Outcome != "unique" {
		t.Fatal("expected a single reserved selection")
	}
	rebuilt, actual, err := RebuildArtistEvidence(t.Context(), input, 0, *scored.Scored)
	if err != nil || actual != key || !bytes.Equal(rebuilt.Evidence, scored.Evidence) {
		t.Fatal("restored selection differs from the scorer")
	}
	loser := &input.Projection.Releases[1].Tracks[0]
	prior := loser.ID
	loser.ID = uuid.New()
	if different, err := MatchingApplyKey(t.Context(), input, fallback); err != nil || different == key {
		t.Fatalf("changed losing position binding escaped the projection: %v", err)
	}
	if stale, changed, err := RebuildArtistEvidence(t.Context(), input, 0, *scored.Scored); err != nil || changed == "" || changed == key || len(stale.Evidence) != 0 {
		t.Fatal("restored a selection after a losing binding changed")
	}
	loser.ID = prior
	for _, recovery := range []bool{false, true} {
		header.CurrentArtistInput.Recovery = recovery
		raw, err := ReevaluateCurrentMatching(t.Context(), input, header)
		if err != nil {
			t.Fatal(err)
		}
		decision, err := DecodeMatchingDecision(raw)
		if err != nil || decision.Outcome != MatchingDecisionOutcomeUnique || decision.SelectedRelease == nil ||
			decision.SelectedRelease.ProviderReleaseKey != "a" || len(decision.Assignments) != 1 ||
			decision.Assignments[0].ProviderTrackID != input.Projection.Releases[0].Tracks[0].ID {
			t.Fatalf("recovery=%t: decision=%+v, err=%v", recovery, decision, err)
		}
	}

	negative := input
	negative.PairThreshold = 1
	negative.ScoringCaptures = []persistence.IncomingGroupingCapture{input.ScoringCaptures[0]}
	negative.ScoringCaptures[0].Tags = json.RawMessage(`{"TITLE":["unrelated"],"ALBUM":["different"]}`)
	rejected, err := calculateArtist(t.Context(), negative, 0, reserve)
	if err != nil || reservations != 2 || rejected.Scored == nil || rejected.Scored.Outcome != "infeasible" ||
		rejected.Scored.ReleaseID != nil || len(rejected.Scored.Assignments) != 0 {
		t.Fatal("a completed negative score must be reusable")
	}
	restored, actual, err := RebuildArtistEvidence(t.Context(), negative, 0, *rejected.Scored)
	if err != nil || actual != rejected.Scored.Key || !bytes.Equal(restored.Evidence, rejected.Evidence) {
		t.Fatal("negative decision was not preserved")
	}
	conflict := input
	duplicate := input.ScoringCaptures[0]
	duplicate.WorkID, duplicate.LocationID, duplicate.Fingerprint = uuid.New(), uuid.New(), new("another")
	duplicate.RelativePath = "copy/another.flac"
	conflict.ScoringCaptures = []persistence.IncomingGroupingCapture{input.ScoringCaptures[0], duplicate}
	indeterminate, err := calculateArtist(t.Context(), conflict, 0, reserve)
	if err != nil || indeterminate.Scored != nil || reservations != 2 {
		t.Fatal("fingerprint conflict obtained a score")
	}
	if stale, current, err := RebuildArtistEvidence(t.Context(), conflict, 0, *scored.Scored); err != nil || current != "" || len(stale.Evidence) != 0 {
		t.Fatal("indeterminate projection treated as a comparable key")
	}
	incomplete := input
	incomplete.Projection.ProjectionEntities = nil
	if result, err := calculateArtist(t.Context(), incomplete, 0, reserve); err == nil || result.Scored != nil || reservations != 2 {
		t.Fatal("missing cards reached reservation")
	}
	if result, err := calculateArtist(t.Context(), input, 0, func(string) error {
		return persistence.ErrAutomaticScoreBlocked
	}); !errors.Is(err, persistence.ErrAutomaticScoreBlocked) || result.Scored != nil || len(result.Evidence) != 0 {
		t.Fatal("failed reservation became a negative result")
	}
}

func TestArtistAcousticCompetitionAndPublication(t *testing.T) {
	file := domain.MediaVariantID{1}
	capture := matchingLayoutIncomingCapture(file, uuid.New(), 1)
	capture.MediaVariantID = &file
	early, late := matchingLayoutIncomingRelease("a", 1, "{}"), matchingLayoutIncomingRelease("b", 1, "{}")
	first, second := uuid.NewString(), uuid.NewString()
	// A tag pointing at the weaker recording must not override its zero acoustic score.
	capture.Tags = append(capture.Tags[:len(capture.Tags)-1], `,"MUSICBRAINZ_TRACKID":["`+first+`"]}`...)
	early.Tracks[0].RecordingProviderKey = first
	late.Tracks[0].RecordingProviderKey = second
	capture.AcoustIDScores = map[string]float64{first: 0, second: .8, uuid.NewString(): 1}
	input := persistence.CurrentArtistCalculationInput{
		GroupID: uuid.New(), PairThreshold: .7, ScoringCaptures: []persistence.IncomingGroupingCapture{capture},
		Witness:    persistence.CurrentArtistInputV1{ReleaseIDs: []string{"a", "b"}},
		Projection: persistence.ProviderMatchingSnapshot{Releases: []catalogdb.MatchingRelease{early, late}},
	}
	addDirectRecordings(&input.Projection)
	check := func(want uuid.UUID) {
		t.Helper()
		result, err := CalculateCurrentArtistResult(t.Context(), input)
		if err != nil {
			t.Fatal(err)
		}
		decision, err := DecodeMatchingDecision(result.Evidence)
		if err != nil || len(decision.Assignments) != 1 || decision.Assignments[0].ProviderTrackID != want {
			t.Fatalf("artist winner = %+v, %v", decision, err)
		}
	}
	check(late.Tracks[0].ID)
	pairs, err := BuildLayoutMatchingInputs(context.Background(), input.ScoringCaptures, input.Projection, matching.TrialThreshold)
	if err != nil || len(pairs) != 2 {
		t.Fatalf("review pairs = %d, %v", len(pairs), err)
	}
	for i, release := range input.Projection.Releases {
		score, err := ScorePublicationMatchingCapture(capture, persistence.PublicationProviderTagContext{Release: release, Position: release.Tracks[0]})
		if err != nil || score == nil || *score != []float64{.5, .9}[i] || *score != pairs[i].AssignmentScore.Confidence {
			t.Fatalf("publication score for %s = %v, review = %v, %v", release.ProviderKey, score, pairs[i].AssignmentScore.Confidence, err)
		}
	}
	review := MatchingReview{ProposalAvailable: true, Members: []domain.MediaVariantID{file}}
	for _, release := range input.Projection.Releases {
		review.Releases = append(review.Releases, MatchingReviewRelease{ReleaseID: release.ProviderKey, ProviderReleaseID: release.ID, Positions: []MatchingReviewLayoutPosition{{TrackID: release.Tracks[0].ID}}})
	}
	for _, tc := range []struct {
		threshold     float64
		first, second int
	}{{.5, 1, 1}, {.7, 0, 1}, {.95, 0, 0}} {
		review.pairThreshold = &tc.threshold
		_, err := scoreMatchingReview(t.Context(), review, input.ScoringCaptures, input.Projection)
		if err != nil || len(review.Releases[0].SuggestedAssignments) != tc.first || len(review.Releases[1].SuggestedAssignments) != tc.second {
			t.Fatalf("preview at %g: %+v, %v", tc.threshold, review.Releases, err)
		}
	}
	delete(capture.AcoustIDScores, first)
	check(early.Tracks[0].ID)
}

func TestLocalMatchingUsesOnlyExternalRecordingMBID(t *testing.T) {
	file := domain.MediaVariantID{1}
	capture := matchingLayoutIncomingCapture(file, uuid.New(), 1)
	capture.MediaVariantID = &file
	release := matchingLayoutIncomingRelease("local", 1, "{}")
	track := &release.Tracks[0]
	key := uuid.NewString()
	track.RecordingProviderKey = key
	track.Local = &catalogdb.LocalTrackFacts{Title: "Track 1"}
	capture.AcoustIDScores = map[string]float64{key: 0}
	for _, tc := range []struct {
		external bool
		want     float64
	}{{false, 1}, {true, .6}} {
		track.Local.MusicBrainz = tc.external
		score, err := ScorePublicationMatchingCapture(capture, persistence.PublicationProviderTagContext{Release: release, Position: *track})
		if err != nil || score == nil || *score != tc.want {
			t.Fatalf("Local external=%t score=%v, %v", tc.external, score, err)
		}
	}
}
