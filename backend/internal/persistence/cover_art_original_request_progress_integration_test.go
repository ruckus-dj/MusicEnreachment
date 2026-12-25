//go:build integration

package persistence_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestCoverArtOriginalRequestFiveMissesAndLastSuccess(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	for _, tt := range []struct {
		name        string
		disposition persistence.CoverArtOriginalRequestDisposition
		wantErr     error
	}{
		{"consumed", persistence.CoverArtOriginalRequestConsumed, persistence.ErrCoverArtOriginalRequestExhausted},
		{"expired", "", persistence.ErrCoverArtOriginalRequestExhausted},
		{"succeeded", persistence.CoverArtOriginalRequestSucceeded, persistence.ErrCoverArtOriginalRequestSucceeded},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := seedOriginalProgress(t, db)
			for range 4 {
				f.finish(persistence.CoverArtOriginalRequestConsumed)
			}
			for _, refund := range []persistence.CoverArtOriginalRequestDisposition{
				persistence.CoverArtOriginalRequestRedirect, persistence.CoverArtOriginalRequestNotDispatched,
			} {
				token := f.finish(refund)
				if err := f.repo.FinishCoverArtOriginalRequest(t.Context(), f.release, f.id, token, refund); err != nil {
					t.Fatal(err)
				}
				f.assertBudget(4, 4)
			}
			last := f.reserve()
			f.assertDenied(persistence.ErrCoverArtOriginalRequestBusy)
			if tt.disposition == "" {
				f.expire()
				// Neither a late refund nor an ambiguous expiry check can erase or
				// double-charge the fifth miss.
				if err := f.repo.FinishCoverArtOriginalRequest(t.Context(), f.release, f.id, last, persistence.CoverArtOriginalRequestNotDispatched); err != nil {
					t.Fatal(err)
				}
			} else if err := f.repo.FinishCoverArtOriginalRequest(t.Context(), f.release, f.id, last, tt.disposition); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				f.assertDenied(tt.wantErr)
				misses := 5
				if tt.disposition == persistence.CoverArtOriginalRequestSucceeded {
					misses = 0
				}
				f.assertBudget(5, misses)
			}
		})
	}
}

func TestCoverArtOriginalRequestProgressRequiresNewCommittedBytes(t *testing.T) {
	t.Parallel()
	f := newOriginalProgressFixture(t)

	f.partial(originalRequestPrefix(f.id, `"A"`, 2))
	f.assertBudget(1, 1) // First save seeds a witness but is not progress.
	f.finish(persistence.CoverArtOriginalRequestConsumed)
	if err := f.repo.SaveCoverArtArchiveResume(t.Context(), f.release.String(), originalRequestPrefix(f.id, `"A"`, 8)); err != nil {
		t.Fatal(err)
	}
	f.partial(originalRequestPrefix(f.id, `"A"`, 4)) // A shorter 200 cannot replace the row.
	f.assertBudget(3, 3)
	f.assertPrefix(`"A"`, 8)
	f.assertWitness(`"A"`, 2) // Neither the offered length nor the preexisting length was credited.
	f.partial(originalRequestPrefix(f.id, `"A"`, 8))
	f.assertBudget(4, 4)
	f.partial(originalRequestPrefix(f.id, `"A"`, 9))
	f.assertBudget(5, 0)
	f.assertWitness(`"A"`, 9)

	f.partial(originalRequestPrefix(f.id, `"B"`, 20)) // A larger new representation is still a miss.
	f.assertBudget(6, 1)
	f.partial(originalRequestPrefix(f.id, `"A"`, 8)) // A→B→A below A's high-water is a miss.
	f.assertBudget(7, 2)
	f.assertPrefix(`"A"`, 8)
	f.partial(originalRequestPrefix(f.id, `"A"`, 9)) // Advances the payload but not the high-water.
	f.assertBudget(8, 3)
	f.exec(`UPDATE cover_art_archive_resume SET updated_at=clock_timestamp()-interval '25 hours' WHERE release_mbid=?`, f.release)
	if err := f.repo.DeleteExpiredCoverArtArchiveResumes(t.Context(), time.Now().Add(-persistence.CoverArtArchiveResumeTTL)); err != nil {
		t.Fatal(err)
	}
	var retained int
	if err := f.db.NewRaw(`SELECT count(*) FROM cover_art_archive_resume WHERE release_mbid=?`, f.release).Scan(t.Context(), &retained); err != nil || retained != 0 {
		t.Fatalf("expired prefix rows = %d, %v; want 0", retained, err)
	}
	f.partial(originalRequestPrefix(f.id, `"A"`, 9)) // Recreating an expired payload does not reset.
	f.assertBudget(9, 4)
	f.partial(originalRequestPrefix(f.id, `"A"`, 10))
	f.assertBudget(10, 0)
	f.assertWitness(`"A"`, 10)
	f.assertWitness(`"B"`, 20)

	totalChange := originalRequestPrefix(f.id, `"A"`, 25)
	totalChange.TotalSizeBytes++
	f.partial(totalChange)
	f.assertBudget(11, 1)
	f.partial(originalRequestPrefix(f.id, `"A"`, 11)) // On return, a write beyond the old mark does count.
	f.assertBudget(12, 0)
	mimeChange := originalRequestPrefix(f.id, `"A"`, 30)
	mimeChange.MIME = "image/jpeg"
	f.partial(mimeChange)
	f.assertBudget(13, 1)
	f.assertWitness(`"A"`, 11)
}

