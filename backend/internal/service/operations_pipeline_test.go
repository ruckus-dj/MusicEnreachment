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

func (fixture *pipelineQueueFixture) ReadPipelineQueueStates(_ context.Context, queues []string) ([]persistence.PipelineQueueState, error) {
	fixture.queues = append([]string(nil), queues...)
	return fixture.states, nil
}

type pipelineRunFixture struct {
	refs      []persistence.PipelineScanRunRef
	statuses  map[uuid.UUID]persistence.ScanPipelineStatus
	statusErr map[uuid.UUID]error
	readCount map[uuid.UUID]int
	readOnly  bool
	limit     int
}

func (fixture *pipelineRunFixture) ListRecentScanPipelineRuns(_ context.Context, limit int) ([]persistence.PipelineScanRunRef, error) {
	fixture.limit = limit
	return fixture.refs, nil
}

func (fixture *pipelineRunFixture) ReadScanPipelineStatusReadOnly(_ context.Context, scanID uuid.UUID, _ int) (persistence.ScanPipelineStatus, error) {
	fixture.readOnly = true
	if fixture.readCount != nil {
		fixture.readCount[scanID]++
	}
	if err := fixture.statusErr[scanID]; err != nil {
		return persistence.ScanPipelineStatus{}, err
	}
	return fixture.statuses[scanID], nil
}

func TestOperationsPipelineDoesNotFreezeLegacyDerivedStatus(t *testing.T) {
	completed, active := uuid.New(), uuid.New()
	finished := time.Now()
	runs := &pipelineRunFixture{
		refs: []persistence.PipelineScanRunRef{
			{ScanID: completed, Attempt: 1, Target: "original name"},
			{ScanID: active, Attempt: 1},
		},
		statuses:  map[uuid.UUID]persistence.ScanPipelineStatus{completed: {FinishedAt: &finished}},
		readCount: make(map[uuid.UUID]int),
	}
	pipeline := NewOperationsPipeline(&pipelineQueueFixture{}, runs, pipelineLimitFixture{}, nil)
	if _, err := pipeline.Read(t.Context()); err != nil {
		t.Fatal(err)
	}
	runs.refs[0].Target = "updated name"
	runs.statuses[completed] = persistence.ScanPipelineStatus{}
	snapshot, err := pipeline.Read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if runs.readCount[completed] != 2 || runs.readCount[active] != 2 ||
		snapshot.Runs[0].Target != "updated name" || snapshot.Runs[0].FinishedAt != nil {
		t.Fatalf("run reads = %v, runs = %+v", runs.readCount, snapshot.Runs)
	}
}

type livePipelineRunFixture struct {
	*pipelineRunFixture
	current []persistence.ScanPipelineCurrentErrors
	reads   int
}

func (fixture *livePipelineRunFixture) ReadScanPipelineCurrentErrors(
	_ context.Context,
	_ []persistence.PipelineScanRunRef,
) ([]persistence.ScanPipelineCurrentErrors, error) {
	fixture.reads++
	return fixture.current, nil
}

func TestOperationsPipelineRefreshesCurrentErrorsWithoutRewritingHistory(t *testing.T) {
	scanID, release := uuid.New(), uuid.New()
	finished := time.Now()
	detail := persistence.ScanPipelineArtworkFailure{
		Reason: persistence.ScanPipelineAutomaticAlbumCoverUnavailable, ReleaseID: release,
	}
	one, zero := 1, 0
	runs := &livePipelineRunFixture{
		pipelineRunFixture: &pipelineRunFixture{
			refs: []persistence.PipelineScanRunRef{{ScanID: scanID, Attempt: 1}, {ScanID: scanID, Attempt: 2}},
			statuses: map[uuid.UUID]persistence.ScanPipelineStatus{
				scanID: {
					FinishedAt: &finished, Publication: persistence.ScanPipelineStageStatus{TerminalErrors: 1},
					ArtworkFailures: []persistence.ScanPipelineArtworkFailure{detail},
				},
			},
			readCount: make(map[uuid.UUID]int),
		},
		current: []persistence.ScanPipelineCurrentErrors{
			{ScanID: scanID, Attempt: 2, Publication: &one, ArtworkFailures: []persistence.ScanPipelineArtworkFailure{detail}},
		},
	}
	pipeline := NewOperationsPipeline(&pipelineQueueFixture{}, runs, pipelineLimitFixture{}, nil)
	before, err := pipeline.Read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	archived := before.Runs[0].Stages[4]
	active := before.Runs[1].Stages[4]
	if archived.CurrentErrors != nil || active.CurrentErrors == nil || *active.CurrentErrors != 1 ||
		!reflect.DeepEqual(active.CurrentArtworkFailures, []persistence.ScanPipelineArtworkFailure{detail}) {
		t.Fatalf("live errors were not keyed by attempt: archived=%+v active=%+v", archived, active)
	}
	runs.current = []persistence.ScanPipelineCurrentErrors{{ScanID: scanID, Attempt: 2, Publication: &zero}}
	after, err := pipeline.Read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	active = after.Runs[1].Stages[4]
	if runs.reads != 2 || runs.readCount[scanID] != 4 || active.CurrentErrors == nil || *active.CurrentErrors != 0 ||
		len(active.CurrentArtworkFailures) != 0 || active.Errors != 1 ||
		!reflect.DeepEqual(active.ArtworkFailures, []persistence.ScanPipelineArtworkFailure{detail}) ||
		!after.Runs[1].FinishedAt.Equal(finished) {
		t.Fatalf("retry did not refresh only the overlay: live reads=%d historical reads=%v stage=%+v", runs.reads, runs.readCount, active)
	}
}

