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
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/applemusic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/coverart"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/mediacache"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestReleaseArtworkSharesAndPromotesOneDeliveryAheadOfSweep(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	photoStarted := make(chan pipelineDelivery, 3)
	coverStarted := make(chan string, 3)
	releasePhotos := make(chan struct{})
	releaseCovers := make(chan struct{})
	client, listener, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, &pipelineQueueProbe[service.LibraryArtistPhotoArgs]{started: photoStarted, release: releasePhotos})
		river.AddWorker(workers, river.WorkFunc(func(ctx context.Context, job *river.Job[service.LibraryEditionArtworkArgs]) error {
			coverStarted <- job.Args.ReleaseMBID
			select {
			case <-releaseCovers:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}))
	})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	scheduler := service.NewReleaseArtworkScheduler(persistence.NewLibraryRepository(db), client)
	backlog, active := uuid.NewString(), uuid.NewString()
	for _, mbid := range []string{backlog, active} {
		if err := scheduler.EnqueueEdition(ctx, mbid); err != nil {
			t.Fatal(err)
		}
	}
	type delivery struct {
		ID       int64
		Priority int
		State    rivertype.JobState
	}
	find := func(mbid string) delivery {
		t.Helper()
		var rows []delivery
		if err := db.NewRaw(`SELECT id, priority, state FROM river_job WHERE queue=? AND args->>'release_mbid'=?`,
			service.LibraryReleaseCoversQueue, mbid).Scan(ctx, &rows); err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 {
			t.Fatalf("edition %s has %d jobs, want exactly one", mbid, len(rows))
		}
		return rows[0]
	}
	original := find(active)
	if regular := find(backlog); original.ID <= regular.ID || original.Priority <= 1 {
		t.Fatalf("active work must start as a newer backlog job: active=%+v backlog=%+v", original, regular)
	}

	const attempts = 16
	start := make(chan struct{})
	results := make(chan error, attempts)
	for i := range attempts {
		go func() {
			<-start
			if i%2 == 0 {
				results <- scheduler.EnqueueEdition(ctx, active)
			} else {
				results <- scheduler.RequestEdition(ctx, strings.ToUpper(active))
			}
		}()
	}
	close(start)
	for range attempts {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if promoted := find(active); promoted.ID != original.ID || promoted.Priority != 1 {
		t.Fatalf("active edition did not promote the same queued job: original=%+v now=%+v", original, promoted)
	}

	for range 3 {
		if _, err := client.Insert(ctx, service.LibraryArtistPhotoArgs{ArtistID: uuid.New(), ArtistMBID: uuid.NewString()},
			&river.InsertOpts{Queue: service.LibraryArtistPhotoQueue}); err != nil {
			t.Fatal(err)
		}
	}
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer stopRiverClient(t, client)
	defer close(releasePhotos)
	defer close(releaseCovers)

	select {
	case <-photoStarted:
	case <-ctx.Done():
		t.Fatal("photo pool never filled")
	}
	select {
	case mbid := <-coverStarted:
		if mbid != active {
			t.Fatalf("first cover = %s, want promoted edition %s", mbid, active)
		}
	case <-ctx.Done():
		t.Fatal("cover did not start while the photo pool was full")
	}
	if err := scheduler.RequestEdition(ctx, active); err != nil {
		t.Fatal(err)
	}
	if running := find(active); running.ID != original.ID || running.State != rivertype.JobStateRunning {
		t.Fatalf("another request did not reuse the running delivery: %+v", running)
	}
	if waiting := find(backlog); waiting.State != rivertype.JobStateAvailable {
		t.Fatalf("regular work should still be queued while the active cover runs: %+v", waiting)
	}
}

