package service

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
)

func TestCurrentFallbackTiming(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stamp := deliverydiagnostic.ExecutionStamp{JobID: 1, Attempt: 2, AttemptedAt: time.Now()}
		ctx := deliverydiagnostic.WithExecutionStamp(t.Context(), stamp)
		fast := startFallbackTiming()
		if fast.attributes(ctx, "wake", true, false, errors.New("private")) != nil {
			t.Fatal("logged a fast wake")
		}
		idle, wake := startFallbackTiming(), startFallbackTiming()
		wake.enter(ctx, "read")
		time.Sleep(300 * time.Millisecond)
		wake.enter(ctx, "browse")
		time.Sleep(200 * time.Millisecond)
		wake.enter(ctx, "read")
		time.Sleep(100 * time.Millisecond)
		wake.enter(ctx, "dispatch")
		time.Sleep(400 * time.Millisecond)
		if idle.attributes(ctx, "wake", false, false, nil) != nil {
			t.Fatal("logged an unclaimed wake")
		}
		fields := make(map[string]any)
		for _, attr := range wake.attributes(ctx, "wake", true, true, nil) {
			fields[attr.Key] = attr.Value.Any()
		}
		if fields["diagnostic_ref"] != stamp.Reference() || fields["duration_ms"] != int64(1000) ||
			fields["read_ms"] != int64(400) || fields["browse_ms"] != int64(200) || fields["dispatch_ms"] != int64(400) ||
			fields["last_phase"] != "dispatch" || fields["changed"] != true {
			t.Fatalf("wake intervals: %v", fields)
		}
		clear(fields)
		bounded, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
		defer cancel()
		work := startFallbackTiming()
		work.enter(bounded, "publish")
		<-bounded.Done()
		work.enter(bounded, "recovery")
		for _, attr := range work.attributes(bounded, "calculation", true, false, fmt.Errorf("private: %w", bounded.Err())) {
			fields[attr.Key] = attr.Value.Any()
		}
		if len(fields) != 13 || fields["deadline_exceeded"] != true || fields["returned_error"] != true ||
			fields["publish_ms"] != int64(10) || fields["ctx_done_phase"] != "publish" || fields["last_phase"] != "recovery" {
			t.Fatalf("deadline intervals: %v", fields)
		}
	})
}
