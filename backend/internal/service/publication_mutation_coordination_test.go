package service

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

// cancelOnDoneContext gives a deterministic signal that a coordinator has
// registered a waiter: Acquire installs this context's Done channel as part of
// enqueueing its waiter. Cancellation then tests the actual service entrypoint.
type cancelOnDoneContext struct {
	context.Context
	done     chan struct{}
	once     sync.Once
	waiting  chan struct{}
	observed sync.Once
}

func newCancelOnDoneContext() *cancelOnDoneContext {
	return &cancelOnDoneContext{Context: context.Background(), done: make(chan struct{}), waiting: make(chan struct{})}
}

func (ctx *cancelOnDoneContext) Done() <-chan struct{} {
	ctx.observed.Do(func() { close(ctx.waiting) })
	return ctx.done
}
func (ctx *cancelOnDoneContext) Err() error {
	select {
	case <-ctx.done:
		return context.Canceled
	default:
		return nil
	}
}
func (ctx *cancelOnDoneContext) cancel() { ctx.once.Do(func() { close(ctx.done) }) }

type coordinatedResetRepository struct {
	called chan struct{}
	once   sync.Once
}

func (r *coordinatedResetRepository) RunOutputResetRequest(context.Context, persistence.OutputResetRequest) (uuid.UUID, error) {
	r.once.Do(func() { close(r.called) })
	return uuid.New(), nil
}
func (*coordinatedResetRepository) RecoverOutputReset(context.Context, func(context.Context, persistence.OutputResetJournal) error) error {
	return nil
}

func awaitMutationCall(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("mutation repository callback was not entered")
	}
}

func TestOutputResetWaitsForActiveOutputWriter(t *testing.T) {
	coordinator := publication.NewCoordinator()
	resetRepo := &coordinatedResetRepository{called: make(chan struct{})}
	reset := NewOutputReset(resetRepo, settings.NewResetFilesystem(), nil).WithPublicationCoordinator(coordinator)
	reset.registry = settings.New(newMemoryStore(), nil)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	release, err := coordinator.Acquire(t.Context(), []publication.ResourceLock{
		{Key: OutputResetResource, Mode: publication.Shared},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx := newCancelOnDoneContext()
	defer ctx.cancel()
	result := make(chan error, 1)
	go func() {
		_, err := reset.ResetRuntime(ctx, "", "", root, settings.RuntimeUpdate{})
		result <- err
	}()
	select {
	case <-ctx.waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("reset did not wait for the output writer")
	case <-resetRepo.called:
		t.Fatal("reset entered while the writer held the output")
	}
	ctx.cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("reset error = %v, want context.Canceled", err)
	}
	select {
	case <-resetRepo.called:
		t.Fatal("reset entered after canceled acquisition")
	default:
	}
	release()
	if _, err := reset.ResetRuntime(t.Context(), "", "", root, settings.RuntimeUpdate{}); err != nil {
		t.Fatalf("reset after releasing writer: %v", err)
	}
	awaitMutationCall(t, resetRepo.called)
}
