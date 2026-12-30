//go:build integration

package persistence

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestReleaseArtworkContinuationRoundRobinPostgreSQL(t *testing.T) {
	t.Parallel()
	f := newReleaseArtworkContinuationFixture(t)
	ctx := t.Context()
	first := f.start(f.job())
	f.initialize(first, "11", "22", "33", "44")
	f.reserve("11") // Do not block ready neighbors behind a live claim.
	f.fail("22", 45*time.Second)
	f.selectImage(first, "33")
	if _, err := f.repo.CommitReleaseArtworkTurn(ctx, f.mbid, first, "22"); !errors.Is(err, ErrReleaseArtworkExecutionStale) {
		t.Fatalf("commit unselected original: %v", err)
	}
	if next, err := f.repo.CommitReleaseArtworkTurn(ctx, f.mbid, first, "33"); err != nil || next.Image == nil || next.Image.ID != "44" {
		t.Fatalf("next round-robin target: %+v, %v", next, err)
	}
	if _, err := f.repo.ReadReleaseArtworkTurn(ctx, f.mbid, first); !errors.Is(err, ErrReleaseArtworkExecutionStale) {
		t.Fatalf("consumed execution got another selection: %v", err)
	}
	if _, err := f.repo.CommitReleaseArtworkTurn(ctx, f.mbid, first, "33"); !errors.Is(err, ErrReleaseArtworkExecutionStale) {
		t.Fatalf("replayed commit: %v", err)
	}

	second := f.start(first.JobID) // River may reuse attempt=1 after every snooze.
	f.selectImage(second, "44")
	if _, err := f.repo.CommitReleaseArtworkTurn(ctx, f.mbid, first, "44"); !errors.Is(err, ErrReleaseArtworkExecutionStale) {
		t.Fatalf("stale worker with the same River attempt number: %v", err)
	}
	if err := f.repo.InitializeReleaseArtworkGallery(ctx, f.mbid, first, nil); !errors.Is(err, ErrReleaseArtworkExecutionStale) {
		t.Fatalf("stale worker rewrote listing: %v", err)
	}
	if err := f.repo.SaveCoverArtArchiveGalleryCandidates(ctx, f.mbid, []CoverArtArchiveImage{{ID: "99"}}); err != nil {
		t.Fatal(err)
	}
	f.fail("33", 90*time.Second)
	f.fail("44", 90*time.Second)
	turn, err := f.repo.CommitReleaseArtworkTurn(ctx, f.mbid, second, "44")
	var notDue CoverArtOriginalRequestNotDueError
	if err := f.repo.ReserveCoverArtOriginalRequest(ctx, f.release, "22", uuid.New()); !errors.As(err, &notDue) {
		t.Fatalf("reserve before exact retry deadline: %v", err)
	}
	if err != nil || turn.Image != nil || turn.Done || !turn.WakeAt.Equal(notDue.RetryAt) ||
		turn.WakeAfter <= 0 || turn.WakeAfter > 45*time.Second {
		t.Fatalf("wait for earliest retry inside the frozen listing: %+v err=%v, target deadline %v", turn, err, notDue.RetryAt)
	}
}

func TestReleaseArtworkContinuationRecoveryPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	client := openPublicationRiver(t, db)
	t.Run("shared provider result after River loss", func(t *testing.T) {
		checkMediaProviderRecovery(t, db, client)
	})
	for _, tt := range []struct {
		name        string
		disposition string
		replace     bool
		admission   bool
	}{
		{name: "missing", disposition: "missing", replace: true},
		{name: "terminal with owed turn", disposition: "completed", replace: true},
		{name: "terminal after later control failure", disposition: "discarded"},
		{name: "fresh admission wins before recovery scan", disposition: "missing", replace: true, admission: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := seedReleaseArtworkContinuation(t, db, client)
			ctx := t.Context()
			first := f.start(f.job())
			f.initialize(first, "11", "22")
			if err := f.repo.MarkReleaseArtworkFrontAttempted(ctx, f.mbid, first, true); err != nil {
				t.Fatal(err)
			}
			old := f.selectImage(first, "11")
			f.fail("11", 45*time.Second)
			f.fail("22", 40*time.Second)
			wait, err := f.repo.CommitReleaseArtworkTurn(ctx, f.mbid, first, old)
			if err != nil || wait.WakeAt.IsZero() {
				t.Fatalf("commit handoff: %+v, %v", wait, err)
			}
			switch tt.disposition {
			case "missing":
				f.exec(`DELETE FROM river_job WHERE id=?`, first.JobID)
			case "discarded":
				f.start(first.JobID)
				f.exec(`UPDATE river_job SET state='discarded', attempt=max_attempts, finalized_at=clock_timestamp() WHERE id=?`, first.JobID)
			default:
				f.exec(`UPDATE river_job SET state='completed', finalized_at=clock_timestamp() WHERE id=?`, first.JobID)
			}
			injected := errors.New("stop after River insert")
			err = f.repo.RecoverLibraryArtworkDeliveries(ctx, first.JobID, failAfterArtistPhotoInsert{RiverInserter: f.client, err: injected})
			if tt.replace && !errors.Is(err, injected) || !tt.replace && err != nil {
				t.Fatalf("recover with fault: %v", err)
			}
			if tt.replace {
				var stillOwned int64
				if err := f.db.NewRaw(`SELECT river_job_id FROM library_artwork_delivery WHERE job_args->>'release_mbid'=?`, f.mbid).Scan(ctx, &stillOwned); err != nil || stillOwned != first.JobID {
					t.Fatalf("rollback must preserve old owner %d, got %d: %v", first.JobID, stillOwned, err)
				}
			}
			if tt.admission {
				hook := &discographyCASRaceHook{target: "DELETE FROM LIBRARY_ARTWORK_DELIVERY D WHERE"}
				hook.change = func(ctx context.Context) error {
					_, err := f.db.ExecContext(ctx, `UPDATE library_artwork_delivery SET renew_on_failure=NOT renew_on_failure WHERE river_job_id=?`, first.JobID)
					return err
				}
				racing := NewLibraryRepository(f.db.WithQueryHook(hook))
				err := racing.EnqueueReleaseArtwork(ctx, f.client, LibraryEditionArtworkArgs{ReleaseMBID: f.mbid}, ReleaseArtworkInsertOpts(2))
				if !errors.Is(err, errMusicBrainzMergeStale) || hook.err != nil || !hook.fired {
					t.Fatalf("changed predecessor: admission=%v writer=%v fired=%t", err, hook.err, hook.fired)
				}
				var retained bool
				if err := f.db.NewRaw(`SELECT count(*)=1 AND bool_and(river_job_id=?) FROM library_artwork_delivery
					WHERE job_args->>'release_mbid'=?`, first.JobID, f.mbid).Scan(ctx, &retained); err != nil || !retained {
					t.Fatalf("predecessor lost on rollback: %t %v", retained, err)
				}
				if err := f.repo.EnqueueReleaseArtwork(ctx, f.client, LibraryEditionArtworkArgs{ReleaseMBID: f.mbid}, ReleaseArtworkInsertOpts(2)); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.repo.RecoverLibraryArtworkDeliveries(ctx, first.JobID, f.client); err != nil {
				t.Fatal(err)
			}
			var count int
			if err := f.db.NewRaw(`SELECT count(*) FROM library_artwork_delivery WHERE job_args->>'release_mbid'=?`, f.mbid).Scan(ctx, &count); err != nil {
				t.Fatal(err)
			}
			if !tt.replace {
				if count != 0 {
					t.Fatalf("exhausted control failure created another job (%d tracked)", count)
				}
				return
			}
			if count != 1 {
				t.Fatalf("expected exactly one replacement, got %d", count)
			}
			var replacement int64
			var due time.Time
			var cursor, priority int
			var front bool
			if err := f.db.NewRaw(`SELECT d.river_job_id, j.scheduled_at, d.gallery_cursor, d.front_prepared, j.priority
				FROM library_artwork_delivery d JOIN river_job j ON j.id=d.river_job_id
				WHERE d.job_args->>'release_mbid'=?`, f.mbid).Scan(ctx, &replacement, &due, &cursor, &front, &priority); err != nil {
				t.Fatal(err)
			}
			if replacement == first.JobID || !due.Equal(wait.WakeAt) || cursor != 0 || !front {
				t.Fatalf("lost continuation during replacement: id %d, due %v, cursor %d, front %v", replacement, due, cursor, front)
			}
			if tt.admission && priority != 2 {
				t.Fatalf("continuation transfer lost demand priority: got %d, want 2", priority)
			}
			if _, err := f.repo.ReadReleaseArtworkTurn(ctx, f.mbid, first); !errors.Is(err, ErrReleaseArtworkExecutionStale) {
				t.Fatalf("old execution still owns the handoff: %v", err)
			}
			early := f.start(replacement)
			got, err := f.repo.ReadReleaseArtworkTurn(ctx, f.mbid, early)
			if err != nil || !got.Listed || !got.WakeAt.Equal(wait.WakeAt) || got.Image != nil {
				t.Fatalf("replacement ignored saved deadline: %+v, %v", got, err)
			}
		})
	}
}

