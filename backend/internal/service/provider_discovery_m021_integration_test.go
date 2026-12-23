//go:build integration

package service_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/jobs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/jobfixture"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

// This fixture registers the same owner rows that picker admission creates,
// without relying on the much larger incoming-library analysis fixture.
func TestProviderDiscoveryM021OwnedSearchPostgreSQL(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		t.Run(fmt.Sprintf("reverse=%t", reverse), func(t *testing.T) {
			db := testpostgres.OpenMigratedWithRiver(t)
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()
			var requests atomic.Int32
			var onThirdRequest func() error
			fenceErrors := make(chan error, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := requests.Add(1)
				if r.URL.Path != "/ws/2/artist/" || r.URL.Query().Get("query") != "artist" {
					t.Errorf("unexpected provider URL: %s", r.URL)
				}
				if n == 3 {
					fenceErrors <- onThirdRequest()
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"created":"2026-01-02T03:04:05Z","count":1,"offset":0,"artists":[{"id":"%08d-aaaa-4aaa-8aaa-aaaaaaaaaaaa","name":"Artist %d","sort-name":"Artist %d","type":"Person","score":100}]}`, n, n, n)
			}))
			defer server.Close()
			repo := persistence.NewSetupManagerRepository(db)
			cache := persistence.NewProviderCacheRepository(db)
			registry := settings.New(persistence.NewSettingsRepository(db), nil)
			if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL); err != nil {
				t.Fatal(err)
			}
			fetch := service.NewProviderFetchService(registry, service.NewProviderFactory(registry, nil, nil, server.Client(), nil), cache)
			client, pool, err := jobfixture.PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
				river.AddWorker(workers, jobs.NewProviderFetchWorker(fetch, nil))
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(pool.Close)
			fetch.WithDurableOperations(repo, client)
			operations := service.NewOperationsWithRiver(repo, client)
			var ops [2]*persistence.Operation
			var groups [2]uuid.UUID
			for i := range ops {
				groups[i] = uuid.New()
				op, err := fetch.PrepareOperation(ctx, "artist_search", "artist", 0, 1, false)
				if err != nil {
					t.Fatal(err)
				}
				if err := repo.CreateOperationAndEnqueue(ctx, op, client, service.ProviderFetchOperationArgs{OperationID: op.ID}, nil); err != nil {
					t.Fatal(err)
				}
				digest := sha256.Sum256([]byte("artist"))
				if _, err := db.NewRaw(`INSERT INTO manual_picker_search
					(request_id,group_id,operation_id,search_kind,canonical_digest,query_text,page_offset,page_limit,provider_source_id,configuration_identity,cache_key)
					VALUES (?,?,?,'artist_search',?,'artist',0,1,?,?,?)`,
					uuid.New(), groups[i], op.ID, digest[:], *op.ProviderSourceID, *op.ProviderConfigurationIdentity, *op.ProviderCacheKey).Exec(ctx); err != nil {
					t.Fatal(err)
				}
				if _, err := db.NewRaw(`UPDATE river_job SET state='running',attempt=1 WHERE id=?`, *op.RiverJobID).Exec(ctx); err != nil {
					t.Fatal(err)
				}
				ops[i] = op
			}
			order := [2]int{0, 1}
			var originalReceipt *persistence.ManualPickerSearchResult
			if reverse {
				order = [2]int{1, 0}
			}
			for step, i := range order {
				if err := fetch.ExecuteDurableOperation(ctx, operations, ops[i].ID, *ops[i].RiverJobID); err != nil {
					t.Fatalf("delivery %d: %v", i, err)
				}
				op, err := repo.GetOperation(ctx, ops[i].ID)
				if err != nil || op.State != "succeeded" {
					t.Fatalf("delivery %d: operation=%+v err=%v", i, op, err)
				}
				result, err := repo.GetManualPickerSearchResult(ctx, groups[i], ops[i].ID)
				if err != nil || result == nil {
					t.Fatalf("delivery %d: result=%+v err=%v", i, result, err)
				}
				var payload struct {
					Artists []struct {
						Name string `json:"name"`
					} `json:"artists"`
				}
				if err := json.Unmarshal(result.Payload, &payload); err != nil || len(payload.Artists) != 1 || payload.Artists[0].Name != fmt.Sprintf("Artist %d", step+1) {
					t.Fatalf("delivery %d: payload=%s err=%v", i, result.Payload, err)
				}
				if i == 0 {
					originalReceipt = result
				}
			}
			var count int
			if err := db.NewRaw(`SELECT count(*) FROM provider_response_cache WHERE provider_source_id=? AND cache_key=?`, *ops[0].ProviderSourceID, *ops[0].ProviderCacheKey).Scan(ctx, &count); err != nil || count != 0 {
				t.Fatalf("shared search cache rows=%d err=%v; want none", count, err)
			}
			// Simulate redelivery after acceptance but before terminal transition.
			if _, err := db.NewRaw(`UPDATE operation SET state='running',finished_at=NULL,provider_delivery_claimed_at=NULL WHERE id=?`, ops[0].ID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			if err := fetch.ExecuteDurableOperation(ctx, operations, ops[0].ID, *ops[0].RiverJobID); err != nil {
				t.Fatalf("replay: %v", err)
			}
			if requests.Load() != 2 {
				t.Fatalf("HTTP requests=%d; want two, including no replay request", requests.Load())
			}
			replayed, err := repo.GetManualPickerSearchResult(ctx, groups[0], ops[0].ID)
			if err != nil || replayed == nil || replayed.PayloadSHA256 != originalReceipt.PayloadSHA256 ||
				string(replayed.Payload) != string(originalReceipt.Payload) {
				t.Fatalf("replay changed the saved manual picker receipt: result=%+v err=%v", replayed, err)
			}
			// Change configuration after the request starts but before its
			// response is accepted, exercising the transactional config fence.
			fenced, err := fetch.PrepareOperation(ctx, "artist_search", "artist", 0, 1, false)
			if err != nil {
				t.Fatal(err)
			}
			if err := repo.CreateOperationAndEnqueue(ctx, fenced, client, service.ProviderFetchOperationArgs{OperationID: fenced.ID}, nil); err != nil {
				t.Fatal(err)
			}
			fencedGroup := uuid.New()
			digest := sha256.Sum256([]byte("artist"))
			if _, err := db.NewRaw(`INSERT INTO manual_picker_search
				(request_id,group_id,operation_id,search_kind,canonical_digest,query_text,page_offset,page_limit,provider_source_id,configuration_identity,cache_key)
				VALUES (?,?,?,'artist_search',?,'artist',0,1,?,?,?)`,
				uuid.New(), fencedGroup, fenced.ID, digest[:], *fenced.ProviderSourceID, *fenced.ProviderConfigurationIdentity, *fenced.ProviderCacheKey).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := db.NewRaw(`UPDATE river_job SET state='running',attempt=1 WHERE id=?`, *fenced.RiverJobID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			onThirdRequest = func() error { return registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL+"/changed") }
			executionErr := fetch.ExecuteDurableOperation(ctx, operations, fenced.ID, *fenced.RiverJobID)
			if requests.Load() != 3 {
				t.Fatalf("fenced delivery did not reach provider: requests=%d err=%v", requests.Load(), executionErr)
			}
			if err := <-fenceErrors; err != nil {
				t.Fatalf("change configuration in provider response: %v", err)
			}
			result, err := repo.GetManualPickerSearchResult(ctx, fencedGroup, fenced.ID)
			if err != nil || result != nil {
				t.Fatalf("fenced result=%+v err=%v; want invisible", result, err)
			}
			if err := db.NewRaw(`SELECT count(*) FROM manual_picker_search_result JOIN manual_picker_search USING(request_id) WHERE operation_id=?`, fenced.ID).Scan(ctx, &count); err != nil || count != 0 {
				t.Fatalf("fenced owned result rows=%d err=%v; want none", count, err)
			}
		})
	}
}
