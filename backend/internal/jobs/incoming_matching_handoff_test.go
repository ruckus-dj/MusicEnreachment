package jobs

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"testing/synctest"
)

func TestIncomingMatchingDispatchRetriesWithoutAnotherWake(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		wake := make(chan struct{}, 1)
		signalIncomingMatching(wake)
		done := make(chan struct{})
		calls := 0
		go runIncomingMatchingDispatch(ctx, wake, func(context.Context) error {
			calls++
			if calls == 1 {
				return errors.New("temporary dispatch failure")
			}
			close(done)
			return nil
		}, slog.Default(), nil)
		<-done
	})
}

func TestIncomingMatchingDispatchReportsOccupancy(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		pool := NewIncomingGroupingPool(nil)
		wake := make(chan struct{}, 1)
		pool.dispatchWake = wake
		signalIncomingMatching(wake)
		if status := pool.PipelinePools()[1]; status.Busy != 0 || status.Ready != 1 {
			t.Fatalf("dispatch before claim: %+v", status)
		}

		started, release := make(chan struct{}), make(chan struct{})
		go runIncomingMatchingDispatch(ctx, wake, func(context.Context) error {
			close(started)
			<-release
			return nil
		}, slog.Default(), pool.setDispatchRunning)
		<-started
		if status := pool.PipelinePools()[1]; status.Busy != 1 || status.Ready != 0 || len(status.Running) != 1 {
			t.Fatalf("dispatch while running: %+v", status)
		}
		close(release)
		synctest.Wait()
		if status := pool.PipelinePools()[1]; status.Busy != 0 || status.Ready != 0 {
			t.Fatalf("dispatch after settlement: %+v", status)
		}
	})
}
