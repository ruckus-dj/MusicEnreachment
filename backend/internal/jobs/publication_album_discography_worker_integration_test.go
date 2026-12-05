//go:build integration

package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/internal/testpostgres"
	"github.com/uptrace/bun"
)

type discographyIntegrationInserter struct {
	nextID int64
	calls  int
	args   []river.JobArgs
	opts   []*river.InsertOpts
}

func (inserter *discographyIntegrationInserter) InsertTx(_ context.Context, _ *sql.Tx, args river.JobArgs, options *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	inserter.calls++
	inserter.args = append(inserter.args, args)
	inserter.opts = append(inserter.opts, options)
	return &rivertype.JobInsertResult{Job: &rivertype.JobRow{ID: inserter.nextID + int64(inserter.calls-1)}}, nil
}

func insertAutomaticAlbumDiscographyRequest(t *testing.T, ctx context.Context, db *bun.DB, applyID uuid.UUID) uuid.UUID {
	t.Helper()
	delivery := uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		// The test owns no matching receipt chain; disable FK enforcement only
		// for this synthetic durable album request row.
		if _, err := tx.ExecContext(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO publication_automatic_album(apply_operation_id,album_delivery,output_epoch,release_id,scope)
			VALUES(?,?,?,?,'[{}]'::jsonb)`, applyID, delivery, uuid.New(), uuid.New()).Exec(ctx); err != nil {
			return err
		}
		_, err := tx.NewRaw(`INSERT INTO scan_pipeline_album(apply_operation_id,job_id) VALUES(?,1)`, applyID).Exec(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return delivery
}

func TestPublicationAlbumDiscographyWorkerProviderBlockAndResumePostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	repository := persistence.NewSetupManagerRepository(db)
	inserter := &discographyIntegrationInserter{nextID: 700}
	repository.SetRiverInserter(inserter)

	var blocked atomic.Bool
	var failSecond atomic.Bool
	var firstPages atomic.Int32
	blocked.Store(true)
	failSecond.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ws/2/artist/aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa" {
			if blocked.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","name":"Artist"}`))
			return
		}
		if r.URL.Path != "/ws/2/release/" {
			t.Errorf("unexpected MusicBrainz path: %s", r.URL.Path)
		}
		if blocked.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		if offset == 0 {
			firstPages.Add(1)
		} else if failSecond.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		releases := make([]string, 0)
		for i := offset; i < min(offset+100, 101); i++ {
			releases = append(releases, fmt.Sprintf(`{"id":"%08x-0000-4000-8000-000000000000","title":"Album"}`, i+1))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"release-count":101,"release-offset":%d,"releases":[%s]}`, offset, strings.Join(releases, ","))
	}))
	defer server.Close()
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL); err != nil {
		t.Fatal(err)
	}
	factory := service.NewProviderFactory(registry, nil, nil, &http.Client{Timeout: 3 * time.Second}, nil)
	cache := persistence.NewProviderCacheRepository(db)
	fetch := service.NewProviderFetchService(registry, factory, cache).WithDurableOperations(repository, inserter)

	applyID := uuid.New()
	delivery := insertAutomaticAlbumDiscographyRequest(t, ctx, db, applyID)
	artistID := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	if err := fetch.DeferArtistDiscography(ctx, applyID, delivery, artistID); err != nil {
		t.Fatal(err)
	}
	if inserter.calls != 1 || inserter.opts[0] == nil || inserter.opts[0].Queue != persistence.MusicBrainzFetchQueue {
		t.Fatalf("provider handoff = calls:%d opts:%+v", inserter.calls, inserter.opts)
	}
	discographyArgs, ok := inserter.args[0].(persistence.PublicationAlbumDiscographyArgs)
	if !ok || discographyArgs.Owner == uuid.Nil || discographyArgs.ApplyOperationID != applyID ||
		discographyArgs.AlbumDelivery != delivery {
		t.Fatalf("provider args = %#v", inserter.args[0])
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO operation(id,kind,state,stage,input_snapshot) VALUES (?,'matching_apply_v1','running','running','{}')`, applyID); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(discographyArgs)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO river_job(id,kind,args,state,attempt,attempted_at) VALUES (700,?,?::jsonb,'running',1,now())`, discographyArgs.Kind(), string(encoded)); err != nil {
		t.Fatal(err)
	}
	var pointer int64
	if err := db.NewRaw(`SELECT job_id FROM scan_pipeline_album WHERE apply_operation_id=?`, applyID).Scan(ctx, &pointer); err != nil {
		t.Fatal(err)
	}
	if pointer != 700 {
		t.Fatalf("scan pointer after provider handoff = %d, want 700", pointer)
	}
	// While the provider owns the album delivery, the album stage cannot read
	// or settle it.
	if request, err := repository.ReadPublicationAutoAlbumDelivery(ctx, applyID, delivery); !errors.Is(err, persistence.ErrPublicationAlbumDeliveryStale) || request != nil {
		t.Fatalf("provider-owned album read = %+v, %v; want stale", request, err)
	}
	if err := repository.CompletePublicationAutoAlbumDelivery(ctx, applyID, delivery, false); err != nil {
		t.Fatal(err)
	}
	var exists bool
	if err := db.NewRaw(`SELECT EXISTS(SELECT 1 FROM publication_automatic_album WHERE apply_operation_id=?)`, applyID).Scan(ctx, &exists); err != nil || !exists {
		t.Fatalf("provider-owned album was settled: exists=%v err=%v", exists, err)
	}
	if request, err := repository.ReadPublicationAutoAlbumDelivery(ctx, applyID, uuid.New()); !errors.Is(err, persistence.ErrPublicationAlbumDeliveryStale) || request != nil {
		t.Fatalf("replaced delivery read = %+v, %v; want stale", request, err)
	}

	worker := NewPublicationAlbumDiscographyWorker(fetch)
	job := &river.Job[persistence.PublicationAlbumDiscographyArgs]{
		JobRow: &rivertype.JobRow{ID: 700, Attempt: 1, MaxAttempts: 3},
		Args:   discographyArgs,
	}
	err = worker.Work(ctx, job)
	if !errors.Is(err, musicbrainz.ErrTemporarilyUnavailable) {
		t.Fatalf("blocked provider error = %v", err)
	}
	if inserter.calls != 1 {
		t.Fatalf("blocked provider resumed the album early: calls=%d", inserter.calls)
	}
	job.Attempt = 3
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET attempt=3 WHERE id=700`); err != nil {
		t.Fatal(err)
	}
	err = worker.Work(ctx, job)
	var snooze *river.JobSnoozeError
	if !errors.As(err, &snooze) {
		t.Fatalf("final transient attempt error = %v, want snooze", err)
	}
	if inserter.calls != 1 {
		t.Fatalf("final transient attempt resumed the album: calls=%d", inserter.calls)
	}

	blocked.Store(false)
	job.Attempt = 1
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET attempt=1 WHERE id=700`); err != nil {
		t.Fatal(err)
	}
	if err := worker.Work(ctx, job); !errors.Is(err, musicbrainz.ErrTemporarilyUnavailable) {
		t.Fatalf("partial traversal error = %v", err)
	}
	if firstPages.Load() != 1 {
		t.Fatalf("first page requests = %d", firstPages.Load())
	}
	failSecond.Store(false)
	job.Attempt = 2
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET attempt=2 WHERE id=700`); err != nil {
		t.Fatal(err)
	}
	if err := worker.Work(ctx, job); err != nil {
		t.Fatal(err)
	}
	if firstPages.Load() != 1 {
		t.Fatalf("retry fetched first page %d times", firstPages.Load())
	}
	if inserter.calls != 3 {
		t.Fatalf("card and resume insert calls = %d, want 3", inserter.calls)
	}
	if _, ok := inserter.args[1].(persistence.MusicBrainzArtistCardArgs); !ok {
		t.Fatalf("artist card args = %#v", inserter.args[1])
	}
	resume, ok := inserter.args[2].(persistence.PublicationAutoAlbumArgs)
	if !ok || resume.ApplyOperationID != applyID || resume.Delivery == uuid.Nil || resume.Delivery == delivery || resume.DiscographyFailure != "" {
		t.Fatalf("resume args = %#v", inserter.args[1])
	}
	if inserter.opts[2] == nil || inserter.opts[2].Queue != persistence.PublicationAutoAlbumQueue ||
		!inserter.opts[2].UniqueOpts.ByArgs {
		t.Fatalf("resume opts = %+v", inserter.opts[2])
	}
	if err := db.NewRaw(`SELECT job_id FROM scan_pipeline_album WHERE apply_operation_id=?`, applyID).Scan(ctx, &pointer); err != nil {
		t.Fatal(err)
	}
	if pointer != 702 {
		t.Fatalf("scan pointer after resume = %d, want 702", pointer)
	}
	if request, err := repository.ReadPublicationAutoAlbumDelivery(ctx, applyID, delivery); !errors.Is(err, persistence.ErrPublicationAlbumDeliveryStale) || request != nil {
		t.Fatalf("stale predecessor read = %+v, %v; want stale", request, err)
	}
	if request, err := repository.ReadPublicationAutoAlbumDelivery(ctx, applyID, resume.Delivery); err != nil || request != nil {
		t.Fatalf("ineligible current delivery read = %+v, %v; want nil", request, err)
	}
	var owner *uuid.UUID
	if err := db.NewRaw(`SELECT discography_owner FROM publication_automatic_album WHERE apply_operation_id=?`, applyID).Scan(ctx, &owner); err != nil {
		t.Fatal(err)
	}
	if owner != nil {
		t.Fatalf("provider owner was not cleared: %s", *owner)
	}
	config, err := registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	source, err := cache.ResolveMusicBrainzSource(ctx, persistence.NormalizeMusicBrainzEndpoint(musicbrainz.APIEndpoint(config.BaseURL)), config.Identity)
	if err != nil {
		t.Fatal(err)
	}
	if complete, err := cache.IsArtistDiscographyComplete(ctx, source.ID, config.Identity, artistID); err != nil || !complete {
		t.Fatalf("discography completion = %v, %v", complete, err)
	}
	// A stale provider delivery cannot insert a second resume.
	if err := worker.Work(ctx, job); err != nil {
		t.Fatal(err)
	}
	if inserter.calls != 3 {
		t.Fatalf("stale delivery inserted a job: calls=%d", inserter.calls)
	}
}

