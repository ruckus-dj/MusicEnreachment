//go:build integration

package jobs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestCatalogEntityWorkerReplacesLegacyCachePostgreSQL(t *testing.T) {
	t.Parallel()
	const id = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	for _, kind := range []string{"release", "recording"} {
		t.Run(kind, func(t *testing.T) {
			db := testpostgres.OpenMigrated(t)
			ctx := t.Context()
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.URL.Path != "/ws/2/"+kind+"/"+id {
					t.Errorf("unexpected lookup path: %s", r.URL.Path)
				}
				w.Header().Set("Content-Type", "application/json")
				body := `{"id":"` + id + `","title":"New","artist-credit":[]`
				if kind == "release" {
					body += `,"media":[]`
				} else {
					body += `,"releases":[]`
				}
				_, _ = w.Write([]byte(body + `}`))
			}))
			defer server.Close()
			registry := settings.New(persistence.NewSettingsRepository(db), nil)
			if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL); err != nil {
				t.Fatal(err)
			}
			config, err := registry.GetMusicBrainzConfig(ctx)
			if err != nil {
				t.Fatal(err)
			}
			cache := persistence.NewProviderCacheRepository(db)
			source, err := cache.ResolveMusicBrainzSource(ctx, persistence.NormalizeMusicBrainzEndpoint(musicbrainz.APIEndpoint(server.URL)), config.Identity)
			if err != nil {
				t.Fatal(err)
			}
			key := kind + "-lookup:" + id
			if _, err := cache.BeginRefresh(ctx, source.ID, key, config.Identity); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `UPDATE provider_response_cache SET payload=?::jsonb, fetched_at=now()
				WHERE provider_source_id=? AND cache_key=?`, `{"id":"`+id+`","title":"Legacy"}`, source.ID, key); err != nil {
				t.Fatal(err)
			}
			fetch := service.NewProviderFetchService(registry, service.NewProviderFactory(registry, nil, nil, server.Client(), nil), cache)
			worker := NewProviderCatalogEntityWorker(fetch)
			args := persistence.MusicBrainzCatalogEntityArgs{SourceID: source.ID, ConfigurationIdentity: config.Identity, EntityKind: kind, MBID: id}
			wrong := args
			wrong.SourceID = uuid.New()
			if err := worker.Work(ctx, &river.Job[persistence.MusicBrainzCatalogEntityArgs]{Args: wrong}); !errors.Is(err, service.ErrCatalogEntityStale) {
				t.Fatalf("wrong source error = %v", err)
			}
			if calls.Load() != 0 {
				t.Fatal("wrong source performed HTTP")
			}
			if err := worker.Work(ctx, &river.Job[persistence.MusicBrainzCatalogEntityArgs]{Args: args}); err != nil {
				t.Fatal(err)
			}
			ready, err := cache.MusicBrainzCatalogEntityReady(ctx, source.ID, config.Identity, kind, id)
			if err != nil || !ready || calls.Load() != 1 {
				t.Fatalf("ready=%v calls=%d err=%v", ready, calls.Load(), err)
			}
			if kind == "release" {
				// Corrupt only the synthetic row. Even a matching wire response
				// must not certify missing evidence or start a retry loop.
				var fields, evidence string
				if err := db.NewRaw(`SELECT fields::text,field_evidence::text FROM provider_source_entity
					WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, source.ID, id).Scan(ctx, &fields, &evidence); err != nil {
					t.Fatal(err)
				}
				set := func(change string, params ...any) {
					t.Helper()
					if _, err := db.ExecContext(ctx, `UPDATE provider_source_entity SET `+change+`
						FROM (SELECT ?::jsonb AS f,?::jsonb AS e) original
						WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`,
						append(params, fields, evidence, source.ID, id)...); err != nil {
						t.Fatal(err)
					}
				}
				assertMissing := func(change string) {
					t.Helper()
					if ready, err := cache.MusicBrainzCatalogEntityReady(ctx, source.ID, config.Identity, kind, id); err != nil || ready {
						t.Fatalf("%s: ready=%v err=%v", change, ready, err)
					}
				}
				for _, marker := range []string{`null`, `[]`, `{"authority":"3","fetch_order":1}`, `{"authority":2,"fetch_order":1}`,
					`{"authority":3,"fetch_order":"1"}`, `{"authority":3,"fetch_order":0}`, `{"authority":3,"fetch_order":9223372036854775808}`} {
					set("field_evidence=jsonb_build_object('__tracks', ?::jsonb, 'media', ?::jsonb, 'normalized_tracks', ?::jsonb)", marker, marker, marker)
					assertMissing(marker)
				}
				for _, change := range []string{
					"fields=f-'media',field_evidence=e",
					"fields=f-'normalized_tracks'",
					`fields=f || '{"normalized_tracks":null}'`,
					`fields=f || '{"normalized_tracks":{}}'`,
					`fields=f,field_evidence=e || '{"media":null}'`,
					`field_evidence=e || '{"normalized_tracks":{"authority":3,"fetch_order":0}}'`,
				} {
					set(change)
					assertMissing(change)
				}
				if _, err := db.ExecContext(ctx, `DELETE FROM provider_musicbrainz_enrichment WHERE provider_source_id=? AND predecessor_mbid=?`, source.ID, id); err != nil {
					t.Fatal(err)
				}
				for _, change := range []string{"fields=f,field_evidence=e-'__tracks'", "fields=f,field_evidence=e-'media'"} {
					set(change)
					assertMissing(change)
					before := calls.Load()
					if err := worker.Work(ctx, &river.Job[persistence.MusicBrainzCatalogEntityArgs]{Args: args}); err != nil || calls.Load() != before+1 {
						t.Fatalf("%s: equal lookup calls=%d err=%v", change, calls.Load(), err)
					}
					assertMissing("equal lookup " + change)
					var intent bool
					if err := db.NewRaw(`SELECT EXISTS (SELECT 1 FROM provider_musicbrainz_enrichment WHERE provider_source_id=? AND predecessor_mbid=?)`,
						source.ID, id).Scan(ctx, &intent); err != nil || intent {
						t.Fatalf("%s: equal lookup intent=%v err=%v", change, intent, err)
					}
				}
				set("field_evidence=e")
			}
			before := calls.Load()
			if _, err := db.ExecContext(ctx, `DELETE FROM provider_response_cache WHERE provider_source_id=? AND cache_key=?`, source.ID, key); err != nil {
				t.Fatal(err)
			}
			if err := worker.Work(ctx, &river.Job[persistence.MusicBrainzCatalogEntityArgs]{Args: args}); err != nil || calls.Load() != before {
				t.Fatalf("repeat calls=%d err=%v", calls.Load(), err)
			}
			if kind != "recording" {
				return
			}
			// JSONB text extraction alone cannot distinguish "3" from numeric 3.
			for _, marker := range []string{`null`, `{"authority":"3","fetch_order":1}`, `{"authority":3,"fetch_order":9223372036854775808}`} {
				if _, err := db.ExecContext(ctx, `UPDATE provider_source_entity
					SET field_evidence=jsonb_set(field_evidence,'{__direct_recording_lookup}',?::jsonb)
					WHERE provider_source_id=? AND entity_kind=? AND provider_key=?`, marker, source.ID, kind, id); err != nil {
					t.Fatal(err)
				}
				ready, err = cache.MusicBrainzCatalogEntityReady(ctx, source.ID, config.Identity, kind, id)
				if err != nil || ready {
					t.Fatalf("recording marker %s: ready=%v err=%v", marker, ready, err)
				}
			}
		})
	}
}

func TestCatalogEntityWorkerFailureDiagnosticsPostgreSQL(t *testing.T) {
	t.Parallel()
	const (
		endpoint = "https://provider.invalid"
		private  = "untrusted upstream detail"
	)
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", endpoint); err != nil {
		t.Fatal(err)
	}
	config, err := registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cache := persistence.NewProviderCacheRepository(db)
	source, err := cache.ResolveMusicBrainzSource(ctx, musicbrainz.APIEndpoint(endpoint), config.Identity)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name        string
		status      int
		transport   error
		calls       int32
		reason      string
		httpStatus  int
		unavailable bool
	}{
		{name: "502 is terminal", status: http.StatusBadGateway, calls: 1, reason: "http_status", httpStatus: http.StatusBadGateway, unavailable: true},
		{name: "recording 401 then independent demand", status: http.StatusUnauthorized, calls: 1, reason: "http_status", httpStatus: http.StatusUnauthorized},
		{name: "HTTP deadline", transport: fmt.Errorf("%s: %w", private, context.DeadlineExceeded), calls: 1, reason: "http_deadline", unavailable: true},
		{name: "connection reset", transport: fmt.Errorf("%s: %w", private, syscall.ECONNRESET), calls: 1, reason: "network_error", unavailable: true},
		{name: "invalid response", status: http.StatusOK, calls: 1, reason: "invalid_response"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			mbid := uuid.NewString()
			valid := `{"id":"` + mbid + `","title":"Recording","artist-credit":[],"releases":[]}`
			var calls atomic.Int32
			client := &http.Client{Transport: lookupRetryTransport(func(*http.Request) (*http.Response, error) {
				status, body := http.StatusOK, valid
				if calls.Add(1) <= tt.calls {
					if tt.transport != nil {
						return nil, tt.transport
					}
					status, body = tt.status, private
				}
				return &http.Response{
					StatusCode: status,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(body)),
				}, nil
			})}
			worker := NewProviderCatalogEntityWorker(service.NewProviderFetchService(registry,
				service.NewProviderFactory(registry, nil, nil, client, nil), cache))
			job := &river.Job[persistence.MusicBrainzCatalogEntityArgs]{Args: persistence.MusicBrainzCatalogEntityArgs{
				SourceID: source.ID, ConfigurationIdentity: config.Identity, EntityKind: "recording", MBID: mbid,
			}}

			err := worker.Work(ctx, job)
			facts, safeErr := safeDeliveryError(ctx, err)
			if facts.Reason != tt.reason || facts.HTTPStatus != tt.httpStatus {
				t.Errorf("delivery diagnostic = %q, HTTP %d; want %q, HTTP %d", facts.Reason, facts.HTTPStatus, tt.reason, tt.httpStatus)
			}
			var cancel *river.JobCancelError
			var snooze *river.JobSnoozeError
			if err == nil || safeErr == nil || errors.As(safeErr, &cancel) != (tt.transport == nil) || errors.As(safeErr, &snooze) ||
				errors.Is(err, musicbrainz.ErrTemporarilyUnavailable) != tt.unavailable {
				t.Fatal("unexpected retry or availability classification")
			}
			if strings.Contains(err.Error(), private) || strings.Contains(safeErr.Error(), private) || strings.Contains(safeErr.Error(), endpoint) {
				t.Fatal("unexpected upstream details in delivery error")
			}
			if got := calls.Load(); got != tt.calls {
				t.Fatalf("first delivery made %d HTTP attempts; want %d", got, tt.calls)
			}
			// A terminal response only permits a new, independent obligation.
			if cancel != nil {
				job = &river.Job[persistence.MusicBrainzCatalogEntityArgs]{Args: job.Args}
			}
			if err := worker.Work(ctx, job); err != nil || calls.Load() != tt.calls+1 {
				t.Fatalf("second delivery: calls=%d, error=%v", calls.Load(), err)
			}
		})
	}
}
