package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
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
		for range 3 {
			for range 32 {
				pool.request(true)
			}
			release <- nil
			<-dispatch
			<-started
		}
		release <- nil
		<-dispatch
		synctest.Wait()
		if len(pool.wake) != 0 || len(dispatch) != 0 {
			t.Fatal("successful final handoff scheduled itself")
		}
	})
}

func TestIncomingGroupingPoolRefreshDiagnostics(t *testing.T) {
	shared := func(t *testing.T, comparison string, expected any) {
		var records bytes.Buffer
		previous := slog.Default()
		slog.SetDefault(slog.New(slog.NewJSONHandler(&records, nil)))
		defer slog.SetDefault(previous)
		synctest.Test(t, func(t *testing.T) {
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			earliest := time.Now().Add(time.Second)
			pool := NewIncomingGroupingPool(func(ctx context.Context) error {
				if _, limited := ctx.Deadline(); limited || !deliverydiagnostic.GroupingDeadline(ctx).Equal(earliest) {
					t.Error("waiter deadlines must limit only the shared diagnostic")
				}
				return deliverydiagnostic.GroupingRevisionChange(ctx, fmt.Errorf("private: %w", persistence.ErrIncomingGroupingInvalidated), 8, 9, comparison)
			})
			want := make(map[string]bool)
			results := make(chan error, 2)
			for id := range 2 {
				stamp := deliverydiagnostic.ExecutionStamp{JobID: int64(id + 1), Attempt: 1, AttemptedAt: time.Now()}
				want[stamp.Reference()] = true
				waiter, cancel := context.WithDeadline(deliverydiagnostic.WithExecutionStamp(ctx, stamp), earliest.Add(time.Duration(id)*time.Second))
				defer cancel()
				go func() { results <- pool.RefreshIfNeeded(waiter) }()
			}
			synctest.Wait()
			var shared bytes.Buffer
			go pool.run(ctx, make(chan struct{}, 1), slog.New(slog.NewJSONHandler(&shared, nil)))
			for range 2 {
				if err := <-results; !errors.Is(err, persistence.ErrIncomingGroupingInvalidated) ||
					!errors.Is(err, persistence.ErrIncomingGroupingConflict) || deliverydiagnostic.HasInputChange(err) != (comparison == "significant") {
					t.Fatal("lost shared invalidation")
				}
			}
			stop()
			<-pool.stopped
			var aggregate map[string]any
			if json.Unmarshal(shared.Bytes(), &aggregate) != nil || aggregate["level"] != "INFO" ||
				aggregate["grouping_comparison"] != expected || aggregate["before_revision"] != float64(8) ||
				aggregate["after_revision"] != float64(9) || aggregate["diagnostic_ref"] != nil ||
				aggregate["success"] != false || aggregate["duration_ms"] == nil || strings.Contains(shared.String(), "private") {
				t.Fatalf("missing or unsafe unstamped pass: %s", shared.String())
			}
			if strings.Contains(records.String(), "private") || bytes.Count(records.Bytes(), []byte("\n")) != 2 {
				t.Fatal("unexpected or unsafe comparison logs")
			}
			decoder := json.NewDecoder(&records)
			for range 2 {
				var event map[string]any
				if decoder.Decode(&event) != nil || event["level"] != "INFO" || event["msg"] != "delivery input comparison" ||
					event["input_field"] != "grouping_revision" || event["before_revision"] != float64(8) || event["after_revision"] != float64(9) ||
					event["grouping_comparison"] != expected {
					t.Fatal("missing comparison attributes")
				}
				for key := range event {
					if strings.HasPrefix(key, "grouping_") && key != "grouping_comparison" {
						t.Fatal("unexpected grouping detail")
					}
				}
				ref, _ := event["diagnostic_ref"].(string)
				if !want[ref] {
					t.Fatal("wrong waiting execution")
				}
				delete(want, ref)
			}
		})
	}
	for _, comparison := range []string{"significant", "incidental", "equal", "unconfirmed", "", "private"} {
		t.Run("shared comparison uses each waiting stamp/"+comparison, func(t *testing.T) {
			switch comparison {
			case "":
				shared(t, comparison, nil)
			case "private":
				shared(t, comparison, "unconfirmed")
			default:
				shared(t, comparison, comparison)
			}
		})
	}
	for _, test := range []struct {
		name   string
		err    error
		level  string
		reason string
	}{
		{name: "grouping conflict", err: fmt.Errorf("refresh: %w", persistence.ErrIncomingGroupingConflict), level: "INFO", reason: "reason_unknown"},
		{name: "unexpected failure", err: errors.New("refresh failed"), level: "WARN", reason: "reason_unknown"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			pool := NewIncomingGroupingPool(func(context.Context) error { return test.err })
			go pool.run(ctx, make(chan struct{}, 1), logger)

			err := pool.RefreshIfNeeded(ctx)
			stop()
			<-pool.stopped
			if !errors.Is(err, test.err) {
				t.Fatalf("refresh error = %v, want %v", err, test.err)
			}
			if log := logs.String(); !strings.Contains(log, "level="+test.level) || !strings.Contains(log, "reason="+test.reason) {
				t.Fatalf("grouping log = %q, want level=%s reason=%s", log, test.level, test.reason)
			}
		})
	}
}
