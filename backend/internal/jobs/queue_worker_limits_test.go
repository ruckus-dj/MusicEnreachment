package jobs

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

func TestQueueWorkerLimitsExposeUserFacingPools(t *testing.T) {
	// A restored job bypasses insertion middleware. It must still be refused
	// before any unregistered worker can dispatch on the provider queue.
	row := &rivertype.JobRow{ID: 1, Queue: persistence.MusicBrainzFetchQueue, Kind: (service.ScanSourceJobArgs{}).Kind(),
		Attempt: 1, AttemptedAt: new(time.Time), EncodedArgs: []byte("{}")}
	if _, err := WithMusicBrainzDelivery(t.Context(), nil, nil, row); !errors.Is(err, persistence.ErrMusicBrainzDeliveryJournal) {
		t.Fatalf("unregistered MusicBrainz execution: %v", err)
	}
	for _, args := range []river.JobArgs{
		service.ProviderFetchOperationArgs{}, service.MusicBrainzTTLBackgroundArgs{}, service.MatchingEvaluationOperationArgs{},
		persistence.FallbackArtistCatalogArgs{}, persistence.MatchingLocalRecheckFetchArgs{}, persistence.GenreCatalogRefreshArgs{},
		persistence.MusicBrainzGroupArgs{}, persistence.MusicBrainzArtistCardArgs{}, persistence.MusicBrainzCatalogEntityArgs{},
		persistence.PublishedSearchArgs{},
	} {
		if got := musicBrainzDeliveryArgs(args.Kind()); got == nil || got.Kind() != args.Kind() {
			t.Fatalf("missing MusicBrainz decoder for %s", args.Kind())
		}
	}
	protected := persistence.MusicBrainzForegroundJobKinds()
	if !slices.Contains(protected, (service.MatchingEvaluationOperationArgs{}).Kind()) ||
		!slices.Contains(protected, (service.OperationJobArgs{}).Kind()) ||
		slices.Contains(protected, (persistence.PublishedSearchArgs{}).Kind()) ||
		slices.Contains(protected, persistence.MusicBrainzTTLBackgroundJobKind) {
		t.Fatalf("unexpected protected kinds: %v", protected)
	}
	limits := NewQueueWorkerLimits(WorkerCapacity{
		SourceAnalysis:        3,
		MusicBrainzSelfHosted: 5,
		QueueWorkers:          map[string]int{"matching-local": 2, "publication-preparation": 4},
	})
	byName := make(map[string]int)
	for _, pool := range limits.PipelineQueueLimits() {
		byName[pool.Name] = pool.Limit
	}
	wantPools := map[string]int{
		"source-scan": 4, "source_analysis": 3, "matching-local": 2,
		"publication": 1, "publication-preparation": 4,
		"provider-lrclib": 1, "provider-musicbrainz": 1, "provider-acoustid": 1,
		"library-artist-photo": 1, "library-release-covers": 1, "library-first-covers": 1,
		"maintenance": 4, "tools": 1, "pipeline-dispatch": 4, "publication-auto-album": 4, "matching-local-recheck": 4,
	}
	for name, want := range wantPools {
		if got := byName[name]; got != want {
			t.Fatalf("%s limit = %d, want %d (catalog %#v)", name, got, want, byName)
		}
	}
	if len(byName) != len(wantPools) {
		t.Fatalf("pool catalog = %#v, want %#v", byName, wantPools)
	}

	limits.SetSourceAnalysis(7)
	limits.ApplyBackgroundLoad(map[string]int{"matching-local": 6}, 9)
	limits.SetMusicBrainzSelfHosted(true)
	byName = make(map[string]int)
	for _, pool := range limits.PipelineQueueLimits() {
		byName[pool.Name] = pool.Limit
	}
	if byName["source_analysis"] != 7 || byName["matching-local"] != 6 ||
		byName["provider-musicbrainz"] != 9 {
		t.Fatalf("live limits = %#v", byName)
	}
	failure := errors.New("policy read failed")
	for _, hosted := range []bool{false, true} {
		policy := persistence.ErrCatalogDisabled
		limits := NewQueueWorkerLimits(WorkerCapacity{MusicBrainzSelfHosted: 4, MusicBrainzUsesSelfHosted: hosted, CheckMusicBrainz: func(context.Context) error { return policy }})
		executor := queueCapacityExecutor{limits: limits}
		params := &riverdriver.JobGetAvailableParams{Queue: persistence.MusicBrainzFetchQueue, MaxToLock: settings.MaxBackgroundWorkers}
		result, err := executor.JobGetAvailable(t.Context(), params)
		if err != nil || result == nil || len(result.Jobs) != 0 {
			t.Fatalf("self-hosted=%t: got %v, %v", hosted, result, err)
		}
		policy = failure
		if _, err := executor.JobGetAvailable(t.Context(), params); !errors.Is(err, failure) {
			t.Fatalf("policy error: %v", err)
		}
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

func TestQueueCapacityExecutorSkipsStorageAtCapacity(t *testing.T) {
	t.Parallel()
	limits := NewQueueWorkerLimits(WorkerCapacity{SourceAnalysis: 3})
	// A full queue must return before using the underlying executor.
	executor := &queueCapacityExecutor{limits: limits}
	for _, limit := range []int{3, 2} {
		limits.SetSourceAnalysis(limit)
		flag := limits.backlogged[service.SourceAnalysisQueue]
		flag.Store(false)
		result, err := executor.JobGetAvailable(t.Context(), &riverdriver.JobGetAvailableParams{
			Queue: service.SourceAnalysisQueue, MaxToLock: settings.MaxBackgroundWorkers - 3,
		})
		if err != nil || result == nil || len(result.Jobs) != 0 || len(result.DecodeErrors) != 0 {
			t.Fatalf("limit %d with 3 active: expected no claim, got %+v, %v", limit, result, err)
		}
		if !flag.Load() {
			t.Fatalf("limit %d: missing backlog signal for completion wakeup", limit)
		}
	}
}
