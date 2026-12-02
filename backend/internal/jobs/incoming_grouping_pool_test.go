package jobs

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"testing/synctest"
)

func TestIncomingGroupingPoolUsesSuccessorForNewRequests(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		started := make(chan struct{})
		release := make(chan error)
		pool := NewIncomingGroupingPool(func(ctx context.Context) error {
			started <- struct{}{}
			select {
			case err := <-release:
				return err
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		dispatch := make(chan struct{}, 1)
		go pool.run(ctx, dispatch, slog.Default())

		caller, cancelCaller := context.WithCancel(ctx)
		first := make(chan error, 1)
		go func() { first <- pool.RefreshIfNeeded(caller) }()
		<-started
		if status := pool.PipelinePools()[0]; status.Busy != 1 || status.Ready != 0 || len(status.Running) != 1 {
			t.Fatalf("grouping while running: %+v", status)
		}
		cancelCaller()
		if err := <-first; !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel first wait: %v", err)
		}

		second, third := make(chan error, 1), make(chan error, 1)
		go func() { second <- pool.RefreshIfNeeded(ctx) }()
		go func() { third <- pool.RefreshIfNeeded(ctx) }()
		synctest.Wait()
		if status := pool.PipelinePools()[0]; status.Busy != 1 || status.Ready != 1 {
			t.Fatalf("grouping should coalesce queued work: %+v", status)
		}
		release <- nil
		<-started
		synctest.Wait()
		if len(second)+len(third) != 0 {
			t.Fatal("late callers returned before the successor pass finished")
		}
		failed := errors.New("successor grouping failed")
		release <- failed
		if secondErr, thirdErr := <-second, <-third; secondErr != failed || thirdErr != failed {
			t.Fatalf("coalesced results = %v, %v; want %v", secondErr, thirdErr, failed)
		}
		if status := pool.PipelinePools()[0]; status.Busy != 0 || status.Ready != 0 {
			t.Fatalf("grouping after settlement: %+v", status)
		}
	})
}

func TestIncomingGroupingPoolWakesDispatchOnlyAfterSuccessfulRefresh(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		started := make(chan struct{})
		release := make(chan error)
		pool := NewIncomingGroupingPool(func(ctx context.Context) error {
			started <- struct{}{}
			select {
			case err := <-release:
				return err
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		dispatch := make(chan struct{}, 1)
		pool.request(true)
		go pool.run(ctx, dispatch, slog.Default())
		<-started
		release <- errors.New("temporary grouping failure")
		<-started // The same handoff must retry without another notification.
		if len(dispatch) != 0 {
			t.Fatal("a failed refresh woke dispatch")
		}
		release <- nil
		<-dispatch
	})
}