func TestReleaseArtworkListingAndExhaustionPostgreSQL(t *testing.T) {
	t.Parallel()
	f := newReleaseArtworkContinuationFixture(t)
	ctx := t.Context()
	first := f.start(f.job())
	wait, err := f.repo.DeferReleaseArtworkListing(ctx, f.mbid, first, 30*time.Second)
	if err != nil || wait.Listed || wait.Done || wait.WakeAt.IsZero() {
		t.Fatalf("defer listing: %+v, %v", wait, err)
	}
	exec := f.start(first.JobID)
	current, err := f.repo.ReadReleaseArtworkTurn(ctx, f.mbid, exec)
	if err != nil || !current.WakeAt.Equal(wait.WakeAt) || current.Listed || current.Image != nil {
		t.Fatalf("early listing delivery: %+v, %v", current, err)
	}
	if err := f.repo.InitializeReleaseArtworkGallery(ctx, f.mbid, exec, nil); !errors.Is(err, ErrReleaseArtworkExecutionStale) {
		t.Fatalf("early listing may not replace persisted deadline: %v", err)
	}
	current, err = f.repo.CommitReleaseArtworkTurn(ctx, f.mbid, exec, "")
	if err != nil || !current.WakeAt.Equal(wait.WakeAt) {
		t.Fatalf("early execution moved listing deadline: %+v, %v", current, err)
	}

	f.exec(`UPDATE library_artwork_delivery SET next_wake_at=clock_timestamp()-interval '1 second' WHERE river_job_id=?`, first.JobID)
	exec = f.start(first.JobID)
	f.exec(`ALTER TABLE library_artwork_delivery ADD CONSTRAINT fixture_reject_listing CHECK(gallery_image_ids IS NULL)`)
	if err := f.repo.InitializeReleaseArtworkGallery(ctx, f.mbid, exec, []CoverArtArchiveImage{{ID: "11"}}); err == nil {
		t.Fatal("listing committed despite injected delivery write failure")
	}
	var persisted int
	if err := f.db.NewRaw(`SELECT count(*) FROM cover_art_archive_image WHERE release_mbid=?`, f.release).
		Scan(ctx, &persisted); err != nil || persisted != 0 {
		t.Fatalf("rolled-back listing leaked candidate: count %d, %v", persisted, err)
	}
	f.exec(`ALTER TABLE library_artwork_delivery DROP CONSTRAINT fixture_reject_listing`)
	f.initialize(exec, "11")
	f.selectImage(exec, "11")
	f.reserve("11")
	f.exec(`UPDATE cover_art_original_request_budget SET state='exhausted', claim_expires_at=NULL
		WHERE release_mbid=? AND original_id='11'`, f.release)
	current, err = f.repo.CommitReleaseArtworkTurn(ctx, f.mbid, exec, "11")
	if err != nil || !current.Done || current.Complete || !current.WakeAt.IsZero() {
		t.Fatalf("exhausted missing original must finish without a complete gallery: %+v, %v", current, err)
	}
	cache, err := f.repo.ReadCoverArtArchiveRelease(ctx, f.mbid)
	if err != nil || cache.GalleryStatus == CoverArtArchiveGalleryComplete || len(cache.Images) != 1 || cache.Images[0].ID != "11" {
		t.Fatalf("exhaustion lost listing evidence or falsely completed: %+v, %v", cache, err)
	}
}

