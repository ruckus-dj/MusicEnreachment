package lrclib

import (
	"net/http"
	"sync"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/providerthrottle"
)

const (
	// PublicRequestsPerMinute is the documented approximate allowance for an
	// identified client. The exact figure is not part of LRCLIB's API contract.
	PublicRequestsPerMinute = 90

	// PublicMinimumStartInterval keeps identified clients below the documented
	// ~90 requests/minute allowance. 667ms is the smallest whole millisecond
	// interval that cannot exceed 90 starts in a minute.
	PublicMinimumStartInterval = 667 * time.Millisecond

	// PublicMinimumCompletionInterval is the documented short delay between
	// sequential requests, measured from the previous response body completing.
	PublicMinimumCompletionInterval = 300 * time.Millisecond

	// PublicRetryAfterJitter adds up to 30% random delay to an observed
	// Retry-After value, as recommended by LRCLIB, so throttled clients do not
	// retry in a synchronized wave.
	PublicRetryAfterJitter = 0.3

	// PublicRequestTimeout bounds one admitted provider attempt, including
	// reading the response body. It deliberately starts only after admission,
	// so waiting for a shared limiter slot or cooldown is not mistaken for a
	// network timeout.
	PublicRequestTimeout = 10 * time.Second
)

var defaultPublicGate = sync.OnceValue(func() *providerthrottle.Limiter {
	return newPublicGate(providerthrottle.Options{})
})

// NewPublicTransport returns a transport that applies the process-wide LRCLIB
// public-request budget: one request at a time, at least 667ms between starts,
// at least 300ms after the previous response body completes, and a shared
// cooldown after a 429 or 503 Retry-After response. Each admitted attempt and
// its response body are bounded by PublicRequestTimeout after admission, so a
// caller without a client-wide timeout still has bounded network I/O. Requests
// are never retried automatically.
func NewPublicTransport(base http.RoundTripper) http.RoundTripper {
	return newPublicTransport(base, defaultPublicGate())
}

func newPublicTransport(base http.RoundTripper, gate *providerthrottle.Limiter) http.RoundTripper {
	return gate.Transport(providerthrottle.WithAttemptTimeout(base, PublicRequestTimeout))
}

func newPublicGate(options providerthrottle.Options) *providerthrottle.Limiter {
	options.Concurrency = 1
	options.StartInterval = PublicMinimumStartInterval
	options.CompletionInterval = PublicMinimumCompletionInterval
	options.RetryAfterStatuses = []int{http.StatusTooManyRequests, http.StatusServiceUnavailable}
	options.RetryAfterJitter = PublicRetryAfterJitter
	return providerthrottle.NewLimiter(options)
}
