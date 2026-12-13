package app

import (
	"context"
	"testing"
	"time"
)

func TestRunPublicationWorkspaceCleanupStopsWithoutAnotherPass(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ticks := make(chan time.Time, 2)
	ticks <- time.Time{}
	ticks <- time.Time{}
	calls := 0
	runPublicationWorkspaceCleanup(ctx, ticks, func(passCtx context.Context) {
		if passCtx.Err() != nil {
			t.Fatal("started a pass after shutdown")
		}
		calls++
		cancel()
	})
	if calls != 1 {
		t.Fatalf("cleanup passes = %d, want 1", calls)
	}
}
