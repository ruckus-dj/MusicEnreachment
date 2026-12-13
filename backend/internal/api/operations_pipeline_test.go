package api_test

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/api"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type apiPipelineQueues struct {
	states   []persistence.PipelineQueueState
	detached []persistence.PipelineDetachedDelivery
}

func (fixture *apiPipelineQueues) ReadPipelineQueueSnapshot(context.Context, []string) (persistence.PipelineQueueSnapshot, error) {
	return persistence.PipelineQueueSnapshot{Queues: fixture.states, DetachedDeliveries: fixture.detached}, nil
}

func TestOperationsPipelineReportsDetachedDeliveryDiagnostics(t *testing.T) {
	t.Parallel()
	retryAt := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	finishedAt := retryAt.Add(-time.Hour)
	httpStatus := http.StatusServiceUnavailable
	riverAttempt := 2
	queues := &apiPipelineQueues{detached: []persistence.PipelineDetachedDelivery{
		{JobID: 21, Queue: "maintenance", Kind: "automatic_album_first_cover_v1",
			Attempt: 2, RiverAttempt: &riverAttempt, DeliveryReason: "http_status",
			DeliveryHTTPStatus: &httpStatus, RetryScheduledAt: &retryAt,
			DeliveryDiagnostic: &persistence.DeliveryDiagnostic{
				Reference: "d1_00000000000000000000000000000000", Action: "read_cover_body",
				Role: "cover_original", Impact: "deferred", RetryCondition: "provider_available", NextStep: "wait",
			}},
		{JobID: 20, Queue: "provider-lrclib", Kind: "automatic_album_first_lyrics_v1",
			Attempt: 3, DeliveryReason: "dependency_pending", FinishedAt: &finishedAt},
	}}
	pipeline := service.NewOperationsPipeline(queues, &apiPipelineRuns{}, apiPipelineLimits{}, nil)
	router := chi.NewRouter()
	api.RegisterAll(api.New(router), api.Dependencies{OperationsPipeline: pipeline})
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/operations/pipeline", nil))
	var out api.OperationsPipelineBody
	if err := json.Unmarshal(response.Body.Bytes(), &out); response.Code != http.StatusOK || err != nil {
		t.Fatalf("pipeline status = %d, decode: %v", response.Code, err)
	}
	if len(out.ScheduledRetries) != 1 || len(out.RecentDeliveryFailures) != 1 {
		t.Fatalf("detached pipeline diagnostics missing: %+v", out)
	}
	retry, failed := out.ScheduledRetries[0], out.RecentDeliveryFailures[0]
	if retry.JobID != 21 || retry.Attempt != 2 || !retry.RetryScheduledAt.Equal(retryAt) ||
		retry.RiverAttempt == nil || *retry.RiverAttempt != riverAttempt || failed.RiverAttempt != nil ||
		retry.DeliveryHTTPStatus == nil || *retry.DeliveryHTTPStatus != httpStatus ||
		retry.DeliveryDiagnostic == nil || retry.DeliveryDiagnostic.Action != "read_cover_body" ||
		retry.DeliveryDiagnostic.Reference != "d1_00000000000000000000000000000000" ||
		retry.DeliveryDiagnostic.Role != "cover_original" || retry.DeliveryDiagnostic.Impact != "deferred" ||
		retry.DeliveryDiagnostic.RetryCondition != "provider_available" || retry.DeliveryDiagnostic.NextStep != "wait" ||
		failed.JobID != 20 || failed.DeliveryReason != "dependency_pending" || !failed.FinishedAt.Equal(finishedAt) ||
		failed.DeliveryDiagnostic != nil {
		t.Fatalf("retry = %+v, recent failure = %+v", retry, failed)
	}
	if strings.Contains(response.Body.String(), "operation_id") {
		t.Fatal("detached delivery was represented as an operation")
	}
	for _, name := range []string{"operation_attempt", "mandatory_artist_search", "provider_failure_diagnostic"} {
		if strings.Contains(response.Body.String(), `"`+name+`"`) {
			t.Fatalf("detached delivery claims unavailable %s", name)
		}
	}
}

func (fixture *apiPipelineQueues) ReadPipelineQueueStates(context.Context, []string) ([]persistence.PipelineQueueState, error) {
	return fixture.states, nil
}