func TestReleaseArtworkSelectedOriginalFencePostgreSQL(t *testing.T) {
	t.Parallel()
	f := newReleaseArtworkContinuationFixture(t)
	ctx := t.Context()
	first := f.start(f.job())
	f.initialize(first, "11", "22")
	f.selectImage(first, "11")
	selected := OnSelectedReleaseArtworkTurn(ctx, first, "11")
	if err := f.repo.ReserveCoverArtOriginalRequest(selected, f.release, "22", uuid.New()); !errors.Is(err, ErrReleaseArtworkExecutionStale) {
		t.Fatalf("selected turn reserved a different target: %v", err)
	}
	if err := f.repo.ReserveCoverArtOriginalRequest(OnSelectedReleaseArtworkTurn(ctx, first, "22"), f.release, "22", uuid.New()); !errors.Is(err, ErrReleaseArtworkExecutionStale) {
		t.Fatalf("unselected scope could reserve a target: %v", err)
	}

	second := f.start(first.JobID)
	if err := f.repo.ReserveCoverArtOriginalRequest(selected, f.release, "11", uuid.New()); !errors.Is(err, ErrReleaseArtworkExecutionStale) {
		t.Fatalf("superseded execution reserved before dispatch: %v", err)
	}
	var debits int
	if err := f.db.NewRaw(`SELECT count(*) FROM cover_art_original_request_budget WHERE release_mbid=?`, f.release).
		Scan(ctx, &debits); err != nil || debits != 0 {
		t.Fatalf("denied executions charged original requests: %d, %v", debits, err)
	}

	f.selectImage(second, "11")
	selected = OnSelectedReleaseArtworkTurn(ctx, second, "11")
	token := uuid.New()
	if err := f.repo.ReserveCoverArtOriginalRequest(selected, f.release, "11", token); err != nil {
		t.Fatalf("current selection failed to reserve: %v", err)
	}
	if applied, err := f.repo.SaveClaimedCoverArtArchiveImageData(selected, f.release, "11", token, []byte("valid image"), "image/png", nil); err != nil || !applied {
		t.Fatalf("current selection failed to store: %v, %v", applied, err)
	}
	if _, err := f.repo.CommitReleaseArtworkTurn(ctx, f.mbid, second, "11"); err != nil {
		t.Fatal(err)
	}
	if err := f.repo.ReserveCoverArtOriginalRequest(selected, f.release, "11", uuid.New()); !errors.Is(err, ErrReleaseArtworkExecutionStale) {
		t.Fatalf("committed selection could reserve: %v", err)
	}

	third := f.start(second.JobID)
	f.selectImage(third, "22")
	selected = OnSelectedReleaseArtworkTurn(ctx, third, "22")
	token = uuid.New()
	prefix := CoverArtArchiveResume{ImageID: "22", MIME: "image/png", ETag: `"strong"`, TotalSizeBytes: 100, Data: []byte{1}}
	if err := f.repo.SaveCoverArtArchiveResume(ctx, f.mbid, prefix); err != nil {
		t.Fatal(err)
	}
	before, found, err := f.repo.ReadCoverArtArchiveResume(ctx, f.mbid, "22", prefix.MIME)
	if err != nil || !found {
		t.Fatalf("read fixture checkpoint: found=%v err=%v", found, err)
	}
	if err := f.repo.ReserveCoverArtOriginalRequest(selected, f.release, "22", token); err != nil {
		t.Fatal(err)
	}
	// River records cancellation before its running state actually ends.
	f.exec(`UPDATE river_job SET metadata=jsonb_set(metadata, '{cancel_attempted_at}', to_jsonb(clock_timestamp()), true) WHERE id=?`, third.JobID)
	if err := f.repo.FinishCoverArtOriginalRequest(selected, f.release, "22", token, CoverArtOriginalRequestNotDispatched); !errors.Is(err, ErrReleaseArtworkExecutionStale) {
		t.Fatalf("cancelled execution refunded a charged request: %v", err)
	}
	witness := before.Witness()
	prefix.Data = []byte{1, 2}
	if applied, err := f.repo.FinishCoverArtOriginalRequestFailureWithRetry(selected, f.release, "22", token, &witness, true, &prefix, time.Minute); !errors.Is(err, ErrReleaseArtworkExecutionStale) || applied {
		t.Fatalf("cancelled execution changed progress: %v, %v", applied, err)
	}
	if applied, err := f.repo.SaveClaimedCoverArtArchiveImageData(selected, f.release, "22", token, []byte("late image"), "image/png", &witness); !errors.Is(err, ErrReleaseArtworkExecutionStale) || applied {
		t.Fatalf("cancelled execution accepted bytes: %v, %v", applied, err)
	}
	if err := f.repo.RecordCoverArtArchiveImageError(selected, f.mbid, "22", "late diagnostic"); !errors.Is(err, ErrReleaseArtworkExecutionStale) {
		t.Fatalf("cancelled execution saved a diagnostic: %v", err)
	}
	if _, err := f.repo.CommitReleaseArtworkTurn(ctx, f.mbid, third, "22"); !errors.Is(err, ErrReleaseArtworkExecutionStale) {
		t.Fatalf("cancelled execution committed the turn: %v", err)
	}
	var stillClaimed, noRetry, untouched bool
	if err := f.db.NewRaw(`SELECT b.request_count, b.claim_token=? AND b.claim_expires_at IS NOT NULL,
			b.retry_at IS NULL, i.data IS NULL AND i.download_error IS NULL
		FROM cover_art_original_request_budget b JOIN cover_art_archive_image i
		ON i.release_mbid=b.release_mbid AND i.image_id=b.original_id
		WHERE b.release_mbid=? AND b.original_id='22'`, token, f.release).
		Scan(ctx, &debits, &stillClaimed, &noRetry, &untouched); err != nil || debits != 1 || !stillClaimed || !noRetry || !untouched {
		t.Fatalf("fenced cancellation mutated durable evidence: debits=%d claim=%v noRetry=%v untouched=%v err=%v", debits, stillClaimed, noRetry, untouched, err)
	}
	after, found, err := f.repo.ReadCoverArtArchiveResume(ctx, f.mbid, "22", prefix.MIME)
	if err != nil || !found || after.Witness() != witness || len(after.Data) != 1 {
		t.Fatalf("cancelled execution modified the checkpoint: %+v, %v", after, err)
	}
}