type exactPipelineRunFixture struct {
	*livePipelineRunFixture
	snapshots map[pipelineRunKey]persistence.ScanPipelineAttemptSnapshot
	calls     []pipelineRunKey
	err       error
}

func (fixture *exactPipelineRunFixture) ReadScanPipelineAttemptSnapshot(
	_ context.Context, scanID uuid.UUID, attempt int,
) (persistence.ScanPipelineAttemptSnapshot, error) {
	key := pipelineRunKey{scanID: scanID, attempt: attempt}
	fixture.calls = append(fixture.calls, key)
	return fixture.snapshots[key], fixture.err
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
	runs := &exactPipelineRunFixture{
		livePipelineRunFixture: &livePipelineRunFixture{
			pipelineRunFixture: &pipelineRunFixture{
				refs: []persistence.PipelineScanRunRef{
					{ScanID: scanID, Attempt: 1}, {ScanID: scanID, Attempt: 2},
				},
			},
		},
		snapshots: map[pipelineRunKey]persistence.ScanPipelineAttemptSnapshot{
			first: {
				Status: persistence.ScanPipelineStatus{
					FinishedAt: &finished, CompletionState: persistence.ScanPipelineCompletionComplete,
					LastNewPublicationAt: &generated,
				},
			},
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
	before, err := pipeline.Read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	archived := before.Runs[0].Stages[3]
	matching := before.Runs[1].Stages[3]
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
	// Unlike the second attempt's durable history, the first attempt's
	// derived finish can disappear when its state is re-evaluated.
	runs.snapshots[first] = persistence.ScanPipelineAttemptSnapshot{
		Status: persistence.ScanPipelineStatus{
			CompletionState: persistence.ScanPipelineCompletionPending, LastNewPublicationAt: &generated,
		},
	}
	after, err := pipeline.Read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	matching = after.Runs[1].Stages[3]
	if matching.Workload == nil || *matching.Workload != (persistence.ScanPipelineWorkload{}) ||
		matching.CurrentErrors == nil || *matching.CurrentErrors != 0 || matching.Retry != nil || matching.Errors != 3 ||
		after.Runs[1].AutomaticCompletedAt == nil || !after.Runs[1].AutomaticCompletedAt.Equal(finished) {
		t.Fatalf("live read did not refresh separately from completed history: %+v", after.Runs[1])
	}
	if before.Runs[0].AutomaticCompletedAt == nil || after.Runs[0].AutomaticCompletedAt != nil {
		t.Fatalf("derived finish was frozen by the service: before=%+v after=%+v", before.Runs[0], after.Runs[0])
	}
	if after.Runs[0].LastOutputGeneratedAt == nil || !after.Runs[0].LastOutputGeneratedAt.Equal(generated) ||
		after.Runs[1].LastOutputGeneratedAt != nil {
		t.Fatalf("generation receipt must be independent of completion and keyed by attempt: %+v", after.Runs)
	}
	if !reflect.DeepEqual(runs.calls, []pipelineRunKey{first, second, first, second}) || runs.readOnly || runs.reads != 0 {
		t.Fatalf("expected one combined read per attempt per request: calls %v, separate status %t, separate errors %d",
			runs.calls, runs.readOnly, runs.reads)
	}

	runs.err = errors.New("combined read unavailable")
	if _, err := pipeline.Read(t.Context()); !errors.Is(err, runs.err) || runs.readOnly || runs.reads != 0 {
		t.Fatalf("combined read must not fall back on error: err %v, separate status %t, separate errors %d",
			err, runs.readOnly, runs.reads)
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
		statuses: map[uuid.UUID]persistence.ScanPipelineStatus{
			scanID: {
				ScanPipelineAnalysisStatus: persistence.ScanPipelineAnalysisStatus{
					ScanFinishedAt: &finished, ScanSafeError: &scanError,
					Pending: 1, Failed: 2, GroupingPending: true,
				},
				Matching:    persistence.ScanPipelineStageStatus{Pending: 3, TerminalErrors: 4, ManualRequired: 5},
				Publication: persistence.ScanPipelineStageStatus{Pending: 6, TerminalErrors: 7, ManualRequired: 8},
				FinishedAt:  &finished,
			},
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
	if runs.limit != pipelineRecentRuns || !runs.readOnly {
		t.Fatalf("run read limit=%d readOnly=%v, want %d and true", runs.limit, runs.readOnly, pipelineRecentRuns)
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
		refs:      []persistence.PipelineScanRunRef{{ScanID: deleted, Attempt: 1}},
		statusErr: map[uuid.UUID]error{deleted: sql.ErrNoRows},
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
