package persistence

import (
	"testing"
	"time"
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