func TestReleaseArtworkOriginalCooldownPostgreSQL(t *testing.T) {
	t.Parallel()
	f := newReleaseArtworkContinuationFixture(t)
	ctx := t.Context()
	f.fail("11", 24*time.Hour)
	check := func(wantDelay time.Duration, wantCount, wantStreak int) {
		t.Helper()
		var count, streak int
		var now, due time.Time
		if err := f.db.NewRaw(`SELECT request_count, no_progress_streak, clock_timestamp(), retry_at
			FROM cover_art_original_request_budget WHERE release_mbid=? AND original_id='11'`, f.release).
			Scan(ctx, &count, &streak, &now, &due); err != nil {
			t.Fatal(err)
		}
		if count != wantCount || streak != wantStreak || due.Sub(now) > wantDelay || due.Sub(now) < wantDelay-2*time.Second {
			t.Fatalf("cooldown %v count %d streak %d; want ~%v %d %d", due.Sub(now), count, streak, wantDelay, wantCount, wantStreak)
		}
	}
	check(2*time.Minute, 1, 1)
	if applied, err := f.repo.FinishCoverArtOriginalRequestFailureWithRetry(ctx, f.release, "11", uuid.New(), nil, false, nil, 0); err != nil || applied {
		t.Fatalf("unknown token rewrote retry: %v, %v", applied, err)
	}
	check(2*time.Minute, 1, 1)
	f.exec(`UPDATE cover_art_original_request_budget SET retry_at=clock_timestamp()-interval '1 second'
		WHERE release_mbid=? AND original_id='11'`, f.release)
	f.fail("11", 0)
	check(10*time.Second, 2, 2)

	f.reserve("22")
	f.exec(`UPDATE cover_art_original_request_budget SET claim_expires_at=clock_timestamp()-interval '1 second'
		WHERE release_mbid=? AND original_id='22'`, f.release)
	var expiryDelay CoverArtOriginalRequestNotDueError
	if err := f.repo.ReserveCoverArtOriginalRequest(ctx, f.release, "22", uuid.New()); !errors.As(err, &expiryDelay) {
		t.Fatalf("new reservation skipped expired claim cooldown: %v", err)
	}
	var count, misses int
	var correctDeadline bool
	if err := f.db.NewRaw(`SELECT request_count, no_progress_streak, retry_at=?
		FROM cover_art_original_request_budget WHERE release_mbid=? AND original_id='22'`,
		expiryDelay.RetryAt, f.release).Scan(ctx, &count, &misses, &correctDeadline); err != nil || count != 1 || misses != 1 || !correctDeadline {
		t.Fatalf("expired claim lost charge or cooldown: count %d, misses %d, deadline match %v, %v", count, misses, correctDeadline, err)
	}

	prefix := CoverArtArchiveResume{ImageID: "33", MIME: "image/png", ETag: `"strong"`, TotalSizeBytes: 100, Data: []byte{1}}
	if err := f.repo.SaveCoverArtArchiveResume(ctx, f.mbid, prefix); err != nil {
		t.Fatal(err)
	}
	f.fail("33", 0)
	f.exec(`UPDATE cover_art_original_request_budget SET retry_at=clock_timestamp()-interval '1 second'
		WHERE release_mbid=? AND original_id='33'`, f.release)
	token := f.reserve("33")
	saved, found, err := f.repo.ReadCoverArtArchiveResume(ctx, f.mbid, "33", prefix.MIME)
	if err != nil || !found {
		t.Fatalf("read checkpoint for progress proof: found %v, %v", found, err)
	}
	witness := saved.Witness()
	prefix.Data = []byte{1, 2}
	if applied, err := f.repo.FinishCoverArtOriginalRequestFailureWithRetry(ctx, f.release, "33", token, &witness, false, &prefix, 0); err != nil || !applied {
		t.Fatalf("settle advanced prefix: %v, %v", applied, err)
	}
	var unset bool
	if err := f.db.NewRaw(`SELECT request_count, no_progress_streak, retry_at IS NULL
		FROM cover_art_original_request_budget WHERE release_mbid=? AND original_id='33'`, f.release).
		Scan(ctx, &count, &misses, &unset); err != nil || count != 2 || misses != 0 || !unset {
		t.Fatalf("confirmed progress must reset the cooldown ladder: count %d, misses %d, cleared %v, %v", count, misses, unset, err)
	}
}