type blockingPipelineQueues struct {
	calls   atomic.Int32
	release chan struct{}
}

func (fixture *blockingPipelineQueues) ReadPipelineQueueStates(ctx context.Context, _ []string) ([]persistence.PipelineQueueState, error) {
	n := fixture.calls.Add(1)
	if n == 1 {
		select {
		case <-fixture.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return []persistence.PipelineQueueState{{Name: "queue", Ready: int(n)}}, nil
}

func TestPipelineQueuedReadIsFresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		queues := &blockingPipelineQueues{release: make(chan struct{})}
		pipeline := service.NewOperationsPipeline(
			queues, &apiPipelineRuns{}, apiPipelineLimits{limits: []service.PipelineQueueLimit{{Name: "queue", Limit: 1}}}, nil,
		)
		router := chi.NewRouter()
		api.RegisterAll(api.New(router), api.Dependencies{OperationsPipeline: pipeline})
		read := func() <-chan *httptest.ResponseRecorder {
			result := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				response := httptest.NewRecorder()
				router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/operations/pipeline", nil))
				result <- response
			}()
			synctest.Wait()
			return result
		}
		first := read()
		second := read()
		if got := queues.calls.Load(); got != 1 {
			t.Fatalf("reads while first is active = %d", got)
		}
		close(queues.release)
		synctest.Wait()
		if response := <-first; response.Code != http.StatusOK {
			t.Fatalf("first status=%d body=%s", response.Code, response.Body)
		}
		response := <-second
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"ready":2`) {
			t.Fatalf("second status=%d body=%s", response.Code, response.Body)
		}
		if got := queues.calls.Load(); got != 2 {
			t.Fatalf("reads = %d, want 2", got)
		}
	})
}

type apiPipelineRuns struct {
	refs     []persistence.PipelineScanRunRef
	statuses map[uuid.UUID]persistence.ScanPipelineStatus
}

func (fixture *apiPipelineRuns) ListRecentScanPipelineRuns(context.Context, int) ([]persistence.PipelineScanRunRef, error) {
	return fixture.refs, nil
}

func (fixture *apiPipelineRuns) ReadScanPipelineStatusReadOnly(_ context.Context, scanID uuid.UUID, _ int) (persistence.ScanPipelineStatus, error) {
	return fixture.statuses[scanID], nil
}

type apiExactPipelineRuns struct {
	apiPipelineRuns
	snapshot persistence.ScanPipelineAttemptSnapshot
}

func (fixture *apiExactPipelineRuns) ReadScanPipelineAttemptSnapshot(
	context.Context, uuid.UUID, int,
) (persistence.ScanPipelineAttemptSnapshot, error) {
	return fixture.snapshot, nil
}

func TestOperationsPipelineReportsMeasuredStageWorkload(t *testing.T) {
	t.Parallel()
	scanID := uuid.New()
	runs := &apiExactPipelineRuns{
		apiPipelineRuns: apiPipelineRuns{refs: []persistence.PipelineScanRunRef{{ScanID: scanID, Attempt: 1}}},
		snapshot: persistence.ScanPipelineAttemptSnapshot{
			Status: persistence.ScanPipelineStatus{
				Matching: persistence.ScanPipelineStageStatus{Pending: 9, TerminalErrors: 7},
			},
			Workload: map[string]persistence.ScanPipelineWorkload{
				"analysis":    {},
				"matching":    {Active: 1, Ready: 2, WaitingDependency: 3, Delayed: 4, Blocked: 5, Failed: 6},
				"publication": {Active: 1, Partial: true},
			},
		},
	}
	pipeline := service.NewOperationsPipeline(&apiPipelineQueues{}, runs, apiPipelineLimits{}, nil)
	router := chi.NewRouter()
	api.RegisterAll(api.New(router), api.Dependencies{OperationsPipeline: pipeline})
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/operations/pipeline", nil))

	var out struct {
		Runs []struct {
			Stages []struct {
				Name     string         `json:"name"`
				Pending  int            `json:"pending"`
				Errors   int            `json:"errors"`
				Workload map[string]any `json:"workload"`
			} `json:"stages"`
		} `json:"runs"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &out); response.Code != http.StatusOK || err != nil {
		t.Fatalf("pipeline status = %d, decode: %v", response.Code, err)
	}
	if len(out.Runs) != 1 || len(out.Runs[0].Stages) != 5 {
		t.Fatalf("unexpected run stages: %+v", out)
	}
	stages := out.Runs[0].Stages
	wantZero := map[string]any{
		"active": float64(0), "ready": float64(0), "waiting_dependency": float64(0),
		"delayed": float64(0), "blocked": float64(0), "failed": float64(0),
	}
	wantMatching := map[string]any{
		"active": float64(1), "ready": float64(2), "waiting_dependency": float64(3),
		"delayed": float64(4), "blocked": float64(5), "failed": float64(6),
	}
	wantPartial := map[string]any{
		"active": float64(1), "ready": float64(0), "waiting_dependency": float64(0),
		"delayed": float64(0), "blocked": float64(0), "failed": float64(0), "partial": true,
	}
	if strings.Count(response.Body.String(), `"workload"`) != 3 || stages[0].Workload != nil ||
		!reflect.DeepEqual(stages[1].Workload, wantZero) || !reflect.DeepEqual(stages[3].Workload, wantMatching) ||
		!reflect.DeepEqual(stages[4].Workload, wantPartial) ||
		stages[3].Name != "matching" || stages[3].Pending != 9 || stages[3].Errors != 7 {
		t.Fatalf("stage workload changed historical data or did not distinguish zero from unmeasured: %+v", stages)
	}
}

