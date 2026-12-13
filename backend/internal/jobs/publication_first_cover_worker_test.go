package jobs

import (
	"context"
	"errors"
	"testing"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type firstCoverWorkerFixture struct {
	err      error
	finished []bool
}

func (f *firstCoverWorkerFixture) PrepareAutomaticAlbumFirstCover(context.Context, persistence.AutomaticAlbumFirstCoverArgs) error {
	return f.err
}

func (f *firstCoverWorkerFixture) FinishAutomaticAlbumFirstCover(_ context.Context, _ persistence.AutomaticAlbumFirstCoverArgs, _ persistence.AutomaticAlbumJobExecution, exhausted bool, _ persistence.RiverInserter, _ *deliverydiagnostic.DeliveryOutput) error {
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

type firstCoverAttemptFixture struct {
	err         error
	fallbacks   int
	settlements int
	exhausted   bool
}

func (fixture *firstCoverAttemptFixture) PrepareAutomaticAlbumFirstCover(context.Context, persistence.AutomaticAlbumFirstCoverArgs) error {
	return fixture.err
}

func (fixture *firstCoverAttemptFixture) FallbackAutomaticAlbumFirstCover(ctx context.Context, _ persistence.AutomaticAlbumFirstCoverArgs) error {
	fixture.fallbacks++
	return ctx.Err()
}

func (fixture *firstCoverAttemptFixture) FinishAutomaticAlbumFirstCover(_ context.Context, _ persistence.AutomaticAlbumFirstCoverArgs, _ persistence.AutomaticAlbumJobExecution, exhausted bool, _ persistence.RiverInserter, _ *deliverydiagnostic.DeliveryOutput) error {
	fixture.settlements++
	fixture.exhausted = exhausted
	return nil
}

func TestAutomaticFirstCoverFallbackRequiresFinalProviderFailure(t *testing.T) {
	fixture := &firstCoverAttemptFixture{err: errors.Join(service.ErrAutomaticFirstCoverProviderUnresolved, context.DeadlineExceeded)}
	worker := NewAutomaticAlbumFirstCoverWorker(fixture, fixture, nil)
	job := &river.Job[persistence.AutomaticAlbumFirstCoverArgs]{JobRow: &rivertype.JobRow{Attempt: 1, MaxAttempts: 2}}
	if err := worker.Work(t.Context(), job); !errors.Is(err, context.DeadlineExceeded) || fixture.fallbacks != 0 || fixture.settlements != 0 {
		t.Fatalf("provider timeout spent fallback before final attempt: %+v, %v", fixture, err)
	}
	job.Attempt++
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := worker.Work(ctx, job); !errors.Is(err, context.Canceled) || fixture.fallbacks != 0 || fixture.settlements != 0 {
		t.Fatalf("canceled delivery spent fallback: %+v, %v", fixture, err)
	}
	if err := worker.Work(t.Context(), job); err != nil || fixture.fallbacks != 1 || fixture.settlements != 1 || fixture.exhausted {
		t.Fatalf("final provider timeout did not resolve with fresh fallback context: %+v, %v", fixture, err)
	}
	fixture.err = persistence.ErrAutomaticAlbumFirstCoverUnavailable
	if err := worker.Work(t.Context(), job); err == nil || fixture.fallbacks != 1 || fixture.settlements != 2 || !fixture.exhausted {
		t.Fatalf("manual or saved image failure was treated as provider timeout: %+v, %v", fixture, err)
	}
}
