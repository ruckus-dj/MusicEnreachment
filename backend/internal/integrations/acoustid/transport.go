package acoustid

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/providerthrottle"
)

const (
	// PublicRequestsPerSecond is the documented maximum for an AcoustID user.
	PublicRequestsPerSecond = 3

	// PublicMinimumStartInterval is one second divided by the request budget,
	// rounded up so no burst can exceed three starts per second.
	PublicMinimumStartInterval = (time.Second + PublicRequestsPerSecond - 1) / PublicRequestsPerSecond

	// PublicProgressiveBackoffInitial is the first shared cooldown after a 429
	// without a usable Retry-After header. Consecutive 429 responses double it.
	PublicProgressiveBackoffInitial = time.Second

	// PublicProgressiveBackoffMax caps the progressive cooldown.
	PublicProgressiveBackoffMax = time.Minute
)

var defaultPublicGate = sync.OnceValue(func() *providerthrottle.Limiter {
	return newPublicGate(providerthrottle.Options{})
})

// NewPublicTransport returns a transport that applies the process-wide AcoustID
// public-request budget: one request at a time, at least one third of a second
// between starts (rounded up so the rate never exceeds 3/s), and a shared
// progressive cooldown after a 429, even when no Retry-After header is present.
// Each admitted attempt and its response body are bounded by RequestTimeout
// after admission, so a caller without a client-wide timeout still has bounded
// network I/O. Requests are never retried automatically.
func NewPublicTransport(base http.RoundTripper) http.RoundTripper {
	return newPublicTransport(base, defaultPublicGate())
}

type publicTransport struct{ http.RoundTripper }

type credentialCheckKey struct{}

var ErrCredentialsChanged = errors.New("AcoustID credentials changed before dispatch")

// WithCredentialCheck revalidates the original configuration after admission.
// The callback must not hold any database lock across the HTTP request.
func WithCredentialCheck(ctx context.Context, check func(context.Context) (bool, error)) context.Context {
	return context.WithValue(ctx, credentialCheckKey{}, check)
}

func checkCredentials(ctx context.Context) error {
	check, _ := ctx.Value(credentialCheckKey{}).(func(context.Context) (bool, error))
	if check == nil {
		return ctx.Err()
	}
	bounded, cancel := context.WithTimeout(ctx, RequestTimeout)
	defer cancel()
	current, err := check(bounded)
	if cause := bounded.Err(); cause != nil {
		return cause
	}
	if err != nil {
		return ErrRequest
	}
	if !current {
		return ErrCredentialsChanged
	}
	return nil
}

func newPublicTransport(base http.RoundTripper, gate *providerthrottle.Limiter) http.RoundTripper {
	return publicTransport{gate.Transport(providerthrottle.WithAttemptTimeout(base, RequestTimeout))}
}

func newPublicGate(options providerthrottle.Options) *providerthrottle.Limiter {
	options.Concurrency = 1
	options.BeforeDispatch = checkCredentials
	options.StartInterval = PublicMinimumStartInterval
	options.RetryAfterStatuses = []int{http.StatusTooManyRequests}
	options.ProgressiveStatus = http.StatusTooManyRequests
	options.ProgressiveInitial = PublicProgressiveBackoffInitial
	options.ProgressiveMax = PublicProgressiveBackoffMax
	return providerthrottle.NewLimiter(options)
}