func TestOperationsPipelinePreservesOutcomeAcrossRestartAndRefreshesUnresolvedWork(t *testing.T) {
	t.Parallel()
	scanID := uuid.New()
	completed := time.Date(2026, 12, 12, 13, 0, 0, 0, time.UTC)
	generated := completed.Add(-time.Hour)
	one, zero := 1, 0
	runs := &apiExactPipelineRuns{
		apiPipelineRuns: apiPipelineRuns{refs: []persistence.PipelineScanRunRef{{ScanID: scanID, Attempt: 1}}},
		snapshot: persistence.ScanPipelineAttemptSnapshot{
			Status: persistence.ScanPipelineStatus{
				FinishedAt: &completed, CompletionState: persistence.ScanPipelineCompletionComplete, Frozen: true,
				LastNewPublicationAt: &generated,
				Publication:          persistence.ScanPipelineStageStatus{TerminalErrors: 2, ManualRequired: 3},
			},
			CurrentErrors: persistence.ScanPipelineCurrentErrors{Publication: &one},
		},
	}
	start := func() http.Handler {
		pipeline := service.NewOperationsPipeline(&apiPipelineQueues{}, runs, apiPipelineLimits{}, nil)
		router := chi.NewRouter()
		api.RegisterAll(api.New(router), api.Dependencies{OperationsPipeline: pipeline})
		return router
	}
	read := func(router http.Handler) (api.OperationsPipelineRun, string) {
		t.Helper()
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/operations/pipeline", nil))
		var out api.OperationsPipelineBody
		if err := json.Unmarshal(response.Body.Bytes(), &out); response.Code != http.StatusOK || err != nil {
			t.Fatalf("pipeline status = %d, decode: %v, body = %s", response.Code, err, response.Body)
		}
		if len(out.Runs) != 1 || out.Runs[0].ScanID != scanID || len(out.Runs[0].Stages) != 5 {
			t.Fatalf("unexpected snapshot: %+v", out)
		}
		return out.Runs[0], response.Body.String()
	}

	router := start()
	before, body := read(router)
	publication := before.Stages[4]
	if publication.CurrentErrors == nil || *publication.CurrentErrors != one ||
		publication.CurrentManual != nil || strings.Contains(body, `"current_manual":`) {
		t.Fatalf("expected known errors but unknown manual count: %s", body)
	}

	runs.snapshot.CurrentErrors.Publication = &zero
	runs.snapshot.CurrentErrors.PublicationManual = &one
	runs.snapshot.CurrentErrors.MatchingManual = &zero
	refreshed, refreshedJSON := read(router)
	restarted, restartedJSON := read(start())
	if refreshedJSON != restartedJSON || !reflect.DeepEqual(refreshed, restarted) {
		t.Fatalf("restart changed same-fixture snapshot: before %s after %s", refreshedJSON, restartedJSON)
	}
	for _, row := range []api.OperationsPipelineRun{before, restarted} {
		if row.FinishedAt == nil || !row.FinishedAt.Equal(completed) ||
			row.AutomaticCompletedAt == nil || !row.AutomaticCompletedAt.Equal(completed) ||
			row.LastOutputGeneratedAt == nil || !row.LastOutputGeneratedAt.Equal(generated) {
			t.Fatalf("completion and generation times must be independent: %+v", row)
		}
	}
	publication = restarted.Stages[4]
	matching := restarted.Stages[3]
	if publication.Errors != 2 || publication.Manual != 3 ||
		publication.CurrentErrors == nil || *publication.CurrentErrors != zero ||
		publication.CurrentManual == nil || *publication.CurrentManual != one ||
		matching.CurrentManual == nil || *matching.CurrentManual != zero {
		t.Fatalf("historical outcome and current unresolved counts must be independent: %s", restartedJSON)
	}

	runs.refs[0].Attempt++
	runs.snapshot = persistence.ScanPipelineAttemptSnapshot{
		Status: persistence.ScanPipelineStatus{
			FinishedAt: &completed, CompletionState: persistence.ScanPipelineCompletionComplete, Frozen: true,
		},
	}
	next, withoutReceipt := read(router)
	if next.Attempt != 2 || next.AutomaticCompletedAt == nil || strings.Contains(withoutReceipt, `"last_output_generated_at":`) {
		t.Fatalf("completion without a receipt must not imply new output: %s", withoutReceipt)
	}

	runs.refs[0].Attempt++
	runs.snapshot.Status = persistence.ScanPipelineStatus{
		FinishedAt: &completed, CompletionState: persistence.ScanPipelineCompletionUnproven, Frozen: true,
	}
	legacy, unconfirmed := read(router)
	if legacy.FinishedAt == nil || !legacy.FinishedAt.Equal(completed) ||
		strings.Contains(unconfirmed, `"automatic_completed_at":`) {
		t.Fatalf("legacy finish must not be presented as confirmed automatic completion: %s", unconfirmed)
	}
}