func TestCoverArtOriginalRequestStalePrefixCannotMutateCheckpoint(t *testing.T) {
	t.Parallel()
	f := newOriginalProgressFixture(t)
	f.partial(originalRequestPrefix(f.id, `"A"`, 2))
	before := f.assertPrefix(`"A"`, 2)
	lost := f.reserve()
	f.expire()
	stale := originalRequestPrefix(f.id, `"B"`, 20)
	stale.MIME = "image/jpeg"
	staleFinish := func() {
		t.Helper()
		if err := f.repo.FinishCoverArtOriginalRequestWithPrefix(t.Context(), f.release, f.id, lost, stale); err != nil {
			t.Fatal(err)
		}
		prefix := f.assertPrefix(`"A"`, 2)
		if !prefix.UpdatedAt.Equal(before.UpdatedAt) {
			t.Fatal("stale claim refreshed checkpoint")
		}
	}
	staleFinish()
	f.assertBudget(2, 1) // Still a charged claim, not yet converted to a miss.
	current := f.reserve()
	staleFinish()
	f.assertBudget(3, 2) // Exactly one charge converted to a miss.
	f.assertDenied(persistence.ErrCoverArtOriginalRequestBusy)
	if err := f.repo.FinishCoverArtOriginalRequest(t.Context(), f.release, f.id, current, persistence.CoverArtOriginalRequestRedirect); err != nil {
		t.Fatal(err)
	}
	if err := f.repo.ReserveCoverArtOriginalRequest(t.Context(), f.release, f.id, lost); !errors.Is(err, persistence.ErrCoverArtOriginalRequestBusy) {
		t.Fatalf("reserve with expired token: %v", err)
	}
	staleFinish()
	f.assertBudget(2, 2)
}

func TestCoverArtOriginalRequestRollsBackPrefixOnSettlementFailure(t *testing.T) {
	t.Parallel()
	f := newOriginalProgressFixture(t)
	f.partial(originalRequestPrefix(f.id, `"A"`, 2))
	f.exec(`ALTER TABLE cover_art_original_request_budget ADD CONSTRAINT fail_progress_settlement CHECK (no_progress_streak > 0)`)
	token := f.reserve()
	before := f.assertPrefix(`"A"`, 2)
	growth := originalRequestPrefix(f.id, `"A"`, 3)
	if err := f.repo.FinishCoverArtOriginalRequestWithPrefix(t.Context(), f.release, f.id, token, growth); err == nil {
		t.Fatal("settlement should fail after trying to write the prefix")
	}
	if after := f.assertPrefix(`"A"`, 2); !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatal("checkpoint timestamp changed despite rolled back settlement")
	}
	f.assertWitness(`"A"`, 2)
	f.assertBudget(2, 1)
	f.assertDenied(persistence.ErrCoverArtOriginalRequestBusy)
	f.exec(`ALTER TABLE cover_art_original_request_budget DROP CONSTRAINT fail_progress_settlement`)
	if err := f.repo.FinishCoverArtOriginalRequestWithPrefix(t.Context(), f.release, f.id, token, growth); err != nil {
		t.Fatal(err)
	}
	f.assertPrefix(`"A"`, 3)
	f.assertWitness(`"A"`, 3)
	f.assertBudget(2, 0)
}

func TestCoverArtOriginalRequestRollsBackPrefixWhenCompetingSettlementWins(t *testing.T) {
	t.Parallel()
	f := newOriginalProgressFixture(t)
	f.partial(originalRequestPrefix(f.id, `"A"`, 2))
	token := f.reserve()
	before := f.assertPrefix(`"A"`, 2)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	var pid int
	if err := tx.NewRaw(`SELECT pg_backend_pid() FROM cover_art_archive_resume
		WHERE release_mbid=? AND image_id=? AND mime=? FOR UPDATE`, f.release, f.id, before.MIME).Scan(ctx, &pid); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- f.repo.FinishCoverArtOriginalRequestWithPrefix(ctx, f.release, f.id, token,
			originalRequestPrefix(f.id, `"A"`, 3))
	}()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		var blocked bool
		if err := f.db.NewRaw(`SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE ? = ANY(pg_blocking_pids(pid)))`, pid).
			Scan(ctx, &blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("prefix settlement did not wait for the checkpoint: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-tick.C:
		}
	}
	if err := f.repo.FinishCoverArtOriginalRequest(ctx, f.release, f.id, token, persistence.CoverArtOriginalRequestRedirect); err != nil {
		t.Fatalf("settle while competing prefix is blocked: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("losing settlement: %v", err)
	}
	if after := f.assertPrefix(`"A"`, 2); after.Generation != before.Generation || !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatal("losing settlement changed the checkpoint")
	}
	f.assertWitness(`"A"`, 2)
	f.assertBudget(1, 1)
}

