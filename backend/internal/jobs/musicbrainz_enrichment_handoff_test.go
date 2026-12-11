package jobs

import (
	"bufio"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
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

func TestMusicBrainzEnrichmentHandoffRedactsDispatchError(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	handoff := NewMusicBrainzEnrichmentHandoff()
	reader, writer := io.Pipe()
	done := make(chan struct{})
	defer func() {
		cancel()
		_ = reader.Close()
		<-done
	}()
	const private = "private-url-and-credential"
	go func() {
		defer close(done)
		defer func() { _ = writer.Close() }()
		handoff.runDispatch(ctx, func(context.Context) error {
			return &net.OpError{Op: "request", Err: errors.New(private)}
		}, slog.New(slog.NewJSONHandler(writer, nil)))
	}()
	handoff.Wake()
	record, err := bufio.NewReader(reader).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(record, private) || !strings.Contains(record, `"reason":"network_error"`) ||
		!strings.Contains(record, `"stage":"dispatch"`) || !strings.Contains(record, `"duration_ms":`) {
		t.Fatal("enrichment dispatch log was unsafe or did not report the stage and reason")
	}
}