func TestOperationsPipelineReportsExactStageRetryWithoutChangingDetachedJobID(t *testing.T) {
	t.Parallel()
	const jobID = 9007199254740993
	scheduledAt := time.Date(2001, 7, 1, 14, 30, 0, 123456000, time.UTC)
	scanID, operationID := uuid.New(), uuid.New()
	positions, riverAttempt, httpStatus := 4, 2, http.StatusServiceUnavailable
	runs := &apiExactPipelineRuns{
		apiPipelineRuns: apiPipelineRuns{refs: []persistence.PipelineScanRunRef{{ScanID: scanID, Attempt: 1}}},
		snapshot: persistence.ScanPipelineAttemptSnapshot{
			Workload: map[string]persistence.ScanPipelineWorkload{"analysis": {Delayed: 5}},
			Retries: map[string]persistence.ScanPipelineRetrySummary{
				"matching": {
					Positions: &positions, ScheduledAt: scheduledAt, JobID: jobID,
					OperationID: operationID, Kind: "matching_apply_v1",
					RiverAttempt: &riverAttempt, Reason: "http_status", HTTPStatus: &httpStatus,
					DeliveryDiagnostic: &persistence.DeliveryDiagnostic{
						Reference: "d1_00000000000000000000000000000000",
						Stage:     "http_request",
						Action:    "untrusted diagnostic value",
					},
				},
				"publication": {
					Partial: true, ScheduledAt: scheduledAt, JobID: 2,
					Kind: "automatic_album_first_cover_v1", Reason: "untrusted reason value",
				},
			},
		},
	}
	queues := &apiPipelineQueues{detached: []persistence.PipelineDetachedDelivery{
		{JobID: jobID + 2, Queue: "maintenance", Kind: "automatic_album_first_cover_v1",
			RetryScheduledAt: &scheduledAt, DeliveryReason: "dependency_pending"},
	}}
	pipeline := service.NewOperationsPipeline(queues, runs, apiPipelineLimits{}, nil)
	router := chi.NewRouter()
	api.RegisterAll(api.New(router), api.Dependencies{OperationsPipeline: pipeline})
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/operations/pipeline", nil))

	var out api.OperationsPipelineBody
	if err := json.Unmarshal(response.Body.Bytes(), &out); response.Code != http.StatusOK || err != nil {
		t.Fatalf("pipeline status = %d, decode: %v, body = %s", response.Code, err, response.Body)
	}
	if len(out.Runs) != 1 || len(out.Runs[0].Stages) != 5 || len(out.ScheduledRetries) != 1 {
		t.Fatalf("unexpected snapshot: %+v", out)
	}
	stages := out.Runs[0].Stages
	retry := stages[3].Retry
	if retry == nil || retry.RiverJobID != "9007199254740993" || !retry.ScheduledAt.Equal(scheduledAt) ||
		retry.JobKind != "matching_apply_v1" || retry.Positions == nil || *retry.Positions != positions ||
		retry.Partial || retry.OperationID == nil || *retry.OperationID != operationID ||
		retry.RiverAttempt == nil || *retry.RiverAttempt != riverAttempt || retry.DeliveryReason != "http_status" ||
		retry.DeliveryHTTPStatus == nil || *retry.DeliveryHTTPStatus != httpStatus ||
		retry.DeliveryDiagnostic == nil || retry.DeliveryDiagnostic.Stage != "http_request" ||
		retry.DeliveryDiagnostic.Reference != "d1_00000000000000000000000000000000" {
		t.Fatalf("focused retry = %+v", retry)
	}
	partial := stages[4].Retry
	if partial == nil || !partial.Partial || partial.Positions != nil || partial.OperationID != nil ||
		partial.RiverAttempt != nil || partial.DeliveryReason != "reason_unknown" ||
		partial.DeliveryHTTPStatus != nil || partial.DeliveryDiagnostic != nil {
		t.Fatalf("partial retry = %+v", partial)
	}
	body := response.Body.String()
	if stages[1].Retry != nil || strings.Count(body, `"retry":`) != 2 || strings.Contains(body, "untrusted") ||
		strings.Count(body, `"positions":`) != 1 || strings.Count(body, `"operation_id":`) != 1 ||
		strings.Count(body, `"river_attempt":`) != 1 ||
		out.ScheduledRetries[0].JobID != jobID+2 || out.ScheduledRetries[0].DeliveryReason != "dependency_pending" ||
		!strings.Contains(body, `"job_id":9007199254740995`) {
		t.Fatalf("retry was inferred from workload, inferred from global data, or changed the detached contract: %s", body)
	}
}

