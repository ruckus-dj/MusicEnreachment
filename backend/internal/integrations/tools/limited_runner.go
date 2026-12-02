package tools

import (
	"context"

	"github.com/ruckus/MusicEnreachment/backend/internal/capacity"
)

// defaultHeavySubprocessLimit bounds managed ffmpeg, ffprobe and fpcalc
// invocations until the application reads the configured limit. It mirrors the
// default source-file concurrency and keeps an unwired server from spawning an
// unbounded number of heavy children.
const defaultHeavySubprocessLimit = 4

var defaultHeavySubprocessRunner = NewLimitedRunner(defaultHeavySubprocessLimit)

// LimitedRunner admits a runtime-resizable number of managed heavy
// subprocesses (ffmpeg, ffprobe and fpcalc). The same runner may be shared by
// every tool path so they compete for one process-wide budget.
type LimitedRunner struct {
	limiter *capacity.Limiter
}

// NewLimitedRunner constructs a runner admitting at most limit subprocesses at
// a time. A limit below one is treated as one. The limit can be changed later
// with SetLimit.
func NewLimitedRunner(limit int) *LimitedRunner {
	return &LimitedRunner{limiter: capacity.New(limit)}
}

// SetLimit changes the maximum number of concurrent subprocesses. Lowering the
// limit does not stop children that are already running; new children wait
// until the number in use is below the new limit.
func (r *LimitedRunner) SetLimit(limit int) {
	if r == nil || r.limiter == nil {
		return
	}
	r.limiter.SetLimit(limit)
}

// Limit returns the current subprocess limit.
func (r *LimitedRunner) Limit() int {
	if r == nil || r.limiter == nil {
		return 0
	}
	return r.limiter.Limit()
}

// InUse returns the number of subprocess slots currently held.
func (r *LimitedRunner) InUse() int {
	if r == nil || r.limiter == nil {
		return 0
	}
	return r.limiter.InUse()
}

// Waiting returns the number of callers queued for a subprocess slot.
func (r *LimitedRunner) Waiting() int {
	if r == nil || r.limiter == nil {
		return 0
	}
	return r.limiter.Waiting()
}

func (r *LimitedRunner) acquire(ctx context.Context) (func(), error) {
	if r == nil || r.limiter == nil {
		return func() {}, nil
	}
	return r.limiter.Acquire(ctx)
}

// SetHeavySubprocessLimit changes the process-wide default limit used by every
// managed tool constructor. Application composition calls this at startup and
// whenever the configured concurrency changes.
func SetHeavySubprocessLimit(limit int) {
	defaultHeavySubprocessRunner.SetLimit(limit)
}
