//go:build integration

package jobs

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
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
	transport := lookupRetryTransport(func(request *http.Request) (*http.Response, error) {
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
	})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	fetch.WithDurableOperations(repository, client)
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
	events, unsubscribe := client.Subscribe(river.EventKindJobCompleted, river.EventKindJobFailed)
	defer unsubscribe()
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer stopRiverClient(t, client)
	for range wantByJobID {
		select {
		case event := <-events:
			tt, ok := wantByJobID[event.Job.ID]
			diagnostic, recorded := readDeliveryDiagnostic(event.Job)
			if !ok || event.Kind != river.EventKindJobCompleted || event.Job.State != rivertype.JobStateCompleted ||
				len(event.Job.Errors) != 0 || !recorded || !diagnostic.Failed || diagnostic.Attempt != 1 ||
				diagnostic.Reason != tt.reason || diagnostic.HTTPStatus != tt.wantHTTP {
				t.Fatalf("unexpected settlement for %s: %s (%+v)", tt.reason, event.Kind, diagnostic)
			}
			if strings.Contains(string(event.Job.Metadata), secret) || strings.Contains(string(event.Job.Metadata), endpoint) {
				t.Fatalf("River kept an unsafe diagnostic for %s", tt.reason)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	rows, _, err := repository.ListCurrentOperations(ctx, persistence.CurrentOperationsFilter{Status: "failed"})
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
	}
}
