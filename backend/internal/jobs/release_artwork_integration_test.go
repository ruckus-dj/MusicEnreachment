//go:build integration

package jobs

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/testpostgres"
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

	for range 2 {
		select {
		case <-photoStarted:
		case <-ctx.Done():
			t.Fatal("photo pool never filled")
		}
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
}
