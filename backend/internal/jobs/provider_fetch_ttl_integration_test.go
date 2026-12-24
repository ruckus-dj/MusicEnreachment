//go:build integration

package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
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
	"github.com/uptrace/bun"
)

// Exercise the persisted River job identity and production worker against a
// real database and an in-memory provider transport.
func TestProviderFetchWorkerDirectTTLPostgreSQL(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"artist", "release", "recording"} {
		t.Run(kind, func(t *testing.T) {
			db := testpostgres.OpenMigratedWithRiver(t)
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()
			const id = "11111111-1111-4111-8111-111111111111"
			var requests atomic.Int32
			var fail atomic.Bool
			transport := lookupRetryTransport(func(r *http.Request) (*http.Response, error) {
				requests.Add(1)
				if r.Method != http.MethodGet || r.URL.Path != "/ws/2/"+kind+"/"+id || r.URL.Query().Has("query") {
					t.Errorf("unexpected provider request: %s %s", r.Method, r.URL.String())
				}
				if fail.Load() {
					// Fail a dispatched refresh without repeating the HTTP backoff
					// already covered by TestNonDurableRetryBackoff.
					return nil, context.DeadlineExceeded
				}
				w := httptest.NewRecorder()
				w.Header().Set("Content-Type", "application/json")
				switch kind {
				case "artist":
					fmt.Fprintf(w, `{"id":%q,"name":"Fixture","sort-name":"Fixture","genres":[]}`, id)
				case "release":
					fmt.Fprintf(w, `{"id":%q,"title":"Fixture","media":[]}`, id)
				case "recording":
					fmt.Fprintf(w, `{"id":%q,"title":"Fixture","releases":[]}`, id)
				}
				return w.Result(), nil
			})
			repo := persistence.NewSetupManagerRepository(db)
			cache := persistence.NewProviderCacheRepository(db)
			registry := settings.New(persistence.NewSettingsRepository(db), nil)
			if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", "https://provider.invalid"); err != nil {
				t.Fatal(err)
			}
			fetch := service.NewProviderFetchService(registry, service.NewProviderFactory(registry, nil, nil, &http.Client{Transport: transport}, nil), cache)
			client, pool, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
				river.AddWorker(workers, NewProviderFetchWorker(fetch, nil))
			})
			if err != nil {
				t.Fatal(err)
			}
			defer pool.Close()
			fetch.WithDurableOperations(repo, client)
			worker := NewProviderFetchWorker(fetch, service.NewOperationsWithRiver(repo, client))
			deliver := func(op *persistence.Operation) *persistence.Operation {
				t.Helper()
				if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='running',attempt=1 WHERE id=?`, *op.RiverJobID); err != nil {
					t.Fatal(err)
				}
				err := worker.Work(ctx, &river.Job[service.ProviderFetchOperationArgs]{
					JobRow: &rivertype.JobRow{ID: *op.RiverJobID},
					Args:   service.ProviderFetchOperationArgs{OperationID: op.ID},
				})
				got, readErr := repo.GetOperation(ctx, op.ID)
				if readErr != nil {
					t.Fatal(readErr)
				}
				if err != nil && got.State != "failed" {
					t.Fatalf("worker error %v, operation %+v", err, got)
				}
				return got
			}
			initial, err := fetch.StartProviderOperation(ctx, kind+"_lookup", id, 0, 0, false)
			if err != nil {
				t.Fatal(err)
			}
			if got := deliver(initial); got.State != "succeeded" || requests.Load() != 1 {
				t.Fatalf("initial operation=%+v requests=%d", got, requests.Load())
			}
			if kind == "release" {
				localID, artistID := uuid.New(), uuid.New()
				if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
					if _, err := tx.ExecContext(ctx, `INSERT INTO local_artist(id,name) VALUES (?,'Artist')`, artistID); err != nil {
						return err
					}
					if _, err := tx.ExecContext(ctx, `INSERT INTO local_release(id,title) VALUES (?,'Fixture')`, localID); err != nil {
						return err
					}
					_, err := tx.ExecContext(ctx, `INSERT INTO release_artist(release_id,position,artist_id,name,name_join_phrase) VALUES (?,0,?,'Artist','')`, localID, artistID)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if _, err := db.ExecContext(ctx, testpostgres.BindingSQL("release", `SELECT provider_id,id,?,'manual',NULL FROM provider_release WHERE provider_key=? AND provider_id=?`), localID, id, *initial.ProviderID); err != nil {
					t.Fatal(err)
				}
				var beforeOps, beforeJobs, afterOps, afterJobs int
				if err := db.NewRaw(`SELECT count(*) FROM operation`).Scan(ctx, &beforeOps); err != nil {
					t.Fatal(err)
				}
				if err := db.NewRaw(`SELECT count(*) FROM river_job`).Scan(ctx, &beforeJobs); err != nil {
					t.Fatal(err)
				}
				op, err := fetch.StartMusicBrainzReleaseRefresh(ctx, localID, id)
				if !errors.Is(err, service.ErrMusicBrainzMetadataFresh) || op != nil {
					t.Fatalf("fresh bound release operation=%+v err=%v", op, err)
				}
				if err := db.NewRaw(`SELECT count(*) FROM operation`).Scan(ctx, &afterOps); err != nil {
					t.Fatal(err)
				}
				if err := db.NewRaw(`SELECT count(*) FROM river_job`).Scan(ctx, &afterJobs); err != nil {
					t.Fatal(err)
				}
				if beforeOps != afterOps || beforeJobs != afterJobs || requests.Load() != 1 {
					t.Fatalf("fresh bound release admitted work: operations %d->%d jobs %d->%d requests=%d", beforeOps, afterOps, beforeJobs, afterJobs, requests.Load())
				}
			}
			ttl := time.Duration(settings.DefaultMusicBrainzMetadataTTLHours) * time.Hour
			setChecked := func(checked time.Time) {
				t.Helper()
				if _, err := db.ExecContext(ctx, `UPDATE provider_source_entity SET last_successful_check_at=? WHERE provider_source_id=? AND entity_kind=? AND provider_key=?`, checked, *initial.ProviderSourceID, kind, id); err != nil {
					t.Fatal(err)
				}
			}
			type entity struct {
				Checked  time.Time       `bun:"last_successful_check_at"`
				Revision int64           `bun:"content_revision"`
				Fields   json.RawMessage `bun:"fields"`
			}
			readEntity := func() entity {
				t.Helper()
				var value entity
				if err := db.NewRaw(`SELECT last_successful_check_at,content_revision,fields FROM provider_source_entity WHERE provider_source_id=? AND entity_kind=? AND provider_key=?`, *initial.ProviderSourceID, kind, id).Scan(ctx, &value); err != nil {
					t.Fatal(err)
				}
				return value
			}
			admit := func() *persistence.Operation {
				t.Helper()
				op, err := fetch.PrepareOperation(ctx, kind+"_lookup", id, 0, 0, false)
				if err != nil {
					t.Fatal(err)
				}
				var intent map[string]any
				if err := json.Unmarshal(op.InputSnapshot, &intent); err != nil {
					t.Fatal(err)
				}
				intent["ttl_refresh"] = true
				op.InputSnapshot, err = json.Marshal(intent)
				if err != nil {
					t.Fatal(err)
				}
				result, err := repo.AdmitMusicBrainzTTL(ctx, op, client, service.ProviderFetchOperationArgs{OperationID: op.ID}, ttl, time.Now().UTC(), 4)
				if err != nil || result.Status != persistence.MusicBrainzTTLAdmitted {
					t.Fatalf("TTL admission=%+v err=%v", result, err)
				}
				return result.Operation
			}
			setChecked(time.Now().Add(-ttl - time.Hour))
			stale := admit()
			// A successful intervening check after admission makes delivery a no-op.
			setChecked(time.Now().UTC())
			beforeFresh := readEntity()
			if got := deliver(stale); got.State != "succeeded" || got.Stage != "provider_cache_fresh" || requests.Load() != 1 {
				t.Fatalf("fresh delivery=%+v requests=%d", got, requests.Load())
			}
			if after := readEntity(); !after.Checked.Equal(beforeFresh.Checked) || after.Revision != beforeFresh.Revision || string(after.Fields) != string(beforeFresh.Fields) {
				t.Fatalf("fresh delivery changed entity: before=%+v after=%+v", beforeFresh, after)
			}
			setChecked(time.Now().Add(-ttl - time.Hour))
			before := readEntity()
			due := admit()
			if got := deliver(due); got.State != "succeeded" || requests.Load() != 2 {
				t.Fatalf("due delivery=%+v requests=%d", got, requests.Load())
			}
			after := readEntity()
			if !after.Checked.After(before.Checked) || after.Revision != before.Revision || string(after.Fields) != string(before.Fields) {
				t.Fatalf("same payload changed content or failed to advance check: before=%+v after=%+v", before, after)
			}
			setChecked(time.Now().Add(-ttl - time.Hour))
			before = readEntity()
			failed := admit()
			fail.Store(true)
			if got := deliver(failed); got.State != "failed" || requests.Load() != 3 {
				t.Fatalf("failed delivery=%+v requests=%d", got, requests.Load())
			}
			after = readEntity()
			if !after.Checked.Equal(before.Checked) || after.Revision != before.Revision || string(after.Fields) != string(before.Fields) {
				t.Fatalf("failed delivery changed entity: before=%+v after=%+v", before, after)
			}
		})
	}
}
