package tools

import (
	"context"
	"errors"
	"os"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
)

// ErrPublicationStagingLeaseRequiresPath reports that the platform cannot
// upgrade an already-open handle to a crash-durable publication staging lease.
var ErrPublicationStagingLeaseRequiresPath = errors.New("publication staging lease on this platform must be acquired by pathname")

// TryExistingPublicationStagingLease acquires the native lock for an existing
// regular entry under a pinned directory. It never creates or replaces the
// entry and returns (nil, nil) if the lock is held by another worker.
func TryExistingPublicationStagingLease(ctx context.Context, dir sourcefs.OutputDirectory, name string) (sourcefs.RegularFile, error) {
	if opener, ok := dir.(sourcefs.OutputExistingLeaseOpener); ok {
		return opener.TryOpenExistingLease(ctx, name)
	}
	mutation, ok := dir.(sourcefs.OutputMutation)
	if !ok {
		return nil, sourcefs.ErrUnsupported
	}
	file, err := mutation.OpenExistingRegular(ctx, name)
	if err != nil {
		return nil, err
	}
	var locked bool
	err = file.Borrow(ctx, func(handle *os.File) error {
		var lockErr error
		locked, lockErr = TryPublicationStagingLease(handle)
		return lockErr
	})
	if err != nil || !locked {
		return nil, errors.Join(err, file.Close())
	}
	return file, nil
}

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
