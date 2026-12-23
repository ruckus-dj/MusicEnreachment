package service

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/provideractivity"
)

type pipelineQueueFixture struct {
	states []persistence.PipelineQueueState
	queues []string
}

func (fixture *pipelineQueueFixture) ReadPipelineQueueSnapshot(_ context.Context, queues []string) (persistence.PipelineQueueSnapshot, error) {
	fixture.queues = append([]string(nil), queues...)
	return persistence.PipelineQueueSnapshot{Queues: fixture.states}, nil
}

func (*pipelineQueueFixture) ListRecentAutomaticPublicationOutcomes(context.Context) ([]persistence.AutomaticPublicationOutcome, error) {
	return nil, nil
}

type pipelineRunKey struct {
	scanID  uuid.UUID
	attempt int
}

type pipelineRunFixture struct {
	refs      []persistence.PipelineScanRunRef
	limit     int
	snapshots map[pipelineRunKey]persistence.ScanPipelineAttemptSnapshot
	calls     []pipelineRunKey
	err       error
}

func (fixture *pipelineRunFixture) ListRecentScanPipelineRuns(_ context.Context, limit int) ([]persistence.PipelineScanRunRef, error) {
	fixture.limit = limit
	return fixture.refs, nil
}

func (fixture *pipelineRunFixture) ReadScanPipelineAttemptSnapshot(
	_ context.Context, scanID uuid.UUID, attempt int,
) (persistence.ScanPipelineAttemptSnapshot, error) {
	key := pipelineRunKey{scanID: scanID, attempt: attempt}
	fixture.calls = append(fixture.calls, key)
	return fixture.snapshots[key], fixture.err
}

func readPipelineRuns(t *testing.T, pipeline *OperationsPipeline) []PipelineRun {
	t.Helper()
	snapshot, err := pipeline.Read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return snapshot.Runs
}

func TestOperationsPipelineDoesNotFreezeLegacyDerivedStatus(t *testing.T) {
	t.Parallel()
	derived := pipelineRunKey{scanID: uuid.New(), attempt: 1}
	active := pipelineRunKey{scanID: uuid.New(), attempt: 1}
	finished := time.Now()
	runs := &pipelineRunFixture{
		refs: []persistence.PipelineScanRunRef{
			{ScanID: derived.scanID, Attempt: derived.attempt, Target: "original name"},
			{ScanID: active.scanID, Attempt: active.attempt},
		},
		snapshots: map[pipelineRunKey]persistence.ScanPipelineAttemptSnapshot{
			derived: {Status: persistence.ScanPipelineStatus{
				FinishedAt: &finished, CompletionState: persistence.ScanPipelineCompletionComplete,
			}},
			active: {},
		},
	}
	pipeline := NewOperationsPipeline(&pipelineQueueFixture{}, runs, pipelineLimitFixture{}, nil)
	before := readPipelineRuns(t, pipeline)
	runs.refs[0].Target = "updated name"
	runs.snapshots[derived] = persistence.ScanPipelineAttemptSnapshot{
		Status: persistence.ScanPipelineStatus{CompletionState: persistence.ScanPipelineCompletionPending},
	}
	after := readPipelineRuns(t, pipeline)
	if before[0].Target != "original name" || after[0].Target != "updated name" {
		t.Fatalf("target did not refresh: before=%q after=%q", before[0].Target, after[0].Target)
	}
	if after[0].FinishedAt != nil ||
		before[0].AutomaticCompletedAt == nil || after[0].AutomaticCompletedAt != nil {
		t.Fatalf("derived finish was frozen by the service: before=%+v after=%+v", before[0], after[0])
	}
	if !reflect.DeepEqual(runs.calls, []pipelineRunKey{derived, active, derived, active}) {
		t.Fatalf("expected both scans to be refreshed: %v", runs.calls)
	}
}

