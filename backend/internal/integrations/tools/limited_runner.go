package tools

import (
	"context"
	"sync"
	"sync/atomic"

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
	change  atomic.Pointer[func()]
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
	r.notifyChange()
}

// SetObserver installs a wake-up for slot and limit changes. The observer must
// be cheap; coalescing belongs to the receiver.
func (r *LimitedRunner) SetObserver(observer func()) {
	if r == nil {
		return
	}
	if observer == nil {
		r.change.Store(nil)
		return
	}
	r.change.Store(&observer)
}

func (r *LimitedRunner) notifyChange() {
	if r == nil {
		return
	}
	if observer := r.change.Load(); observer != nil {
		(*observer)()
	}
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
	release, err := r.limiter.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	r.notifyChange()
	var once sync.Once
	return func() {
		once.Do(func() {
			release()
			r.notifyChange()
		})
	}, nil
}

// HeavySubprocessUsage reports the process-wide heavy-tool budget.
func HeavySubprocessUsage() (busy, limit int) {
	return defaultHeavySubprocessRunner.InUse(), defaultHeavySubprocessRunner.Limit()
}

// SetHeavySubprocessObserver installs the dashboard wake-up for slot and limit
// changes.
func SetHeavySubprocessObserver(observer func()) {
	defaultHeavySubprocessRunner.SetObserver(observer)
}

// SetHeavySubprocessLimit changes the process-wide default limit used by every
// managed tool constructor. Application composition calls this at startup and
// whenever the configured concurrency changes.
func SetHeavySubprocessLimit(limit int) {
	defaultHeavySubprocessRunner.SetLimit(limit)
}
