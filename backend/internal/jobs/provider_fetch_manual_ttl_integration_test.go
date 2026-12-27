//go:build integration

package jobs

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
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

func TestManualReleaseAcquisitionAndTTLDoNotReuseOrdinaryWork(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	const mbid = "11111111-1111-4111-8111-111111111111"
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/ws/2/release/"+mbid {
			t.Errorf("unexpected request: %s", r.URL)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":%q,"title":"Fixture","media":[]}`, mbid)
	}))
	defer server.Close()
	repo := persistence.NewSetupManagerRepository(db)
	cache := persistence.NewProviderCacheRepository(db)
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL); err != nil {
		t.Fatal(err)
	}
	fetch := service.NewProviderFetchService(registry, service.NewProviderFactory(registry, nil, nil, server.Client(), nil), cache)
	client, pool, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, NewProviderFetchWorker(fetch, nil))
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	fetch.WithDurableOperations(repo, client)
	operations := service.NewOperationsWithRiver(repo, client)
	worker := NewProviderFetchWorker(fetch, operations)
	deliver := func(op *persistence.Operation) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='running',attempt=1 WHERE id=?`, *op.RiverJobID); err != nil {
			t.Fatal(err)
		}
		if err := worker.Work(ctx, &river.Job[service.ProviderFetchOperationArgs]{
			JobRow: &rivertype.JobRow{ID: *op.RiverJobID},
			Args:   service.ProviderFetchOperationArgs{OperationID: op.ID},
		}); err != nil {
			t.Fatal(err)
		}
		got, err := repo.GetOperation(ctx, op.ID)
		if err != nil || got.State != "succeeded" {
			if got != nil && got.SafeError != nil {
				t.Logf("safe error: %s", *got.SafeError)
			}
			t.Fatalf("delivery = %+v, %v", got, err)
		}
	}
	ordinary := func() *persistence.Operation {
		t.Helper()
		op, err := fetch.StartProviderOperation(ctx, "release_lookup", mbid, 0, 0, false)
		if err != nil {
			t.Fatal(err)
		}
		return op
	}
	initial := ordinary()
	deliver(initial)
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
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{testpostgres.BindingSQL("release", `SELECT provider_id,id,?,'manual',NULL FROM provider_release WHERE provider_key=? AND provider_id=?`), []any{localID, mbid, *initial.ProviderID}},
		{`UPDATE provider_source_entity SET content_revision=NULL,last_successful_check_at=NULL WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, []any{*initial.ProviderSourceID, mbid}},
		{`DELETE FROM provider_source_entity_change WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, []any{*initial.ProviderSourceID, mbid}},
	} {
		if _, err := db.ExecContext(ctx, q.sql, q.args...); err != nil {
			t.Fatal(err)
		}
	}
	pending := ordinary()
	missing, err := fetch.StartMusicBrainzReleaseRefresh(ctx, localID, mbid)
	if err != nil || missing.ID == pending.ID {
		t.Fatalf("missing admission=%+v err=%v", missing, err)
	}
	missingAgain, err := fetch.StartMusicBrainzReleaseRefresh(ctx, localID, mbid)
	if err != nil {
		t.Fatal(err)
	}
	deliver(pending)
	if requests.Load() != 1 {
		t.Fatalf("ordinary request did not reuse legacy raw cache: %d", requests.Load())
	}
	deliver(missing)
	if missingAgain.ID != missing.ID {
		deliver(missingAgain)
	}
	if requests.Load() != 2 {
		t.Fatalf("initial acquisition did not fetch: %d", requests.Load())
	}
	scope := persistence.MatchingCanonicalScope{ProviderSourceID: *initial.ProviderSourceID, ConfigurationIdentity: *initial.ProviderConfigurationIdentity}
	data, err := cache.ReadCanonicalMatchingData(ctx, scope, []persistence.MatchingCanonicalKey{{Kind: "release", MBID: mbid}}, nil)
	if err != nil || len(data.Missing) != 0 {
		t.Fatalf("canonical release missing after acquisition: %+v, %v", data, err)
	}
	if op, err := fetch.StartMusicBrainzReleaseRefresh(ctx, localID, mbid); op != nil || !errors.Is(err, service.ErrMusicBrainzMetadataFresh) {
		t.Fatalf("repeat acquisition=%+v err=%v", op, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_source_entity SET last_successful_check_at=? WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, time.Now().Add(-time.Duration(settings.DefaultMusicBrainzMetadataTTLHours+1)*time.Hour), *initial.ProviderSourceID, mbid); err != nil {
		t.Fatal(err)
	}
	pending = ordinary()
	due, err := fetch.StartMusicBrainzReleaseRefresh(ctx, localID, mbid)
	if err != nil || due.ID == pending.ID {
		t.Fatalf("due admission=%+v err=%v", due, err)
	}
	reused, err := fetch.StartMusicBrainzReleaseRefresh(ctx, localID, mbid)
	if err != nil || reused.ID != due.ID {
		t.Fatalf("TTL reuse=%+v err=%v", reused, err)
	}
	otherMBID := uuid.NewString()
	if _, err := db.ExecContext(ctx, testpostgres.RekeyProviderSQL("release", `provider_id=? AND provider_key=?`), otherMBID, *initial.ProviderID, mbid); err != nil {
		t.Fatal(err)
	}
	if _, err := fetch.StartMusicBrainzReleaseRefresh(ctx, localID, mbid); !errors.Is(err, persistence.ErrMusicBrainzReleaseBindingChanged) {
		t.Fatalf("stale binding reused active TTL: %v", err)
	}
	if _, err := db.ExecContext(ctx, testpostgres.RekeyProviderSQL("release", `provider_id=? AND provider_key=?`), mbid, *initial.ProviderID, otherMBID); err != nil {
		t.Fatal(err)
	}
	deliver(pending)
	deliver(due)
	if requests.Load() != 3 {
		t.Fatalf("due TTL did not fetch after ordinary reuse: %d", requests.Load())
	}
	forced, err := fetch.StartProviderOperation(ctx, "release_lookup", mbid, 0, 0, true)
	if err != nil {
		t.Fatal(err)
	}
	deliver(forced)
	if requests.Load() != 4 {
		t.Fatalf("explicit ordinary lookup did not fetch fresh release: %d", requests.Load())
	}
}

func TestRematchCandidateWorkerAcquiresExactRelease(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	id := uuid.New()
	var requests, status atomic.Int32
	status.Store(http.StatusOK)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/ws/2/release/"+id.String() {
			t.Errorf("unexpected request: %s", r.URL)
		}
		if status.Load() != http.StatusOK {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":%q,"title":"Fixture","media":[]}`, id)
	}))
	defer server.Close()
	repo := persistence.NewSetupManagerRepository(db)
	cache := persistence.NewProviderCacheRepository(db)
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL); err != nil {
		t.Fatal(err)
	}
	fetch := service.NewProviderFetchService(registry, service.NewProviderFactory(registry, nil, nil, server.Client(), nil), cache)
	scope, err := fetch.ResolveCurrentMusicBrainzSource(ctx)
	if err != nil {
		t.Fatal(err)
	}
	localID, oldMBID, oldReleaseID, artistID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		for _, step := range []struct {
			query string
			args  []any
		}{
			{`INSERT INTO local_artist(id,name) VALUES (?,'Artist')`, []any{artistID}},
			{`INSERT INTO local_release(id,title) VALUES (?,'Old')`, []any{localID}},
			{`INSERT INTO release_artist(release_id,position,artist_id,name,name_join_phrase) VALUES (?,0,?,'Artist','')`, []any{localID, artistID}},
			{`INSERT INTO provider_release(id,provider_id,provider_key,title) VALUES (?,?,?,'Old')`, []any{oldReleaseID, scope.ProviderID, oldMBID.String()}},
			{testpostgres.ManualBindingSQL("release", 1), []any{scope.ProviderID, oldReleaseID, localID}},
			{`INSERT INTO musicbrainz_lookup_issue(provider_source_id,configuration_identity,entity_kind,mbid,status,observed_at,generation,fetch_order) VALUES (?,?,'release',?,'not_found',now(),1,1)`, []any{scope.ID, scope.ConfigurationIdentity, oldMBID}},
		} {
			if _, err := tx.ExecContext(ctx, step.query, step.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	client, pool, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, NewProviderFetchWorker(fetch, nil))
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	fetch.WithDurableOperations(repo, client)
	worker := NewProviderFetchWorker(fetch, service.NewOperationsWithRiver(repo, client))
	ordinary, err := fetch.StartProviderOperation(ctx, "release_lookup", id.String(), 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	const callers = 8
	results := make([]*persistence.Operation, callers)
	errs := make([]error, callers)
	var wg sync.WaitGroup
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = fetch.StartMusicBrainzRematchCandidate(ctx, localID, oldMBID, id)
		}()
	}
	wg.Wait()
	for i, op := range results {
		if errs[i] != nil || op == nil || op.ID != results[0].ID || op.ID == ordinary.ID {
			t.Fatalf("candidate %d = %+v, %v", i, op, errs[i])
		}
	}
	rematch := service.NewLibraryReleaseRematch(persistence.NewLibraryRepository(db), fetch, registry)
	page := server.URL + "/release/" + id.String()
	lookup, err := rematch.Start(ctx, localID, oldMBID, nil, &page)
	if err != nil || lookup.TargetMBID != id || lookup.OperationID != results[0].ID || requests.Load() != 0 {
		t.Fatalf("configured URL did not reuse the exact candidate: %+v, requests=%d, err=%v", lookup, requests.Load(), err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM musicbrainz_lookup_issue WHERE provider_source_id=? AND entity_kind='release' AND mbid=?`, scope.ID, oldMBID); err != nil {
		t.Fatal(err)
	}
	if _, err := fetch.StartMusicBrainzRematchCandidate(ctx, localID, oldMBID, id); !errors.Is(err, persistence.ErrLibraryReleaseNotFound) {
		t.Fatalf("resolved issue reused active candidate: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO musicbrainz_lookup_issue(provider_source_id,configuration_identity,entity_kind,mbid,status,observed_at,generation,fetch_order) VALUES (?,?,'release',?,'not_found',now(),1,1)`, scope.ID, scope.ConfigurationIdentity, oldMBID); err != nil {
		t.Fatal(err)
	}
	if _, err := fetch.StartMusicBrainzRematchCandidate(ctx, uuid.New(), oldMBID, id); !errors.Is(err, persistence.ErrLibraryReleaseNotFound) {
		t.Fatalf("unbound release reused active candidate: %v", err)
	}
	deliver := func(op *persistence.Operation, want string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='running',attempt=1 WHERE id=?`, *op.RiverJobID); err != nil {
			t.Fatal(err)
		}
		if err := worker.Work(ctx, &river.Job[service.ProviderFetchOperationArgs]{
			JobRow: &rivertype.JobRow{ID: *op.RiverJobID},
			Args:   service.ProviderFetchOperationArgs{OperationID: op.ID},
		}); err != nil {
			t.Fatal(err)
		}
		got, err := repo.GetOperation(ctx, op.ID)
		if err != nil || got.State != want {
			t.Fatalf("delivery = %+v, %v; want %s", got, err, want)
		}
	}
	deliver(results[0], "succeeded")
	next, err := fetch.StartMusicBrainzRematchCandidate(ctx, localID, oldMBID, id)
	if err != nil {
		t.Fatal(err)
	}
	deliver(next, "succeeded")
	if requests.Load() != 1 {
		t.Fatalf("fresh candidate caused duplicate requests: %d", requests.Load())
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_source_entity SET last_successful_check_at=now()-interval '100 years' WHERE provider_source_id=? AND entity_kind='release' AND provider_key=?`, *next.ProviderSourceID, id.String()); err != nil {
		t.Fatal(err)
	}
	status.Store(http.StatusNotFound)
	next, err = fetch.StartMusicBrainzRematchCandidate(ctx, localID, oldMBID, id)
	if err != nil {
		t.Fatal(err)
	}
	deliver(next, "failed")
	issue, err := cache.GetMusicBrainzLookupIssue(ctx, *next.ProviderSourceID, *next.ProviderConfigurationIdentity, "release", id.String())
	if err != nil || issue == nil || issue.Status != persistence.MusicBrainzLookupNotFound || requests.Load() != 2 {
		t.Fatalf("not-found issue = %+v, %v; requests = %d", issue, err, requests.Load())
	}
}