func TestOperationsPipelineRefreshesCurrentErrorsWithoutRewritingHistory(t *testing.T) {
	t.Parallel()
	scanID := uuid.New()
	current := pipelineRunKey{scanID: scanID, attempt: 2}
	finished := time.Now()
	one, zero := 1, 0
	artwork := []persistence.ScanPipelineArtworkFailure{{
		Reason: persistence.ScanPipelineAutomaticAlbumCoverUnavailable, ReleaseID: uuid.New(),
	}}
	runs := &pipelineRunFixture{
		refs: []persistence.PipelineScanRunRef{{ScanID: scanID, Attempt: 1}, {ScanID: scanID, Attempt: 2}},
		snapshots: map[pipelineRunKey]persistence.ScanPipelineAttemptSnapshot{
			current: {
				Status: persistence.ScanPipelineStatus{
					FinishedAt: &finished, Frozen: true,
					Publication:     persistence.ScanPipelineStageStatus{TerminalErrors: 1},
					ArtworkFailures: artwork,
				},
				CurrentErrors: persistence.ScanPipelineCurrentErrors{Publication: &one, ArtworkFailures: artwork},
			},
		},
	}
	pipeline := NewOperationsPipeline(&pipelineQueueFixture{}, runs, pipelineLimitFixture{}, nil)
	before := readPipelineRuns(t, pipeline)
	publication := before[1].Stages[4]
	if before[0].Stages[4].CurrentErrors != nil || publication.CurrentErrors == nil || *publication.CurrentErrors != 1 ||
		!reflect.DeepEqual(publication.CurrentArtworkFailures, artwork) {
		t.Fatalf("unexpected current publication failures: %+v", before)
	}

	updated := runs.snapshots[current]
	updated.CurrentErrors = persistence.ScanPipelineCurrentErrors{Publication: &zero}
	runs.snapshots[current] = updated
	after := readPipelineRuns(t, pipeline)
	publication = after[1].Stages[4]
	if publication.CurrentErrors == nil || *publication.CurrentErrors != 0 || len(publication.CurrentArtworkFailures) != 0 ||
		publication.Errors != 1 || !reflect.DeepEqual(publication.ArtworkFailures, artwork) ||
		after[1].FinishedAt == nil || !after[1].FinishedAt.Equal(finished) {
		t.Fatalf("retry changed publication history or retained current failures: %+v", after[1])
	}
}

func TestOperationsPipelineUsesExactAttemptSnapshotAndRefreshesLiveOverlays(t *testing.T) {
	t.Parallel()
	scanID := uuid.New()
	first := pipelineRunKey{scanID: scanID, attempt: 1}
	second := pipelineRunKey{scanID: scanID, attempt: 2}
	finished := time.Date(2026, 12, 12, 11, 0, 0, 0, time.UTC)
	generated := finished.Add(-time.Hour)
	one, zero := 1, 0
	partial := persistence.ScanPipelineWorkload{Active: 1, WaitingDependency: 2, Delayed: 3, Partial: true}
	retry := persistence.ScanPipelineRetrySummary{
		Positions: &one, Partial: true, ScheduledAt: finished.Add(time.Hour),
		JobID: 31, Kind: "matching_apply_v1", Reason: "provider_cooldown",
	}
	runs := &pipelineRunFixture{
		refs: []persistence.PipelineScanRunRef{{ScanID: scanID, Attempt: 1}, {ScanID: scanID, Attempt: 2}},
		snapshots: map[pipelineRunKey]persistence.ScanPipelineAttemptSnapshot{
			first: {Status: persistence.ScanPipelineStatus{LastNewPublicationAt: &generated}},
			second: {
				Status: persistence.ScanPipelineStatus{
					FinishedAt: &finished, CompletionState: persistence.ScanPipelineCompletionComplete, Frozen: true,
					Matching: persistence.ScanPipelineStageStatus{TerminalErrors: 3},
				},
				CurrentErrors: persistence.ScanPipelineCurrentErrors{Matching: &one},
				Workload:      map[string]persistence.ScanPipelineWorkload{"matching": partial},
				Retries:       map[string]persistence.ScanPipelineRetrySummary{"matching": retry},
			},
		},
	}
	queues := &pipelineQueueFixture{states: []persistence.PipelineQueueState{{Name: "matching", Busy: 7, Ready: 8}}}
	limits := pipelineLimitFixture{limits: []PipelineQueueLimit{{Name: "matching", Limit: 10}}}
	pipeline := NewOperationsPipeline(queues, runs, limits, nil)
	before := readPipelineRuns(t, pipeline)
	archived := before[0].Stages[3]
	matching := before[1].Stages[3]
	if archived.Retry != nil || archived.Workload != nil || archived.CurrentErrors != nil {
		t.Fatalf("archived attempt borrowed live or global data: %+v", archived)
	}
	if matching.Workload == nil || *matching.Workload != partial ||
		matching.CurrentErrors == nil || *matching.CurrentErrors != 1 || !reflect.DeepEqual(matching.Retry, &retry) {
		t.Fatalf("exact attempt's live overlays missing: %+v", matching)
	}

	updated := runs.snapshots[second]
	updated.CurrentErrors = persistence.ScanPipelineCurrentErrors{Matching: &zero}
	updated.Workload = map[string]persistence.ScanPipelineWorkload{"matching": {}}
	updated.Retries = nil
	runs.snapshots[second] = updated
	after := readPipelineRuns(t, pipeline)
	matching = after[1].Stages[3]
	if matching.Workload == nil || *matching.Workload != (persistence.ScanPipelineWorkload{}) ||
		matching.CurrentErrors == nil || *matching.CurrentErrors != 0 || matching.Retry != nil || matching.Errors != 3 ||
		after[1].AutomaticCompletedAt == nil || !after[1].AutomaticCompletedAt.Equal(finished) {
		t.Fatalf("live read did not refresh separately from completed history: %+v", after[1])
	}
	if after[0].LastOutputGeneratedAt == nil || !after[0].LastOutputGeneratedAt.Equal(generated) ||
		after[1].LastOutputGeneratedAt != nil {
		t.Fatalf("generation receipt must be independent of completion and keyed by attempt: %+v", after)
	}
	if !reflect.DeepEqual(runs.calls, []pipelineRunKey{first, second, first, second}) {
		t.Fatalf("expected one combined read per attempt per request: %v", runs.calls)
	}
	runs.err = errors.New("combined read unavailable")
	if _, err := pipeline.Read(t.Context()); !errors.Is(err, runs.err) {
		t.Fatalf("combined read error = %v, want %v", err, runs.err)
	}
}

