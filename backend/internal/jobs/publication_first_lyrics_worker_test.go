package jobs

import (
	"context"
	"errors"
	"testing"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type firstLyricsWorkerFixture struct {
	err, exhaustErr error
	exhaustions     int
}

func (f *firstLyricsWorkerFixture) PrepareAutomaticAlbumFirstLyrics(context.Context, persistence.AutomaticAlbumFirstLyricsArgs, persistence.AutomaticAlbumJobExecution) error {
	return f.err
}

func (f *firstLyricsWorkerFixture) ExhaustAutomaticAlbumFirstLyrics(context.Context, persistence.AutomaticAlbumFirstLyricsArgs, persistence.AutomaticAlbumJobExecution) error {
	f.exhaustions++
	return f.exhaustErr
}

func TestFirstLyricsWorkerKeepsUnresolvedDemandLive(t *testing.T) {
	t.Parallel()
	outage := errors.New("provider outage")
	for _, scenario := range []struct {
		name            string
		err             error
		attempt         int
		wantSnooze      bool
		exhaustErr      error
		wantExhaustions int
	}{
		{name: "outage uses ordinary retries", err: outage, attempt: 1},
		{name: "exhaustion emits a durable terminal event", err: outage, attempt: 2, wantExhaustions: 1},
		{name: "failed terminal write does not consume delivery", err: outage, attempt: 2, wantExhaustions: 1, exhaustErr: outage, wantSnooze: true},
		{name: "competing active attempt", err: service.ErrAutomaticAlbumCurrentPositionBusy, attempt: 1, wantSnooze: true},
		{name: "temporarily unavailable source", err: service.ErrAutomaticAlbumCurrentSourcePending, attempt: 1, wantSnooze: true},
		{name: "dispatcher changed delivery during read", err: persistence.ErrPublicationAlbumDeliveryStale, attempt: 2, wantSnooze: true},
		{name: "fact committed", attempt: 1},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			fixture := &firstLyricsWorkerFixture{err: scenario.err, exhaustErr: scenario.exhaustErr}
			worker := NewAutomaticAlbumFirstLyricsWorker(fixture)
			err := worker.Work(t.Context(), &river.Job[persistence.AutomaticAlbumFirstLyricsArgs]{
				JobRow: &rivertype.JobRow{Attempt: scenario.attempt, MaxAttempts: 2},
			})
			if fixture.exhaustions != scenario.wantExhaustions {
				t.Fatalf("exhaustions = %d, want %d", fixture.exhaustions, scenario.wantExhaustions)
			}
			var snooze *river.JobSnoozeError
			switch {
			case scenario.wantSnooze:
				if !errors.As(err, &snooze) {
					t.Fatalf("want deferred pending work, got %v", err)
				}
			default:
				if !errors.Is(err, scenario.err) {
					t.Fatalf("want unchanged result %v, got %v", scenario.err, err)
				}
			}
		})
	}
}
