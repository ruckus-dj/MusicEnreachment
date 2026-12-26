package persistence

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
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
	next := reconsiderCurrentArtistDelivery(uuid.Nil, currentArtistSelection{}, wait, want.Add(-time.Second), false)
	if next.opts == nil || !next.opts.ScheduledAt.Equal(want) {
		t.Fatalf("handoff wake = %+v, want %v", next.opts, want)
	}
	if next := reconsiderCurrentArtistDelivery(uuid.Nil, currentArtistSelection{}, wait, want, true); next.state != "failed" {
		t.Fatalf("displaced calculation at deadline = %s, want failed", next.state)
	}
}