type pipelineLimitFixture struct {
	limits []PipelineQueueLimit
}

func (fixture pipelineLimitFixture) PipelineQueueLimits() []PipelineQueueLimit { return fixture.limits }

func TestOperationsPipelineReadBuildsBoundedSnapshot(t *testing.T) {
	scanID, providerOperationID := uuid.New(), uuid.New()
	finished := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	scanError := "configured root is unavailable"
	queues := &pipelineQueueFixture{states: []persistence.PipelineQueueState{
		{
			Name: "provider-musicbrainz-public", Busy: 1, Ready: 2,
			Running: []persistence.PipelineQueueRunning{{
				Kind: "provider_fetch_v1", OperationID: &providerOperationID,
				OperationKind: "provider_release_lookup", OperationState: "queued",
			}},
		},
		{
			Name: "source_analysis", Busy: 0, Ready: 5,
			Running: []persistence.PipelineQueueRunning{{
				Kind: "dispatch_source_analysis_v1",
			}},
		},
	}}
	runs := &pipelineRunFixture{
		refs: []persistence.PipelineScanRunRef{{ScanID: scanID, Attempt: 2, Target: "/music/кис-кис"}},
		snapshots: map[pipelineRunKey]persistence.ScanPipelineAttemptSnapshot{
			{scanID: scanID, attempt: 2}: {Status: persistence.ScanPipelineStatus{
				ScanPipelineAnalysisStatus: persistence.ScanPipelineAnalysisStatus{
					ScanFinishedAt: &finished, ScanSafeError: &scanError,
					Pending: 1, Failed: 2, GroupingPending: true,
				},
				Matching:    persistence.ScanPipelineStageStatus{Pending: 3, TerminalErrors: 4, ManualRequired: 5},
				Publication: persistence.ScanPipelineStageStatus{Pending: 6, TerminalErrors: 7, ManualRequired: 8},
				FinishedAt:  &finished,
			}},
		},
	}
	pipeline := NewOperationsPipeline(queues, runs, pipelineLimitFixture{limits: []PipelineQueueLimit{
		{Name: "provider-musicbrainz-public", Limit: 1},
		{Name: "source_analysis", Limit: 4},
	}}, func() (int, int) { return 2, 6 })

	snapshot, err := pipeline.Read(context.Background())
	if err != nil {
		t.Fatalf("read pipeline: %v", err)
	}
	if runs.limit != pipelineRecentRuns {
		t.Fatalf("run read limit=%d, want %d", runs.limit, pipelineRecentRuns)
	}
	if len(queues.queues) != 2 || queues.queues[0] != "provider-musicbrainz-public" || queues.queues[1] != "source_analysis" {
		t.Fatalf("queue catalog = %v", queues.queues)
	}
	if len(snapshot.Pools) != 2 {
		t.Fatalf("pools = %#v", snapshot.Pools)
	}
	provider := snapshot.Pools[0]
	if provider.Name != "provider-musicbrainz-public" || provider.Busy != 1 || provider.Ready != 2 || provider.Limit != 1 {
		t.Fatalf("provider pool = %+v", provider)
	}
	if len(provider.Running) != 1 || provider.Running[0].ProviderState != "" ||
		provider.Running[0].OperationID == nil || *provider.Running[0].OperationID != providerOperationID {
		t.Fatalf("provider running = %+v", provider.Running)
	}
	analysis := snapshot.Pools[1]
	if len(analysis.Running) != 1 || analysis.Running[0].ProviderState != "" || analysis.Running[0].OperationID != nil {
		t.Fatalf("non-operation running = %+v", analysis.Running)
	}
	if snapshot.Subprocesses != (PipelineSubprocesses{Busy: 2, Limit: 6}) {
		t.Fatalf("subprocesses = %+v", snapshot.Subprocesses)
	}
	if len(snapshot.Runs) != 1 {
		t.Fatalf("runs = %#v", snapshot.Runs)
	}
	run := snapshot.Runs[0]
	if run.ScanID != scanID || run.Attempt != 2 || run.Target != "/music/кис-кис" ||
		run.FinishedAt == nil || !run.FinishedAt.Equal(finished) {
		t.Fatalf("run = %+v", run)
	}
	wantStages := []PipelineStage{
		{Name: "scan", Errors: 1},
		{Name: "analysis", Pending: 1, Errors: 2},
		{Name: "grouping", Pending: 1},
		{Name: "matching", Pending: 3, Errors: 4, Manual: 5},
		{Name: "publication", Pending: 6, Errors: 7, Manual: 8},
	}
	if len(run.Stages) != len(wantStages) {
		t.Fatalf("stages = %+v", run.Stages)
	}
	for index := range wantStages {
		if !reflect.DeepEqual(run.Stages[index], wantStages[index]) {
			t.Fatalf("stage %d = %+v, want %+v", index, run.Stages[index], wantStages[index])
		}
	}
}

