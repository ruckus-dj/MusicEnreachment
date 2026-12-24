//go:build integration

package app

import (
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/providerpool"
	"github.com/ruckus/MusicEnreachment/backend/internal/jobs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestRestoredMusicBrainzCapacityCompositionPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	store := persistence.NewSettingsRepository(db)
	writer := settings.New(store, nil)
	if err := writer.SetMusicBrainzConfig(ctx, "self-hosted", "http://musicbrainz.internal:5000"); err != nil {
		t.Fatal(err)
	}
	initial, err := writer.ReadBackgroundLoadSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("build default self-hosted concurrency=%d", initial.MusicBrainzSelfHostedConcurrency)
	// Save a different value first, then eight, so restoration is not just
	// accidentally observing the default when no value was stored.
	changed := initial
	changed.MusicBrainzSelfHostedConcurrency = 2
	if err := writer.UpdateBackgroundLoadSettings(ctx, changed, initial); err != nil {
		t.Fatal(err)
	}
	saved := changed
	saved.MusicBrainzSelfHostedConcurrency = 8
	if err := writer.UpdateBackgroundLoadSettings(ctx, saved, changed); err != nil {
		t.Fatal(err)
	}

	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	load, err := registry.ReadBackgroundLoadSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	target, err := registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if target.Mode != "self-hosted" || target.BaseURL != "http://musicbrainz.internal:5000" {
		t.Fatalf("restored target = %+v", target)
	}
	if load.MusicBrainzSelfHostedConcurrency != 8 {
		t.Fatalf("restored self-hosted concurrency = %d, want 8", load.MusicBrainzSelfHostedConcurrency)
	}
	selfHosted := usesSelfHostedMusicBrainz(target.Mode, target.BaseURL)
	if !selfHosted {
		t.Fatalf("restored target was not classified as self-hosted: %+v", target)
	}
	sourceLimit, err := registry.GetSourceFileConcurrency(ctx)
	if err != nil {
		t.Fatal(err)
	}
	limits := jobs.NewQueueWorkerLimits(jobs.WorkerCapacity{
		SourceAnalysis: sourceLimit, MusicBrainzSelfHosted: load.MusicBrainzSelfHostedConcurrency,
		MusicBrainzUsesSelfHosted: selfHosted, QueueWorkers: load.QueueWorkers,
	})
	found := false
	for _, queue := range limits.PipelineQueueLimits() {
		if queue.Name == persistence.MusicBrainzFetchQueue {
			found = true
			if queue.Limit != 8 {
				t.Fatalf("MusicBrainz queue limit = %d, want 8", queue.Limit)
			}
		}
	}
	if !found {
		t.Fatal("MusicBrainz queue missing from effective limits")
	}
	pool := providerpool.New(musicbrainz.SelfHostedHTTPLimit(load.MusicBrainzSelfHostedConcurrency), 0)
	busy, limit, waiting := pool.Usage()
	if busy != 0 || limit != 4 || waiting != 0 {
		t.Fatalf("provider pool busy=%d limit=%d waiting=%d, want 0/4/0", busy, limit, waiting)
	}
}