type apiPipelineLimits struct {
	limits []service.PipelineQueueLimit
}

func (fixture apiPipelineLimits) PipelineQueueLimits() []service.PipelineQueueLimit {
	return fixture.limits
}

func newAPIPipeline(scanID uuid.UUID, providerOperationID uuid.UUID, finished *time.Time) *service.OperationsPipeline {
	return service.NewOperationsPipeline(
		&apiPipelineQueues{states: []persistence.PipelineQueueState{{
			Name: "provider-musicbrainz-public", Busy: 1, Ready: 2,
			Running: []persistence.PipelineQueueRunning{{
				Kind: "provider_fetch_v1", OperationID: &providerOperationID,
				OperationKind: "provider_release_lookup", OperationState: "queued",
			}},
		}}},
		&apiPipelineRuns{
			refs: []persistence.PipelineScanRunRef{{ScanID: scanID, Attempt: 1, Target: "/music"}},
			statuses: map[uuid.UUID]persistence.ScanPipelineStatus{
				scanID: {
					ScanPipelineAnalysisStatus: persistence.ScanPipelineAnalysisStatus{
						ScanFinishedAt: finished, Failed: 1,
					},
					Matching:    persistence.ScanPipelineStageStatus{Pending: 2, ManualRequired: 1},
					Publication: persistence.ScanPipelineStageStatus{TerminalErrors: 1, ManualRequired: 1},
					ArtworkFailures: []persistence.ScanPipelineArtworkFailure{{
						Reason: persistence.ScanPipelineAutomaticAlbumCoverUnavailable, ReleaseID: scanID,
					}},
					LyricsFailures: []persistence.ScanPipelineLyricsFailure{{
						Reason: persistence.ScanPipelineAutomaticAlbumLyricsUnavailable, ReleaseID: scanID,
					}},
					LyricsFailuresTruncated: true,
					ManualFailures: []persistence.ScanPipelinePublicationManualFailure{{
						Reason: persistence.ScanPipelineAutomaticAlbumManualSourceRequired, ReleaseID: scanID, PositionID: providerOperationID,
					}},
					FinishedAt: finished,
				},
			},
		},
		apiPipelineLimits{limits: []service.PipelineQueueLimit{
			{Name: "provider-musicbrainz-public", Limit: 1},
		}},
		func() (int, int) { return 2, 4 },
	)
}