func TestOperationsPipelineReadReportsProviderResponseWait(t *testing.T) {
	operationID := uuid.New()
	delivery := provideractivity.Delivery{OperationID: operationID, RiverJobID: 73, Attempt: 2, ExecutionEpoch: 5}
	prior := delivery
	prior.ExecutionEpoch--
	provideractivity.MarkStageForDelivery(prior, provideractivity.StageWaitingRateLimit)
	defer provideractivity.ClearDelivery(prior)
	provideractivity.MarkStageForDelivery(delivery, provideractivity.StageHTTPRequest)
	defer provideractivity.ClearDelivery(delivery)
	queues := &pipelineQueueFixture{states: []persistence.PipelineQueueState{{
		Name: "provider-musicbrainz-public", Busy: 1,
		Running: []persistence.PipelineQueueRunning{{
			Kind: "provider_fetch_v1", OperationID: &operationID, JobID: delivery.RiverJobID,
			Attempt: delivery.Attempt, ProviderEpoch: delivery.ExecutionEpoch,
			OperationKind: "provider_release_lookup", OperationState: "running",
		}},
	}}}
	runs := &pipelineRunFixture{}
	pipeline := NewOperationsPipeline(queues, runs, pipelineLimitFixture{limits: []PipelineQueueLimit{
		{Name: "provider-musicbrainz-public", Limit: 1},
	}}, nil)

	snapshot, err := pipeline.Read(context.Background())
	if err != nil {
		t.Fatalf("read pipeline: %v", err)
	}
	if got := snapshot.Pools[0].Running[0].ProviderState; got != "http_request" {
		t.Fatalf("provider state = %q, want http_request", got)
	}
}

