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
