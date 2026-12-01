package providerthrottle

import (
	"context"
	"io"
	"net/http"
	"time"
)

// WithAttemptTimeout wraps transport I/O; wrap the result in a Limiter's
// Transport to start this deadline only after admission. The deadline stays
// active until the response body reaches EOF or is closed.
func WithAttemptTimeout(base http.RoundTripper, timeout time.Duration) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	if timeout <= 0 {
		return base
	}
	return attemptTimeoutTransport{base: base, timeout: timeout}
}

type attemptTimeoutTransport struct {
	base    http.RoundTripper
	timeout time.Duration
}

func (t attemptTimeoutTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithTimeout(req.Context(), t.timeout)
	resp, err := t.base.RoundTrip(req.WithContext(ctx))
	if err != nil || resp == nil || resp.Body == nil || resp.Body == http.NoBody {
		cancel()
		return resp, err
	}
	resp.Body = &attemptBody{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

type attemptBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *attemptBody) Read(data []byte) (int, error) {
	count, err := b.ReadCloser.Read(data)
	if err != nil {
		b.cancel()
	}
	return count, err
}

func (b *attemptBody) Close() error {
	defer b.cancel()
	return b.ReadCloser.Close()
}
