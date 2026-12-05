package jobs

import (
	"context"
	"errors"
	"testing"

	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type catalogEntityExecutorFunc func(context.Context, persistence.MusicBrainzCatalogEntityArgs) error

func (f catalogEntityExecutorFunc) ExecuteCatalogEntity(ctx context.Context, args persistence.MusicBrainzCatalogEntityArgs) error {
	return f(ctx, args)
}

func TestProviderCatalogEntityWorker(t *testing.T) {
	transient := errors.New("temporary failure")
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "success"},
		{name: "transient", err: transient},
		{name: "invalid", err: service.ErrCatalogEntityInvalid},
		{name: "stale", err: service.ErrCatalogEntityStale},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := persistence.MusicBrainzCatalogEntityArgs{MBID: "test"}
			worker := NewProviderCatalogEntityWorker(catalogEntityExecutorFunc(func(_ context.Context, got persistence.MusicBrainzCatalogEntityArgs) error {
				if got != args {
					t.Fatalf("args = %+v, want %+v", got, args)
				}
				return tc.err
			}))
			err := worker.Work(context.Background(), &river.Job[persistence.MusicBrainzCatalogEntityArgs]{Args: args})
			if !errors.Is(err, tc.err) {
				t.Fatalf("error = %v, want %v", err, tc.err)
			}
			var canceled *river.JobCancelError
			isTerminal := errors.Is(tc.err, service.ErrCatalogEntityInvalid) || errors.Is(tc.err, service.ErrCatalogEntityStale)
			if errors.As(err, &canceled) != isTerminal {
				t.Fatalf("cancellation = %v, want %v", err, isTerminal)
			}
		})
	}
}
