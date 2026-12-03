package tools

import (
	"context"
	"errors"
	"os"
)

// ErrPublicationStagingLeaseRequiresPath reports that the platform cannot
// upgrade an already-open handle to a crash-durable publication staging lease.
var ErrPublicationStagingLeaseRequiresPath = errors.New("publication staging lease on this platform must be acquired by pathname")

type publicationStagingLeaseContextKey struct{}

// WithPublicationStagingLease attaches an already-acquired lease to ctx so
// publication commands launched through the context inherit the same lock.
// The caller retains ownership and must close the lease when work is done.
func WithPublicationStagingLease(ctx context.Context, lease *os.File) context.Context {
	return context.WithValue(ctx, publicationStagingLeaseContextKey{}, lease)
}

// PublicationStagingLeaseFromContext returns the lease attached by
// WithPublicationStagingLease, or nil when the context has no lease.
func PublicationStagingLeaseFromContext(ctx context.Context) *os.File {
	if ctx == nil {
		return nil
	}
	lease, _ := ctx.Value(publicationStagingLeaseContextKey{}).(*os.File)
	return lease
}

// TryOpenPublicationStagingLease opens or creates the lock file at path and
// attempts a non-blocking exclusive lease. A nil file with a nil error means
// another holder owns the lease. Closing the returned file releases it once
// every inherited duplicate is also closed.
func TryOpenPublicationStagingLease(path string) (*os.File, error) {
	lease, acquired, err := TryPublicationStagingLeasePath(path)
	if err != nil || !acquired {
		return nil, err
	}
	return lease, nil
}