func TestReleaseArtworkPromotionPreservesRetrySchedule(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := t.Context()
	client, listener, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, &ttlDiscardWorker{})
		river.AddWorker(workers, river.WorkFunc(func(context.Context, *river.Job[service.LibraryEditionArtworkArgs]) error {
			return nil
		}))
	})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	scheduler := service.NewReleaseArtworkScheduler(persistence.NewLibraryRepository(db), client)
	mbid := uuid.NewString()
	if err := scheduler.EnqueueEdition(ctx, mbid); err != nil {
		t.Fatal(err)
	}
	var jobID int64
	var scheduledAt time.Time
	if err := db.NewRaw(`UPDATE river_job SET state='retryable', attempt=1, scheduled_at=now()+interval '1 hour'
		WHERE queue=? AND args->>'release_mbid'=?
		RETURNING id, scheduled_at`, service.LibraryReleaseCoversQueue, mbid).Scan(ctx, &jobID, &scheduledAt); err != nil {
		t.Fatal(err)
	}
	if err := scheduler.RequestEdition(ctx, mbid); err != nil {
		t.Fatal(err)
	}
	job, err := client.JobGet(ctx, jobID)
	if err != nil {
		t.Fatal(err)
	}
	if job.State != rivertype.JobStateRetryable || job.Attempt != 1 || job.Priority != 1 || !job.ScheduledAt.Equal(scheduledAt) {
		t.Fatalf("promotion changed retry schedule or failed to raise priority: %+v (original scheduled_at=%s)", job, scheduledAt)
	}
	var jobs int
	if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE queue=? AND args->>'release_mbid'=?`,
		service.LibraryReleaseCoversQueue, mbid).Scan(ctx, &jobs); err != nil {
		t.Fatal(err)
	}
	if jobs != 1 {
		t.Fatalf("retryable edition created %d deliveries, want one", jobs)
	}

	// Both ACK orders need real River uniqueness and the same transaction
	// fences used by the workers. No scheduler or provider clock is needed.
	registry := settings.New(persistence.NewSettingsRepository(db), nil)
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", "https://provider.invalid"); err != nil {
		t.Fatal(err)
	}
	setup := persistence.NewSetupManagerRepository(db)
	setup.SetRiverInserter(client)
	library := persistence.NewLibraryRepository(db)
	for _, tc := range []struct {
		name      string
		caaFirst  bool
		frontOnly bool
		status    int
		archive   int
	}{
		{"CAA absence before lookup and lost ACK", true, false, 200, 404},
		{"CAA error before lookup and lost ACK", true, true, 200, 503},
		{"CAA error survives ordinary gallery completion", true, false, 200, 503},
		{"Apple first and terminal HTTP refusal", false, true, 401, 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := uuid.NewString()
			withGallery := !tc.frontOnly && tc.archive == 503
			if withGallery {
				// The provider_local_release binding makes the gallery eligible.
				// Listing and completion both rewrite the front's physical row.
				seedGalleryEligibleEdition(t, ctx, db, id)
			}
			policy, err := registry.GetMediaPolicy(ctx)
			if err != nil {
				t.Fatal(err)
			}
			policy.Covers = []string{"apple_music", "caa"}
			if tc.caaFirst {
				policy.Covers = []string{"caa", "apple_music"}
			}
			if err := registry.SetMediaPolicy(ctx, policy); err != nil {
				t.Fatal(err)
			}
			var requests, fronts, listings int
			transport := lookupRetryTransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path != "/ws/2/release/"+id || requests != 0 {
					t.Fatalf("unexpected provider request %s", req.URL.Path)
				}
				requests++
				return &http.Response{StatusCode: tc.status, Header: http.Header{"Content-Type": {"application/json"}},
					Body: io.NopCloser(strings.NewReader(`{"id":"` + id + `","title":"Test","media":[],"relations":[]}`))}, nil
			})
			fetch := service.NewProviderFetchService(registry,
				service.NewProviderFactory(registry, nil, nil, &http.Client{Transport: transport}, nil),
				persistence.NewProviderCacheRepository(db)).WithDurableOperations(setup, client)
			archive := testArchiveTransport(func(req *http.Request) (*http.Response, error) {
				if strings.HasSuffix(req.URL.Path, "/front") {
					fronts++
					return &http.Response{StatusCode: tc.archive, Header: make(http.Header), Body: http.NoBody, Request: req}, nil
				}
				listings++
				return &http.Response{StatusCode: 404, Header: make(http.Header), Body: http.NoBody, Request: req}, nil
			})
			art := service.NewProviderArtwork(library, coverart.NewClient(&http.Client{Transport: archive}), nil).
				WithAppleMusic(fetch, applemusic.NewClient(&http.Client{Transport: transport})).
				WithCoverPolicy(registry, mediacache.New(persistence.NewProviderCacheRepository(db), registry.GetMediaPolicy))
			args := service.LibraryEditionArtworkArgs{ReleaseMBID: id, FrontOnly: tc.frontOnly}
			if err := library.EnqueueReleaseArtwork(ctx, client, args, persistence.ReleaseArtworkInsertOpts(4)); err != nil {
				t.Fatal(err)
			}
			claim := func(attempt int) (*rivertype.JobRow, context.Context) {
				t.Helper()
				var key int64
				if err := db.NewRaw(`UPDATE river_job SET state='running',attempt=?,attempted_at=clock_timestamp()
					WHERE queue=? AND args->>'release_mbid'=? AND state='available' RETURNING id`,
					attempt, persistence.LibraryReleaseCoversQueue, id).Scan(ctx, &key); err != nil {
					t.Fatal(err)
				}
				row, err := client.JobGet(ctx, key)
				if err != nil {
					t.Fatal(err)
				}
				work, err := WithMusicBrainzDelivery(ctx, db, client, row)
				if err != nil {
					t.Fatal(err)
				}
				return row, work
			}
			first, work := claim(2)
			run := func(row *rivertype.JobRow, work context.Context) error {
				return NewLibraryEditionArtworkWorker(art).Work(work, &river.Job[service.LibraryEditionArtworkArgs]{JobRow: row, Args: args})
			}
			if err := run(first, work); !errors.Is(err, persistence.ErrMediaHandoff) || !persistence.MediaTransferred(work) ||
				requests != 0 || (fronts == 1) != tc.caaFirst {
				t.Fatalf("handoff: %v, front=%d provider=%d", err, fronts, requests)
			}
			if _, err := WithMusicBrainzDelivery(ctx, db, client, first); !errors.Is(err, persistence.ErrMediaHandoff) {
				t.Fatalf("duplicate owner ran: %v", err)
			}
			var operation uuid.UUID
			var providerID int64
			if err := db.NewRaw(`SELECT o.id,o.river_job_id FROM library_artwork_delivery d JOIN operation o
				ON o.id=d.mb_operation_id AND o.attempt=d.mb_attempt WHERE d.river_job_id=? AND NOT d.front_attempted
				AND d.mb_checkpoint->>'stage'='waiting'`, first.ID).Scan(ctx, &operation, &providerID); err != nil {
				t.Fatal(err)
			}
			lose := func() {
				t.Helper()
				if _, err := db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, first.ID); err != nil {
					t.Fatal(err)
				}
				if err := library.RecoverLibraryArtworkDeliveries(ctx, first.ID, client); err != nil {
					t.Fatal(err)
				}
			}
			if tc.caaFirst {
				lose()
			}
			if err := library.EnqueueReleaseArtwork(ctx, client, args, persistence.ReleaseArtworkInsertOpts(1)); err != nil {
				t.Fatal(err)
			}
			assertWaiting := func() {
				t.Helper()
				var extra int
				if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE queue=? AND args->>'release_mbid'=? AND id<>?`,
					first.Queue, id, first.ID).Scan(ctx, &extra); err != nil || extra != 0 {
					t.Fatalf("premature successor: %d, %v", extra, err)
				}
			}
			assertWaiting()
			providerRow, err := client.JobGet(ctx, providerID)
			if err != nil || providerRow.Queue != persistence.MusicBrainzFetchQueue {
				t.Fatalf("lookup owner: %v", err)
			}
			providerJob := &river.Job[service.ProviderFetchOperationArgs]{JobRow: providerRow, Args: service.ProviderFetchOperationArgs{OperationID: operation}}
			worker := NewProviderFetchWorker(fetch, service.NewOperationsWithRiver(setup, client))
			if err := runProviderDelivery(t, ctx, db, client, worker, providerJob); err != nil && tc.status == 200 {
				t.Fatal(err)
			}
			if !tc.caaFirst {
				assertWaiting()
				lose()
			}
			if err := library.RecoverLibraryArtworkDeliveries(ctx, first.ID, client); err != nil {
				t.Fatal(err)
			}
			next, resumed := claim(1)
			if next.ID == first.ID || next.MaxAttempts != first.MaxAttempts-1 || next.Priority != 1 {
				t.Fatalf("invalid media successor: %+v", next)
			}
			failed := tc.status != 200 || tc.archive != 404
			middleware := musicBrainzDeliveryMiddleware(db, func() persistence.RiverInserter { return client })
			if failed {
				err = middleware(ctx, next, func(work context.Context) error { return run(next, work) })
			} else {
				err = run(next, resumed)
			}
			if (err != nil) != failed || requests != 1 || fronts != 1 || persistence.MediaTransferred(resumed) {
				t.Fatalf("resume: %v, fronts=%d provider=%d", err, fronts, requests)
			}
			firstFailure := err
			state, err := library.ReadCoverArtArchiveRelease(ctx, id)
			if err != nil || (state.FrontError != nil) != failed || (len(state.FrontAbsenceProviders) == 2) == failed {
				t.Fatalf("wrong absence evidence: %+v, %v", state, err)
			}
			if failed {
				wantCAA := "prior archive front check failed"
				if withGallery {
					wantCAA = "ensure edition " + id + " front: " + wantCAA
					if listings != 1 || state.GalleryStatus != persistence.CoverArtArchiveGalleryComplete || state.GalleryCheckedAt == nil {
						t.Fatalf("gallery did not complete after front failure: listings=%d state=%+v", listings, state)
					}
				}
				if errors.Is(firstFailure, persistence.ErrCoverFrontStale) || errors.Is(firstFailure, persistence.ErrMediaStorage) ||
					tc.caaFirst && firstFailure.Error() != wantCAA ||
					!tc.caaFirst && !errors.Is(firstFailure, musicbrainz.ErrTemporarilyUnavailable) {
					t.Fatalf("unexpected provider failure: %v", firstFailure)
				}
				// Prune the failed execution before another claim can reconcile the budget.
				if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='retryable' WHERE id=?`, next.ID); err != nil {
					t.Fatal(err)
				}
				if _, err := db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, next.ID); err != nil {
					t.Fatal(err)
				}
				if err := library.RecoverLibraryArtworkDeliveries(ctx, next.ID, client); err != nil {
					t.Fatal(err)
				}
				replacement, repeated := claim(1)
				if replacement.ID == next.ID || replacement.MaxAttempts != next.MaxAttempts-1 {
					t.Fatalf("recovered a spent attempt: %+v", replacement)
				}
				if err := run(replacement, repeated); err == nil || err.Error() != firstFailure.Error() ||
					errors.Is(err, persistence.ErrCoverFrontStale) || requests != 1 || fronts != 1 || withGallery && listings != 1 {
					t.Fatalf("replayed provider failure: %v, fronts=%d provider=%d listings=%d", err, fronts, requests, listings)
				}
				if err := library.RecordCoverArtArchiveFrontError(ctx, id, "independent front update"); err != nil {
					t.Fatal(err)
				}
				// A committed gallery turn cannot be reused with the same execution stamp.
				if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='available' WHERE id=?`, replacement.ID); err != nil {
					t.Fatal(err)
				}
				retry, stale := claim(2)
				if err := run(retry, stale); !errors.Is(err, persistence.ErrCoverFrontStale) || requests != 1 || fronts != 1 || withGallery && listings != 1 {
					t.Fatalf("external front update bypassed fence: %v", err)
				}
			} else if err := persistence.FinishMediaDelivery(resumed); err != nil {
				t.Fatal(err)
			} else {
				if _, err := WithMusicBrainzDelivery(ctx, db, client, next); !errors.Is(err, persistence.ErrMediaHandoff) {
					t.Fatalf("completed media work replayed before ACK: %v", err)
				}
				if _, err := fetch.LookupReleaseURLRelations(resumed, id); !errors.Is(err, persistence.ErrMediaStorage) || requests != 1 {
					t.Fatalf("consumed projection was retained or refetched: %v", err)
				}
			}
		})
	}
}
