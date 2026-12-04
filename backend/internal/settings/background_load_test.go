package settings_test

import (
	"context"
	"errors"
	"maps"
	"sync"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

func TestBackgroundLoadSettingsAppliesOnlyCommittedUpdates(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store := &backgroundLoadStore{memoryStore: newMemoryStore()}
	registry := settings.New(store, nil)
	defaults, err := registry.ReadBackgroundLoadSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if defaults.SubprocessLimit != 4 || defaults.MusicBrainzSelfHostedConcurrency != 4 ||
		!maps.Equal(defaults.QueueWorkers, map[string]int{
			"source-scan": 4, "matching-local": 4, "publication-preparation": 4,
		}) {
		t.Fatalf("unexpected defaults: %+v", defaults)
	}
	next := settings.DefaultBackgroundLoadSettings()
	next.SubprocessLimit = 7
	next.MusicBrainzSelfHostedConcurrency = 8
	next.QueueWorkers["matching-local"] = 2
	calls := 0
	registry.SetBackgroundLoadObserver(func(applied settings.BackgroundLoadSettings) {
		calls++
		persisted, err := settings.New(store, nil).ReadBackgroundLoadSettings(ctx)
		if err != nil || persisted.SubprocessLimit != applied.SubprocessLimit ||
			persisted.MusicBrainzSelfHostedConcurrency != applied.MusicBrainzSelfHostedConcurrency ||
			!maps.Equal(persisted.QueueWorkers, applied.QueueWorkers) {
			t.Errorf("observer applied %+v, persisted %+v (%v)", applied, persisted, err)
		}
	})

	store.fail = true
	if err := registry.UpdateBackgroundLoadSettings(ctx, next, defaults); !errors.Is(err, errBackgroundLoadStore) {
		t.Fatalf("failed save = %v, want %v", err, errBackgroundLoadStore)
	}
	if calls != 0 {
		t.Fatal("applied uncommitted settings")
	}

	store.fail = false
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		wg.Go(func() {
			errs <- registry.UpdateBackgroundLoadSettings(ctx, next, defaults)
		})
	}
	wg.Wait()
	close(errs)
	succeeded, conflicted := 0, 0
	for err := range errs {
		switch {
		case err == nil:
			succeeded++
		case errors.Is(err, settings.ErrSettingsConflict):
			conflicted++
		default:
			t.Fatalf("unexpected save error: %v", err)
		}
	}
	if succeeded != 1 || conflicted != 1 || calls != 1 {
		t.Fatalf("successful=%d, conflicted=%d, applied=%d; want one of each", succeeded, conflicted, calls)
	}
}

func TestBackgroundLoadSettingsRejectsProviderQueueOverrides(t *testing.T) {
	t.Parallel()

	registry := settings.New(newMemoryStore(), nil)
	load := settings.DefaultBackgroundLoadSettings()
	load.QueueWorkers["provider-acoustid"] = 2
	if err := registry.UpdateBackgroundLoadSettings(t.Context(), load, settings.DefaultBackgroundLoadSettings()); !errors.Is(err, settings.ErrInvalidBackgroundLoad) {
		t.Fatalf("save provider queue override: %v", err)
	}
}

var errBackgroundLoadStore = errors.New("store unavailable")

type backgroundLoadStore struct {
	*memoryStore
	fail bool
}

func (store *backgroundLoadStore) SetMany(ctx context.Context, values map[string]string) error {
	if store.fail {
		return errBackgroundLoadStore
	}
	return store.memoryStore.SetMany(ctx, values)
}
