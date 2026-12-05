package jobs

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"
)

func TestMusicBrainzEnrichmentHandoffPreservesWakeDuringDispatch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	handoff := NewMusicBrainzEnrichmentHandoff()
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		handoff.runDispatch(ctx, func(ctx context.Context) error {
			started <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
			}
			return nil
		}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()
	defer func() {
		cancel()
		<-done
	}()
	handoff.Wake()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("first dispatch did not start")
	}
	handoff.Wake()
	close(release)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("wake during dispatch was lost")
	}
}