func TestGetOperationsPipelineReturnsTheBoundedSnapshot(t *testing.T) {
	scanID, operationID, providerOperationID := uuid.New(), uuid.New(), uuid.New()
	finished := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	pipeline := newAPIPipeline(scanID, providerOperationID, &finished)
	router := chi.NewRouter()
	humaAPI := api.New(router)
	api.RegisterAll(humaAPI, api.Dependencies{
		OperationsPipeline: pipeline,
		Operations:         service.NewOperations(&transitionOperationsRepository{rows: map[uuid.UUID]*persistence.Operation{operationID: {ID: operationID, Kind: "scan_source", State: "running"}}}),
	})

	response := transitionRequest(t, router, http.MethodGet, "/operations/pipeline", "")
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if got := response.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q", got)
	}
	var body struct {
		Pools []struct {
			Name    string `json:"name"`
			Busy    int    `json:"busy"`
			Limit   int    `json:"limit"`
			Ready   int    `json:"ready"`
			Running []struct {
				Kind          string     `json:"kind"`
				OperationID   *uuid.UUID `json:"operation_id"`
				ProviderState string     `json:"provider_state"`
			} `json:"running"`
		} `json:"pools"`
		Subprocesses struct {
			Busy  int `json:"busy"`
			Limit int `json:"limit"`
		} `json:"subprocesses"`
		Runs []struct {
			ScanID     uuid.UUID                     `json:"scan_id"`
			Attempt    int                           `json:"attempt"`
			Target     string                        `json:"target"`
			FinishedAt *time.Time                    `json:"finished_at"`
			Stages     []api.OperationsPipelineStage `json:"stages"`
		} `json:"runs"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %q: %v", response.Body.String(), err)
	}
	if len(body.Pools) != 1 || body.Pools[0].Name != "provider-musicbrainz-public" ||
		body.Pools[0].Busy != 1 || body.Pools[0].Limit != 1 || body.Pools[0].Ready != 2 ||
		len(body.Pools[0].Running) != 1 || body.Pools[0].Running[0].ProviderState != "" ||
		body.Pools[0].Running[0].OperationID == nil || *body.Pools[0].Running[0].OperationID != providerOperationID {
		t.Fatalf("pools = %#v", body.Pools)
	}
	if body.Subprocesses.Busy != 2 || body.Subprocesses.Limit != 4 {
		t.Fatalf("subprocesses = %#v", body.Subprocesses)
	}
	if len(body.Runs) != 1 || body.Runs[0].ScanID != scanID || body.Runs[0].Target != "/music" ||
		body.Runs[0].FinishedAt == nil || len(body.Runs[0].Stages) != 5 {
		t.Fatalf("runs = %#v", body.Runs)
	}
	if strings.Contains(response.Body.String(), `"automatic_completed_at":`) ||
		strings.Contains(response.Body.String(), `"last_output_generated_at":`) {
		t.Fatalf("legacy finish without proof must not imply automatic completion or new output: %s", response.Body)
	}
	if body.Runs[0].Stages[0].Name != "scan" || body.Runs[0].Stages[0].Pending != 0 ||
		body.Runs[0].Stages[1].Name != "analysis" || body.Runs[0].Stages[1].Errors != 1 ||
		body.Runs[0].Stages[3].Name != "matching" || body.Runs[0].Stages[3].Manual != 1 {
		t.Fatalf("stages = %#v", body.Runs[0].Stages)
	}
	publication := body.Runs[0].Stages[4]
	if publication.Name != "publication" || publication.Errors != 1 || len(publication.ArtworkFailures) != 1 ||
		publication.ArtworkFailures[0] != (api.OperationsPipelineArtworkFailure{
			Reason: "automatic_album_cover_unavailable", ReleaseID: scanID,
		}) || len(body.Runs[0].Stages[3].ArtworkFailures) != 0 {
		t.Fatalf("publication artwork failure was not included exactly once: %+v", publication)
	}
	if len(publication.LyricsFailures) != 1 || !publication.LyricsFailuresTruncated ||
		publication.LyricsFailures[0] != (api.OperationsPipelineLyricsFailure{
			Reason: "automatic_album_lyrics_unavailable", ReleaseID: scanID,
		}) || len(body.Runs[0].Stages[3].LyricsFailures) != 0 {
		t.Fatalf("publication lyrics failure was not included exactly once: %+v", publication)
	}
	if publication.Manual != 1 || len(publication.ManualFailures) != 1 ||
		publication.ManualFailures[0] != (api.OperationsPipelineManualFailure{
			Reason: "automatic_album_manual_source_required", ReleaseID: scanID, PositionID: providerOperationID,
		}) || len(body.Runs[0].Stages[3].ManualFailures) != 0 {
		t.Fatalf("publication manual review lost its exact position: %+v", publication)
	}
	spec := humaAPI.OpenAPI()
	operation := spec.Paths["/operations/pipeline"].Get
	if operation == nil || operation.OperationID != "getOperationsPipeline" {
		t.Fatalf("OpenAPI operation = %#v", operation)
	}
}

func TestGetOperationsPipelineWithoutDependencyIsUnavailable(t *testing.T) {
	router := chi.NewRouter()
	humaAPI := api.New(router)
	api.RegisterAll(humaAPI, api.Dependencies{})
	response := transitionRequest(t, router, http.MethodGet, "/operations/pipeline", "")
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if got := response.Header().Get("Retry-After"); got != "" {
		t.Fatalf("unavailable dependency Retry-After = %q, want empty", got)
	}
}

func TestSharedOperationSSEMultiplexesIndependentChanges(t *testing.T) {
	id := uuid.New()
	operations := service.NewOperations(&operationRepositoryFixture{operations: map[uuid.UUID]*persistence.Operation{
		id: {ID: id, Kind: "install", State: "queued", Stage: "queued"},
	}})
	pipeline := service.NewOperationsPipeline(nil, nil, nil, nil)
	dataChanges := service.NewDataChanges()
	server := httptest.NewServer(api.HandlerWithDependencies(api.Dependencies{
		Operations: operations, OperationsPipeline: pipeline, DataChanges: dataChanges,
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/operations/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()

	type frame struct{ event, data string }
	frames := make(chan frame, 4)
	go func() {
		scanner := bufio.NewScanner(response.Body)
		event, data := "", ""
		for scanner.Scan() {
			line := scanner.Text()
			switch {
			case strings.HasPrefix(line, "event: "):
				event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				data = strings.TrimPrefix(line, "data: ")
			case line == "":
				select {
				case frames <- frame{event: event, data: data}:
				case <-ctx.Done():
					return
				}
				event, data = "", ""
			}
		}
	}()
	if err := operations.Running(ctx, id, "download"); err != nil {
		t.Fatal(err)
	}
	pipeline.Notify()
	releaseID := uuid.NewString()
	dataChanges.PublishNotification(`{"scope":"library-release","id":"` + releaseID + `"}`)

	seen := map[string]string{}
	deadline := time.After(2500 * time.Millisecond)
	for len(seen) < 3 {
		select {
		case got := <-frames:
			seen[got.event] = got.data
		case <-deadline:
			t.Fatalf("timed out waiting for the named events; got %#v", seen)
		}
	}
	if seen["operation-changed"] != "{}" || seen["pipeline-changed"] != "{}" {
		t.Fatalf("SSE frames = %#v", seen)
	}
	var change service.DataChange
	if err := json.Unmarshal([]byte(seen["data-changed"]), &change); err != nil {
		t.Fatalf("decode data-changed: %v", err)
	}
	if change != (service.DataChange{Scope: "library-release", ID: releaseID}) {
		t.Fatalf("data change = %#v", change)
	}
}