func TestPipelineUsesExactRiverStartForNonOperationProviderJob(t *testing.T) {
	started := time.Now().UTC()
	priorStart := started.Add(-time.Minute)
	delivery := provideractivity.JobDelivery(83, 2, started)
	prior := provideractivity.JobDelivery(83, 2, priorStart)
	provideractivity.MarkStageForDelivery(delivery, provideractivity.StageWaitingHTTPSlot)
	t.Cleanup(func() { provideractivity.ClearDelivery(delivery) })
	provideractivity.MarkStageForDelivery(prior, provideractivity.StageHTTPRequest)
	provideractivity.ClearDelivery(prior)

	job := persistence.PipelineQueueRunning{
		Kind: "automatic_album_first_lyrics_v1", JobID: 83, Attempt: 2, AttemptedAt: &started,
	}
	if got := pipelineProviderState(job); got != "waiting_http_slot" {
		t.Fatalf("current start = %q", got)
	}
	job.AttemptedAt = &priorStart
	if got := pipelineProviderState(job); got != "" {
		t.Fatalf("old start = %q", got)
	}
}

func TestPipelineExecutionStageRequiresCurrentDelivery(t *testing.T) {
	firstStarted := time.Now().UTC()
	nextStarted := firstStarted.Add(time.Second)
	old := provideractivity.JobDelivery(84, 1, firstStarted)
	current := provideractivity.JobDelivery(84, 1, nextStarted)
	for _, delivery := range []provideractivity.Delivery{old, current} {
		provideractivity.MarkStageForDelivery(delivery, "")
		t.Cleanup(func() { provideractivity.ClearDelivery(delivery) })
	}
	oldStop := provideractivity.ObserveExecution(provideractivity.WithDelivery(t.Context(), old), provideractivity.StagePreparingFile)
	stop := provideractivity.ObserveExecution(provideractivity.WithDelivery(t.Context(), current), provideractivity.StageInstallingFile)
	defer stop(nil)
	oldStop(nil)

	job := persistence.PipelineQueueRunning{
		Kind: "publish_track_v1", JobID: 84, Attempt: 1, AttemptedAt: &nextStarted, OperationState: "running",
	}
	if got := pipelineExecutionStage(job); got != "installing_file" {
		t.Fatalf("current publication stage = %q", got)
	}
	job.OperationState = "succeeded"
	if got := pipelineExecutionStage(job); got != "" {
		t.Fatalf("terminal operation exposes a live stage: %q", got)
	}
}

func TestOperationsPipelineReadSkipsDeletedRunAndRejectsUnavailableDependencies(t *testing.T) {
	deleted := uuid.New()
	runs := &pipelineRunFixture{
		refs: []persistence.PipelineScanRunRef{{ScanID: deleted, Attempt: 1}},
		err:  sql.ErrNoRows,
	}
	pipeline := NewOperationsPipeline(&pipelineQueueFixture{}, runs, pipelineLimitFixture{}, nil)
	snapshot, err := pipeline.Read(context.Background())
	if err != nil {
		t.Fatalf("read pipeline: %v", err)
	}
	if len(snapshot.Runs) != 0 || snapshot.Runs == nil {
		t.Fatalf("runs = %#v, want an empty non-nil list", snapshot.Runs)
	}

	for name, unavailable := range map[string]*OperationsPipeline{
		"nil":       nil,
		"no queues": NewOperationsPipeline(nil, runs, pipelineLimitFixture{}, nil),
		"no runs":   NewOperationsPipeline(&pipelineQueueFixture{}, nil, pipelineLimitFixture{}, nil),
		"no limits": NewOperationsPipeline(&pipelineQueueFixture{}, runs, nil, nil),
	} {
		if _, err := unavailable.Read(context.Background()); err == nil {
			t.Fatalf("%s pipeline unexpectedly succeeded", name)
		}
	}
}

func TestOperationsPipelineCoalescesWakeups(t *testing.T) {
	pipeline := NewOperationsPipeline(nil, nil, nil, nil)
	wake, cancel := pipeline.Subscribe()
	defer cancel()

	pipeline.Notify()
	pipeline.Notify()
	pipeline.Notify()
	select {
	case <-wake:
	case <-time.After(2 * time.Second):
		t.Fatal("coalesced pipeline wake did not arrive")
	}
	select {
	case <-wake:
		t.Fatal("burst produced a duplicate pipeline wake")
	case <-time.After(3 * pipelineSignalCoalesce):
	}
	pipeline.Notify()
	select {
	case <-wake:
	case <-time.After(2 * time.Second):
		t.Fatal("later pipeline wake did not arrive")
	}
}
