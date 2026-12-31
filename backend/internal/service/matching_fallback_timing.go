package service

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
)

// Service intervals include any graph passes made inside the repository.
// Accumulate repeated readiness reads separately from provider work.
type fallbackTiming struct {
	started, since       time.Time
	phase, stoppedDuring string
	elapsed              map[string]time.Duration
}

func startFallbackTiming() fallbackTiming {
	now := time.Now()
	return fallbackTiming{started: now, since: now, phase: "claim", elapsed: make(map[string]time.Duration)}
}

func (w *fallbackTiming) enter(ctx context.Context, phase string) {
	now := time.Now()
	w.elapsed[w.phase] += now.Sub(w.since)
	if w.stoppedDuring == "" && ctx.Err() != nil {
		w.stoppedDuring = w.phase
	}
	w.phase, w.since = phase, now
}

func (w *fallbackTiming) log(ctx context.Context, route string, claimed, changed bool, err error) {
	if attrs := w.attributes(ctx, route, claimed, changed, err); attrs != nil {
		slog.LogAttrs(ctx, slog.LevelInfo, "matching fallback runtime", attrs...)
	}
}

func (w *fallbackTiming) attributes(ctx context.Context, route string, claimed, changed bool, err error) []slog.Attr {
	last := w.phase
	w.enter(ctx, "")
	total := w.since.Sub(w.started)
	ctxErr := ctx.Err()
	deadline := ctxErr == context.DeadlineExceeded || errors.Is(err, context.DeadlineExceeded)
	if !deadline && (total < time.Second || !claimed && err == nil) {
		return nil
	}
	stamp, ok := deliverydiagnostic.ExecutionStampFromContext(ctx)
	if !ok {
		return nil
	}
	attrs := []slog.Attr{
		slog.String("diagnostic_ref", stamp.Reference()), slog.String("route", route),
		slog.Bool("claimed", claimed), slog.Bool("changed", changed), slog.Bool("returned_error", err != nil),
		slog.Bool("deadline_exceeded", deadline), slog.Bool("ctx_canceled", ctxErr == context.Canceled),
		slog.String("last_phase", last), slog.Int64("duration_ms", total.Milliseconds()),
	}
	if w.stoppedDuring != "" {
		attrs = append(attrs, slog.String("ctx_done_phase", w.stoppedDuring))
	}
	for phase, elapsed := range w.elapsed {
		attrs = append(attrs, slog.Int64(phase+"_ms", elapsed.Milliseconds()))
	}
	return attrs
}