type originalProgressFixture struct {
	t       *testing.T
	db      *bun.DB
	repo    *persistence.LibraryRepository
	release uuid.UUID
	id      string
}

func newOriginalProgressFixture(t *testing.T) originalProgressFixture {
	t.Helper()
	return seedOriginalProgress(t, testpostgres.OpenMigrated(t))
}

func seedOriginalProgress(t *testing.T, db *bun.DB) originalProgressFixture {
	t.Helper()
	return originalProgressFixture{
		t: t, db: db, repo: persistence.NewLibraryRepository(db), release: uuid.New(), id: "42",
	}
}

func (f originalProgressFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.db.NewRaw(query, args...).Exec(f.t.Context()); err != nil {
		f.t.Fatal(err)
	}
}

func (f originalProgressFixture) reserve() uuid.UUID {
	f.t.Helper()
	token := uuid.New()
	if err := f.repo.ReserveCoverArtOriginalRequest(f.t.Context(), f.release, f.id, token); err != nil {
		f.t.Fatalf("reserve claim: %v", err)
	}
	return token
}

func (f originalProgressFixture) expire() {
	f.t.Helper()
	f.exec(`UPDATE cover_art_original_request_budget SET claim_expires_at=clock_timestamp()-interval '1 minute'
		WHERE release_mbid=? AND original_id=?`, f.release, f.id)
}

func (f originalProgressFixture) finish(disposition persistence.CoverArtOriginalRequestDisposition) uuid.UUID {
	f.t.Helper()
	token := f.reserve()
	if err := f.repo.FinishCoverArtOriginalRequest(f.t.Context(), f.release, f.id, token, disposition); err != nil {
		f.t.Fatalf("finish %s: %v", disposition, err)
	}
	return token
}

func (f originalProgressFixture) partial(prefix persistence.CoverArtArchiveResume) {
	f.t.Helper()
	if err := f.repo.FinishCoverArtOriginalRequestWithPrefix(f.t.Context(), f.release, f.id, f.reserve(), prefix); err != nil {
		f.t.Fatalf("finish partial claim: %v", err)
	}
}

func (f originalProgressFixture) assertDenied(want error) {
	f.t.Helper()
	fresh := persistence.NewLibraryRepository(f.db)
	if err := fresh.ReserveCoverArtOriginalRequest(f.t.Context(), f.release, f.id, uuid.New()); !errors.Is(err, want) {
		f.t.Fatalf("reserve: got %v, want %v", err, want)
	}
}

func (f originalProgressFixture) assertBudget(wantCount, wantMisses int) {
	f.t.Helper()
	var count, misses int
	if err := f.db.NewRaw(`SELECT request_count, no_progress_streak FROM cover_art_original_request_budget
		WHERE release_mbid=? AND original_id=?`, f.release, f.id).Scan(f.t.Context(), &count, &misses); err != nil {
		f.t.Fatal(err)
	}
	if count != wantCount || misses != wantMisses {
		f.t.Fatalf("charged requests/misses = %d/%d, want %d/%d", count, misses, wantCount, wantMisses)
	}
}

func (f originalProgressFixture) assertPrefix(etag string, size int) persistence.CoverArtArchiveResume {
	f.t.Helper()
	prefix, found, err := f.repo.ReadCoverArtArchiveResume(f.t.Context(), f.release.String(), f.id, "image/png")
	if err != nil || !found || prefix.ETag != etag || len(prefix.Data) != size {
		f.t.Fatalf("stored prefix: found=%t, etag=%q, size=%d, err=%v; want ETag %q and size %d", found, prefix.ETag, len(prefix.Data), err, etag, size)
	}
	return prefix
}

func (f originalProgressFixture) assertWitness(etag string, want int) {
	f.t.Helper()
	var bytes int
	if err := f.db.NewRaw(`SELECT confirmed_prefix_bytes FROM cover_art_original_request_progress
		WHERE release_mbid=? AND original_id=? AND mime='image/png' AND etag=? AND total_size_bytes=100`,
		f.release, f.id, etag).Scan(f.t.Context(), &bytes); err != nil || bytes != want {
		f.t.Fatalf("witness %s = %d, %v; want %d", etag, bytes, err, want)
	}
}
