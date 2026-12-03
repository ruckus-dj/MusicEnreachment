package jobs

import (
	"sync/atomic"
	"testing"
)

func TestQueueWorkerLimitsExposeEveryConfiguredPool(t *testing.T) {
	limits := NewQueueWorkerLimits(WorkerCapacity{
		SourceAnalysis:        3,
		MusicBrainzSelfHosted: 5,
		QueueWorkers:          map[string]int{"matching-local": 2, "publication-preparation": 4},
	})
	byName := make(map[string]int)
	for _, pool := range limits.PipelineQueueLimits() {
		byName[pool.Name] = pool.Limit
	}
	for name, want := range map[string]int{
		"source_analysis":                  3,
		"matching-local":                   2,
		"publication":                      1,
		"publication-preparation":          4,
		"publication-assets":               1,
		"provider-musicbrainz-self-hosted": 5,
		"provider-musicbrainz-public":      1,
		"pipeline-dispatch":                1,
		"matching-review":                  1,
		"matching-local-recheck":           1,
		"maintenance":                      1,
		"genre-catalog":                    1,
		"library-artist-photo":             2,
		"library-release-covers":           1,
	} {
		if got := byName[name]; got != want {
			t.Fatalf("%s limit = %d, want %d (catalog %#v)", name, got, want, byName)
		}
	}
	if len(byName) != len(configuredQueues()) {
		t.Fatalf("pool catalog = %d queues, configured %d", len(byName), len(configuredQueues()))
	}

	limits.SetSourceAnalysis(7)
	limits.ApplyBackgroundLoad(map[string]int{"matching-local": 6}, 9)
	byName = make(map[string]int)
	for _, pool := range limits.PipelineQueueLimits() {
		byName[pool.Name] = pool.Limit
	}
	if byName["source_analysis"] != 7 || byName["matching-local"] != 6 ||
		byName["provider-musicbrainz-self-hosted"] != 9 {
		t.Fatalf("live limits = %#v", byName)
	}
}

func TestQueueWorkerLimitsChangeObserverReceivesSignal(t *testing.T) {
	limits := NewQueueWorkerLimits(WorkerCapacity{SourceAnalysis: 1, MusicBrainzSelfHosted: 1})
	var count atomic.Int32
	limits.SetChangeObserver(func() { count.Add(1) })
	limits.SetSourceAnalysis(2)
	limits.ApplyBackgroundLoad(map[string]int{"matching-local": 3}, 2)
	if got := count.Load(); got != 2 {
		t.Fatalf("observer calls after live limit changes = %d, want 2", got)
	}
	limits.SetChangeObserver(nil)
	limits.SetSourceAnalysis(4)
	if got := count.Load(); got != 2 {
		t.Fatalf("observer after clearing = %d, want 2", got)
	}
}
