package jobs

import (
	"context"
	"errors"
	"testing"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type firstCoverWorkerFixture struct {
	err      error
	finished []bool
}

func (f *firstCoverWorkerFixture) PrepareAutomaticAlbumFirstCover(context.Context, persistence.AutomaticAlbumFirstCoverArgs) error {
	return f.err
}

func (f *firstCoverWorkerFixture) FinishAutomaticAlbumFirstCover(_ context.Context, _ persistence.AutomaticAlbumFirstCoverArgs, _ persistence.AutomaticAlbumJobExecution, exhausted bool, _ persistence.RiverInserter) error {
	f.finished = append(f.finished, exhausted)
	return nil
}

func TestAutomaticFirstCoverWorkerHasFiniteFailure(t *testing.T) {
	t.Parallel()
	outage := errors.New("temporary cover provider outage")
	for _, scenario := range []struct {
		name       string
		err        error
		attempt    int
		wantFinish bool
		wantCancel bool
	}{
		{name: "transient retries", err: outage, attempt: 1},
		{name: "last attempt wakes dispatcher with exhausted budget", err: outage, attempt: 2, wantFinish: true},
		{name: "permanent failure stops immediately", err: persistence.ErrAutomaticAlbumFirstCoverUnavailable, attempt: 1, wantFinish: true, wantCancel: true},
		{name: "successful acquisition wakes dispatcher", attempt: 1, wantFinish: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			fixture := &firstCoverWorkerFixture{err: scenario.err}
			worker := NewAutomaticAlbumFirstCoverWorker(fixture, fixture, nil)
			err := worker.Work(t.Context(), &river.Job[persistence.AutomaticAlbumFirstCoverArgs]{
				JobRow: &rivertype.JobRow{Attempt: scenario.attempt, MaxAttempts: 2},
			})
			var canceled *river.JobCancelError
			if scenario.wantCancel && !errors.As(err, &canceled) || !scenario.wantCancel && !errors.Is(err, scenario.err) {
				t.Fatalf("worker result = %v", err)
			}
			if (len(fixture.finished) == 1) != scenario.wantFinish ||
				scenario.wantFinish && fixture.finished[0] != (scenario.err != nil) {
				t.Fatalf("worker finish events = %v", fixture.finished)
			}
		})
	}
}