type releaseArtworkContinuationFixture struct {
	t       *testing.T
	db      *bun.DB
	repo    *LibraryRepository
	client  RiverInserter
	release uuid.UUID
	mbid    string
}

func newReleaseArtworkContinuationFixture(t *testing.T) releaseArtworkContinuationFixture {
	t.Helper()
	db := testpostgres.OpenMigratedWithRiver(t)
	return seedReleaseArtworkContinuation(t, db, openPublicationRiver(t, db))
}

func seedReleaseArtworkContinuation(t *testing.T, db *bun.DB, client RiverInserter) releaseArtworkContinuationFixture {
	t.Helper()
	id := uuid.New()
	f := releaseArtworkContinuationFixture{t: t, db: db, repo: NewLibraryRepository(db), client: client, release: id, mbid: id.String()}
	if err := f.repo.EnqueueReleaseArtwork(t.Context(), client, LibraryEditionArtworkArgs{ReleaseMBID: f.mbid}, ReleaseArtworkInsertOpts(4)); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f releaseArtworkContinuationFixture) job() int64 {
	f.t.Helper()
	var id int64
	if err := f.db.NewRaw(`SELECT river_job_id FROM library_artwork_delivery WHERE job_args->>'release_mbid'=?`, f.mbid).
		Scan(f.t.Context(), &id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f releaseArtworkContinuationFixture) start(jobID int64) ReleaseArtworkExecution {
	f.t.Helper()
	exec := ReleaseArtworkExecution{JobID: jobID}
	if err := f.db.NewRaw(`UPDATE river_job SET state='running', attempt=1, attempted_at=clock_timestamp()
		WHERE id=? RETURNING attempted_at`, jobID).Scan(f.t.Context(), &exec.AttemptedAt); err != nil {
		f.t.Fatal(err)
	}
	return exec
}

func (f releaseArtworkContinuationFixture) initialize(exec ReleaseArtworkExecution, ids ...string) {
	f.t.Helper()
	images := make([]CoverArtArchiveImage, 0, len(ids))
	for _, id := range ids {
		images = append(images, CoverArtArchiveImage{ID: id})
	}
	if err := f.repo.InitializeReleaseArtworkGallery(f.t.Context(), f.mbid, exec, images); err != nil {
		f.t.Fatal(err)
	}
}

func (f releaseArtworkContinuationFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.db.ExecContext(f.t.Context(), query, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f releaseArtworkContinuationFixture) selectImage(exec ReleaseArtworkExecution, want string) string {
	f.t.Helper()
	turn, err := f.repo.ReadReleaseArtworkTurn(f.t.Context(), f.mbid, exec)
	if err != nil || turn.Image == nil || turn.Image.ID != want {
		f.t.Fatalf("select image %s: %+v, %v", want, turn, err)
	}
	return turn.Image.ID
}

func (f releaseArtworkContinuationFixture) reserve(id string) uuid.UUID {
	f.t.Helper()
	token := uuid.New()
	if err := f.repo.ReserveCoverArtOriginalRequest(f.t.Context(), f.release, id, token); err != nil {
		f.t.Fatal(err)
	}
	return token
}

func (f releaseArtworkContinuationFixture) fail(id string, retryAfter time.Duration) {
	f.t.Helper()
	token := f.reserve(id)
	if applied, err := f.repo.FinishCoverArtOriginalRequestFailureWithRetry(f.t.Context(), f.release, id, token,
		nil, false, nil, retryAfter); err != nil || !applied {
		f.t.Fatalf("settle exact failed original %s: %v, %v", id, applied, err)
	}
}
