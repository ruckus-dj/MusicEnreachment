//go:build integration

package jobs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestSettledProviderFailuresRetainExactDiagnosticPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	repository := persistence.NewSetupManagerRepository(db)
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	const endpoint = "https://private-provider.invalid"
	const secret = "private-upstream-body"
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", endpoint); err != nil {
		t.Fatal(err)
	}
	type fixture struct {
		operationID uuid.UUID
		status      int
		reason      string
		wantHTTP    int
		body        string
	}
	fixtures := map[string]fixture{}
	var artistRequests atomic.Int32
	transport := lookupRetryTransport(func(request *http.Request) (*http.Response, error) {
		if request.URL.Path == "/ws/2/artist/" {
			artistRequests.Add(1)
			return nil, fmt.Errorf("%s: %w", secret, context.DeadlineExceeded)
		}
		mbid := strings.TrimPrefix(request.URL.Path, "/ws/2/release/")
		tt, ok := fixtures[mbid]
		if !ok || tt.status == 0 {
			t.Errorf("unexpected provider request")
			return nil, errors.New(secret)
		}
		headers := http.Header{"Content-Type": {"application/json"}}
		if tt.status == http.StatusMovedPermanently {
			headers.Set("Location", "/ws/2/release/e6cb426f-5625-4137-9e4f-535a18a18da4")
		}
		return &http.Response{StatusCode: tt.status, Header: headers, Body: io.NopCloser(strings.NewReader(tt.body)), Request: request}, nil
	})
	factory := service.NewProviderFactory(registry, nil, nil, &http.Client{Transport: transport}, nil)
	fetch := service.NewProviderFetchService(registry, factory, persistence.NewProviderCacheRepository(db))
	worker := NewProviderFetchWorker(fetch, service.NewOperations(repository))
	client, listener, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, worker)
		river.AddWorker(workers, &terminalMatchingWakeWorker{})
	})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	fetch.WithDurableOperations(repository, client)
	repository.SetRiverInserter(client)
	worker.operations = service.NewOperationsWithRiver(repository, client)
	wantByJobID := map[int64]fixture{}
	for _, tt := range []fixture{
		{reason: "retry_window_expired"},
		{status: http.StatusServiceUnavailable, reason: "http_status", wantHTTP: http.StatusServiceUnavailable, body: secret},
		{status: http.StatusNotFound, reason: "provider_result_missing", wantHTTP: http.StatusNotFound, body: secret},
		{status: http.StatusMovedPermanently, reason: "provider_result_replaced", wantHTTP: http.StatusMovedPermanently, body: secret},
		{status: http.StatusOK, reason: "invalid_response", body: secret},
		{status: http.StatusOK, reason: "empty_response"},
	} {
		mbid := uuid.NewString()
		op, err := fetch.StartProviderOperation(ctx, "release_lookup", mbid, 0, 0, true)
		if err != nil || op.RiverJobID == nil {
			t.Fatalf("admit %s lookup: %v", tt.reason, err)
		}
		tt.operationID = op.ID
		fixtures[mbid], wantByJobID[*op.RiverJobID] = tt, tt
		if _, err := db.ExecContext(ctx, `UPDATE river_job SET max_attempts=1 WHERE id=?`, *op.RiverJobID); err != nil {
			t.Fatal(err)
		}
		if tt.status == 0 {
			if _, err := db.ExecContext(ctx, `UPDATE operation SET started_at=now()-interval '10 minutes' WHERE id=?`, op.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	// This deliberately records today's one-attempt terminal failure, not the
	// planned retry behavior. River has a budget greater than one.
	artist, err := fetch.StartProviderOperation(ctx, "artist_search", "Kultur Shock (USA)", 0, 10, false)
	if err != nil || artist.RiverJobID == nil {
		t.Fatalf("admit artist search: %v", err)
	}
	wantByJobID[*artist.RiverJobID] = fixture{operationID: artist.ID, reason: "http_deadline"}
	parent := uuid.New()
	parentJob, err := client.Insert(ctx, persistence.MatchingEvaluationWakeArgs{OperationID: parent}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO operation(id,kind,state,stage,input_snapshot,river_job_id)
		VALUES (?, 'matching_evaluation_v1', 'queued', 'queued', '{}'::jsonb, ?)`, parent, parentJob.Job.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO matching_run(id,operation_id,plan_admission_key,plan_digest,immutable_plan,
		grouping_revision,grouping_epoch,provider_source_id,provider_configuration_identity,policy_version,state)
		VALUES (?,?,?,?,'{}'::jsonb,0,0,?,?,'test','waiting_provider')`,
		parent, parent, parent.String(), make([]byte, 32), *artist.ProviderSourceID, *artist.ProviderConfigurationIdentity); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO matching_provider_dependency(parent_run_id,request_id,cache_key)
		VALUES (?,?,?)`, parent, artist.ID, *artist.ProviderCacheKey); err != nil {
		t.Fatal(err)
	}
	events, unsubscribe := client.Subscribe(river.EventKindJobCompleted, river.EventKindJobFailed)
	defer unsubscribe()
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer stopRiverClient(t, client)
	remaining := len(wantByJobID)
	for remaining > 0 {
		select {
		case event := <-events:
			tt, ok := wantByJobID[event.Job.ID]
			if !ok {
				continue
			}
			diagnostic, recorded := readDeliveryDiagnostic(event.Job, event.Job.Attempt)
			if event.Kind != river.EventKindJobCompleted || event.Job.State != rivertype.JobStateCompleted ||
				len(event.Job.Errors) != 0 || !recorded || !diagnostic.Failed || diagnostic.Attempt != 1 ||
				diagnostic.Reason != tt.reason || diagnostic.HTTPStatus != tt.wantHTTP {
				t.Fatalf("unexpected settlement for %s: %s (%+v), errors=%+v", tt.reason, event.Kind, diagnostic, event.Job.Errors)
			}
			if strings.Contains(string(event.Job.Metadata), secret) || strings.Contains(string(event.Job.Metadata), endpoint) {
				t.Fatalf("River kept an unsafe diagnostic for %s", tt.reason)
			}
			remaining--
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	job, err := client.JobGet(ctx, *artist.RiverJobID)
	if err != nil {
		t.Fatal(err)
	}
	diagnostic, recorded := readDeliveryDiagnostic(job, job.Attempt)
	if job.State != rivertype.JobStateCompleted || job.Attempt != 1 || job.MaxAttempts <= 1 ||
		len(job.Errors) != 0 || !recorded || !diagnostic.Failed || diagnostic.Attempt != 1 ||
		diagnostic.Reason != "http_deadline" || diagnostic.HTTPStatus != 0 || artistRequests.Load() != 1 ||
		strings.Contains(string(job.Metadata), secret) || strings.Contains(string(job.Metadata), endpoint) {
		t.Fatalf("artist persisted job=%+v diagnostic=%+v recorded=%v requests=%d", job, diagnostic, recorded, artistRequests.Load())
	}
	var outcome string
	var wakes int
	if err := db.NewRaw(`SELECT coalesce(terminal_outcome,'') FROM matching_provider_dependency
		WHERE parent_run_id=? AND request_id=?`, parent, artist.ID).Scan(ctx, &outcome); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT count(*) FROM matching_delivery WHERE run_id=?`, parent).Scan(ctx, &wakes); err != nil {
		t.Fatal(err)
	}
	if outcome != "failed" || wakes != 1 {
		t.Fatalf("artist dependency outcome=%q wakes=%d", outcome, wakes)
	}
	rows, _, _, err := repository.ListCurrentOperationsWithIssueCount(ctx, persistence.CurrentOperationsFilter{Status: "failed"})
	if err != nil || len(rows) != len(wantByJobID) {
		t.Fatalf("read failed provider lookups: got %d rows, err=%v", len(rows), err)
	}
	for _, row := range rows {
		if row.RiverJobID == nil {
			t.Fatalf("provider operation %s lost delivery ownership", row.ID)
		}
		tt, ok := wantByJobID[*row.RiverJobID]
		if !ok || row.ID != tt.operationID || row.DeliveryReason == nil || *row.DeliveryReason != tt.reason ||
			(tt.wantHTTP != 0) != (row.DeliveryHTTPStatus != nil) ||
			row.DeliveryHTTPStatus != nil && *row.DeliveryHTTPStatus != tt.wantHTTP {
			t.Fatalf("current operation lost %s diagnostic: %+v", tt.reason, row)
		}
		if row.SafeError == nil || strings.Contains(*row.SafeError, secret) || strings.Contains(*row.SafeError, endpoint) {
			t.Fatalf("unsafe provider failure for %s", tt.reason)
		}
		if row.ID == artist.ID && !strings.Contains(*row.SafeError, "timed out") {
			t.Fatalf("artist timeout safe error = %q", *row.SafeError)
		}
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, *artist.RiverJobID); err != nil {
		t.Fatal(err)
	}
	rows, _, _, err = repository.ListCurrentOperationsWithIssueCount(ctx, persistence.CurrentOperationsFilter{Status: "failed"})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.ID == artist.ID {
			if row.DeliveryReason == nil {
				t.Fatal("pruned artist delivery lost its failure reason")
			}
			if *row.DeliveryReason != "http_deadline" || row.DeliveryHTTPStatus != nil {
				t.Fatalf("pruned artist delivery retained reason=%q, HTTP status present=%v", *row.DeliveryReason, row.DeliveryHTTPStatus != nil)
			}
			return
		}
	}
	t.Fatal("pruning River removed the failed artist operation")
}
