package capacity_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/ruckus/MusicEnreachment/backend/internal/capacity"
)

func TestLimiterLimitsConcurrentAdmissions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limiter := capacity.New(2)
		entered := make(chan int, 3)
		releases := []chan struct{}{make(chan struct{}), make(chan struct{}), make(chan struct{})}
		done := make([]chan error, 3)
		start := func(index int) {
			done[index] = make(chan error, 1)
			go func() {
				release, err := limiter.Acquire(context.Background())
				if err != nil {
					done[index] <- err
					return
				}
				entered <- index
				<-releases[index]
				release()
				done[index] <- nil
			}()
		}

		start(0)
		start(1)
		synctest.Wait()
		if got := limiter.InUse(); got != 2 {
			t.Fatalf("in use = %d, want 2", got)
		}
		<-entered
		<-entered

		start(2)
		synctest.Wait()
		if got := limiter.Waiting(); got != 1 {
			t.Fatalf("waiting = %d, want 1", got)
		}
		select {
		case got := <-entered:
			t.Fatalf("admission %d entered above the limit", got)
		default:
		}

		close(releases[0])
		if got := <-entered; got != 2 {
			t.Fatalf("admitted %d, want the queued admission", got)
		}
		close(releases[1])
		close(releases[2])
		for index := range done {
			if err := <-done[index]; err != nil {
				t.Fatalf("admission %d: %v", index, err)
			}
		}
		if got := limiter.InUse(); got != 0 {
			t.Fatalf("in use after release = %d, want 0", got)
		}
	})
}

func TestLimiterLoweringWaitsForExistingAdmissions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limiter := capacity.New(3)
		held := make([]func(), 3)
		for index := range held {
			release, err := limiter.Acquire(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			held[index] = release
		}

		entered := make(chan int, 2)
		releases := []chan struct{}{make(chan struct{}), make(chan struct{})}
		done := make([]chan error, 2)
		for index := range done {
			done[index] = make(chan error, 1)
			go func(index int) {
				release, err := limiter.Acquire(context.Background())
				if err != nil {
					done[index] <- err
					return
				}
				entered <- index
				<-releases[index]
				release()
				done[index] <- nil
			}(index)
		}
		synctest.Wait()
		if got := limiter.Waiting(); got != 2 {
			t.Fatalf("waiting = %d, want 2", got)
		}

		limiter.SetLimit(1)
		held[0]()
		synctest.Wait()
		if got := limiter.InUse(); got != 2 {
			t.Fatalf("in use after first release = %d, want 2", got)
		}
		select {
		case got := <-entered:
			t.Fatalf("admission %d entered while in use was above the lowered limit", got)
		default:
		}

		held[1]()
		synctest.Wait()
		if got := limiter.InUse(); got != 1 {
			t.Fatalf("in use after second release = %d, want 1", got)
		}
		select {
		case got := <-entered:
			t.Fatalf("admission %d entered before in use fell below the lowered limit", got)
		default:
		}

		held[2]()
		first := <-entered
		if first != 0 && first != 1 {
			t.Fatalf("first queued admission = %d, want one of the waiters", first)
		}
		if got := limiter.Waiting(); got != 1 {
			t.Fatalf("waiting after one admission = %d, want 1", got)
		}

		// Raising the limit again may admit the remaining waiter, but it must
		// not disturb the admission that is already running.
		limiter.SetLimit(2)
		second := <-entered
		if second == first {
			t.Fatalf("admission %d was admitted twice", second)
		}
		if got := limiter.InUse(); got != 2 {
			t.Fatalf("in use after raising = %d, want 2", got)
		}

		close(releases[0])
		close(releases[1])
		for index := range done {
			if err := <-done[index]; err != nil {
				t.Fatalf("admission %d: %v", index, err)
			}
		}
		if got := limiter.InUse(); got != 0 {
			t.Fatalf("in use after release = %d, want 0", got)
		}
	})
}

func TestLimiterCancellationRemovesQueuedWaiter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limiter := capacity.New(1)
		held, err := limiter.Acquire(context.Background())
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		result := make(chan error, 1)
		go func() {
			_, err := limiter.Acquire(ctx)
			result <- err
		}()
		synctest.Wait()
		if got := limiter.Waiting(); got != 1 {
			t.Fatalf("waiting = %d, want 1", got)
		}

		cancel()
		synctest.Wait()
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Fatalf("cancellation error = %v, want %v", err, context.Canceled)
		}
		if got := limiter.Waiting(); got != 0 {
			t.Fatalf("waiting after cancellation = %d, want 0", got)
		}
		if got := limiter.InUse(); got != 1 {
			t.Fatalf("in use after cancellation = %d, want the held admission", got)
		}

		held()
		next, err := limiter.Acquire(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		next()
		if got := limiter.InUse(); got != 0 {
			t.Fatalf("in use after release = %d, want 0", got)
		}
	})
}

func TestLimiterAdmitsWaitersInArrivalOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limiter := capacity.New(1)
		held, err := limiter.Acquire(context.Background())
		if err != nil {
			t.Fatal(err)
		}

		order := make(chan int, 2)
		releases := []chan struct{}{make(chan struct{}), make(chan struct{})}
		done := make([]chan error, 2)
		for index := range done {
			done[index] = make(chan error, 1)
			go func(index int) {
				release, err := limiter.Acquire(context.Background())
				if err != nil {
					done[index] <- err
					return
				}
				order <- index
				<-releases[index]
				release()
				done[index] <- nil
			}(index)
			synctest.Wait()
		}

		held()
		if got := <-order; got != 0 {
			t.Fatalf("first admission = %d, want 0", got)
		}
		close(releases[0])
		if got := <-order; got != 1 {
			t.Fatalf("second admission = %d, want 1", got)
		}
		close(releases[1])
		for index := range done {
			if err := <-done[index]; err != nil {
				t.Fatalf("admission %d: %v", index, err)
			}
		}
	})
}

func TestLimiterSetLimitTreatsNonPositiveAsOne(t *testing.T) {
	limiter := capacity.New(0)
	if got := limiter.Limit(); got != 1 {
		t.Fatalf("initial limit = %d, want 1", got)
	}
	limiter.SetLimit(-5)
	if got := limiter.Limit(); got != 1 {
		t.Fatalf("limit after lowering below one = %d, want 1", got)
	}
}

func TestLimiterReleaseIsIdempotent(t *testing.T) {
	limiter := capacity.New(1)
	release, err := limiter.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	release()
	release()
	if got := limiter.InUse(); got != 0 {
		t.Fatalf("in use = %d, want 0", got)
	}
}