func TestPublicationAlbumDiscographyWorkerReplansChangedConfigurationPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	repository := persistence.NewSetupManagerRepository(db)
	inserter := &discographyIntegrationInserter{nextID: 800}
	repository.SetRiverInserter(inserter)

	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"release-count":0,"release-offset":0,"releases":[]}`))
	}))
	defer server.Close()
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", server.URL); err != nil {
		t.Fatal(err)
	}
	factory := service.NewProviderFactory(registry, nil, nil, &http.Client{Timeout: 3 * time.Second}, nil)
	fetch := service.NewProviderFetchService(registry, factory, persistence.NewProviderCacheRepository(db)).
		WithDurableOperations(repository, inserter)

	applyID := uuid.New()
	delivery := insertAutomaticAlbumDiscographyRequest(t, ctx, db, applyID)
	artistID := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	if err := fetch.DeferArtistDiscography(ctx, applyID, delivery, artistID); err != nil {
		t.Fatal(err)
	}
	args := inserter.args[0].(persistence.PublicationAlbumDiscographyArgs)
	if _, err := db.ExecContext(ctx, `INSERT INTO operation(id,kind,state,stage,input_snapshot) VALUES (?,'matching_apply_v1','running','running','{}')`, applyID); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO river_job(id,kind,args,state,attempt,attempted_at) VALUES (800,?,?::jsonb,'running',1,now())`, args.Kind(), string(encoded)); err != nil {
		t.Fatal(err)
	}
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", "http://127.0.0.1:59999"); err != nil {
		t.Fatal(err)
	}
	worker := NewPublicationAlbumDiscographyWorker(fetch)
	job := &river.Job[persistence.PublicationAlbumDiscographyArgs]{
		JobRow: &rivertype.JobRow{ID: 800, Attempt: 1, MaxAttempts: 3},
		Args:   args,
	}
	if err := worker.Work(ctx, job); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 0 {
		t.Fatalf("changed configuration performed provider requests: %d", requests.Load())
	}
	if inserter.calls != 2 {
		t.Fatalf("replan insert calls = %d, want 2", inserter.calls)
	}
	resume := inserter.args[1].(persistence.PublicationAutoAlbumArgs)
	if resume.ApplyOperationID != applyID || resume.DiscographyFailure != "" || resume.Delivery == uuid.Nil || resume.Delivery == delivery {
		t.Fatalf("replan args = %#v", resume)
	}
}
