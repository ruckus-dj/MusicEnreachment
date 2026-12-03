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
		defaults.QueueWorkers["library-artist-photo"] != 2 ||
		defaults.QueueWorkers["publication-preparation"] != 2 {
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

func TestBackgroundLoadSettingsFillsMissingPreparationQueue(t *testing.T) {
	t.Parallel()

	store := newMemoryStore()
	store.data["background_load"] = `{"queue_workers":{"source-scan":1,"matching-local":1,"publication-assets":1,"library-artist-photo":2,"library-release-covers":1,"provider-acoustid":1},"subprocess_limit":4}`
	load, err := settings.New(store, nil).ReadBackgroundLoadSettings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if load.QueueWorkers["publication-preparation"] != 2 {
		t.Fatalf("preparation limit = %d, want provisional 2", load.QueueWorkers["publication-preparation"])
	}
	if load.QueueWorkers["publication-assets"] != 1 {
		t.Fatalf("assets limit = %d, want retained 1", load.QueueWorkers["publication-assets"])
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
