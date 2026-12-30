package persistence

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
)

func TestMatchingRecordingWaitState(t *testing.T) {
	t.Parallel()
	deadline := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	before, after := deadline.Add(-time.Second), deadline.Add(time.Second)
	for _, tt := range []struct {
		name        string
		now         time.Time
		lastSettle  *time.Time
		pending     bool
		failed      bool
		wantExpired bool
	}{
		{name: "before deadline", now: before, pending: true},
		{name: "at deadline with a missing card", now: deadline, pending: true, wantExpired: true},
		{name: "at deadline with timely cards", now: deadline, lastSettle: &before},
		{name: "delayed wake for timely cards", now: after, lastSettle: &before},
		{name: "late child settled before wake", now: after, lastSettle: &after, wantExpired: true},
		{name: "failed child permits terminal settlement", now: before, pending: true, failed: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := matchingRecordingWaitState(tt.pending, tt.failed, deadline, tt.now, tt.lastSettle)
			want := MatchingRecordingHydrationWait{Pending: tt.pending, Failed: tt.failed, Expired: tt.wantExpired}
			if got != want {
				t.Fatalf("readiness = %+v, want %+v", got, want)
			}
		})
	}
}

func TestArtistRecordingDeadlineSurvivesBrowseAndHandoff(t *testing.T) {
	t.Parallel()
	admitted := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	want := admitted.Add(30 * time.Minute)
	claim := MatchingDeliveryClaim{RiverAttempt: 2}
	claim.RecordingDeadline = claim.artistRecordingDeadline(admitted)
	deadline := claim.artistRecordingDeadline(admitted.Add(20 * time.Minute))
	output, err := json.Marshal(MatchingRecordingHydrationWaitManifest{RecordingHydrationDeadline: &deadline})
	if err != nil {
		t.Fatal(err)
	}
	phase := currentArtistDeliveryPhase{Name: MatchingAcquisitionArtistRecordingHydration, Output: output}
	wait, err := phase.calculationWait()
	if err != nil {
		t.Fatal(err)
	}
	runID := uuid.New()
	selection := currentArtistSelection{ReleaseIDs: []string{"release"}}
	now := want.Add(-time.Second)
	drift := deliverydiagnostic.InputChange(t.Context(), ErrCurrentArtistCalculationInputsChanged, "artist_target", true, true, true)
	for used := 0; used <= currentArtistMaxInputDisplacements; used++ {
		for range 4 {
			next := reconsiderCurrentArtistDelivery(runID, selection, wait, now, artistPreScore, ErrMatchingRecordingCardsUnavailable)
			wake, ok := next.job.(MatchingEvaluationWakeArgs)
			if next.state != "waiting_provider" || !ok || wake.OperationID != runID || next.opts == nil ||
				next.opts.Queue != MatchingLocalQueue || !next.opts.ScheduledAt.Equal(now) ||
				next.phase == nil || next.phase.InputDisplacements != used || next.phase.Deadline == nil || !next.phase.Deadline.Equal(want) ||
				len(next.selection.ReleaseIDs) != 1 || next.selection.ReleaseIDs[0] != selection.ReleaseIDs[0] {
				t.Fatalf("pre-score handoff after %d displacements: %+v", used, next)
			}
			wait = *next.phase
		}
		if used == currentArtistMaxInputDisplacements {
			break
		}
		next := reconsiderCurrentArtistDelivery(runID, selection, wait, now, artistPostScore, drift)
		if next.phase == nil || next.phase.InputDisplacements != used+1 || next.phase.Deadline == nil || !next.phase.Deadline.Equal(want) ||
			next.opts == nil || !next.opts.ScheduledAt.Equal(now) {
			t.Fatalf("post-score drift after %d displacements: %+v", used, next)
		}
		wait = *next.phase
	}
	for _, tc := range []struct {
		cause  error
		reason string
	}{
		{ErrMatchingCanonicalGraphUnavailable, "dependency_pending"},
		{ErrCurrentArtistCalculationInputsChanged, "reason_unknown"},
		{drift, "inputs_changed"},
	} {
		result := reconsiderCurrentArtistDelivery(runID, selection, wait, now, artistPostScore, tc.cause)
		if result.state != "failed" || result.facts.Reason != tc.reason {
			t.Fatalf("exhausted displacement: %+v, want %s", result, tc.reason)
		}
	}
	next := reconsiderCurrentArtistDelivery(runID, selection, wait, now, artistDispatch, ErrMatchingRecordingCardsUnavailable)
	if next.opts == nil || !next.opts.ScheduledAt.Equal(want) || next.phase != nil {
		t.Fatalf("handoff wake = %+v, want %v", next.opts, want)
	}
	for _, origin := range []artistReconsideration{artistDispatch, artistPreScore, artistPostScore} {
		next := reconsiderCurrentArtistDelivery(runID, selection, wait, want, origin, drift)
		if next.state != "failed" || next.facts.Reason != "retry_window_expired" || next.job != nil {
			t.Fatalf("origin %d at deadline: %+v", origin, next)
		}
	}
}
