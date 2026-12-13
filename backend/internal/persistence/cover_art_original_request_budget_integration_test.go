//go:build integration

package persistence_test

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestCoverArtOriginalRequestClaimSerializesWorkers(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	release := uuid.New()
	const originalID = "18446744073709551615"
	type result struct {
		token uuid.UUID
		err   error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	for range 2 {
		repo := persistence.NewLibraryRepository(db)
		go func() {
			<-start
			token := uuid.New()
			results <- result{token, repo.ReserveCoverArtOriginalRequest(ctx, release, originalID, token)}
		}()
	}
	close(start)
	var winner uuid.UUID
	var busy int
	for range 2 {
		got := <-results
		switch {
		case got.err == nil:
			winner = got.token
		case errors.Is(got.err, persistence.ErrCoverArtOriginalRequestBusy):
			busy++
		default:
			t.Fatalf("reserve from competing worker: %v", got.err)
		}
	}
	if busy != 1 || winner == uuid.Nil {
		t.Fatalf("want exactly one winner, got winning token %s and %d busy claims", winner, busy)
	}

	fresh := persistence.NewLibraryRepository(db)
	if err := fresh.ReserveCoverArtOriginalRequest(ctx, release, originalID, winner); !errors.Is(err, persistence.ErrCoverArtOriginalRequestBusy) {
		t.Fatalf("replayed successful/ambiguous reserve may not send again: %v", err)
	}
	if err := fresh.ReserveCoverArtOriginalRequest(ctx, release, persistence.CoverArtOriginalUnresolvedFront, uuid.New()); err != nil {
		t.Fatalf("unresolved front shares numbered claim: %v", err)
	}
	if err := fresh.ReserveCoverArtOriginalRequest(ctx, release, "42", winner); err != nil {
		t.Fatalf("neighboring original shares numbered claim: %v", err)
	}
	if err := fresh.ReserveCoverArtOriginalRequest(ctx, uuid.New(), originalID, winner); err != nil {
		t.Fatalf("unrelated release shares numbered claim: %v", err)
	}
}

func TestCoverArtOriginalRequestLimitAndLastSuccess(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name        string
		disposition persistence.CoverArtOriginalRequestDisposition
		wantErr     error
		wantState   string
		expire      bool
		progress    bool
	}{
		{"consumed", persistence.CoverArtOriginalRequestConsumed, persistence.ErrCoverArtOriginalRequestExhausted, "exhausted", false, false},
		{"success", persistence.CoverArtOriginalRequestSucceeded, persistence.ErrCoverArtOriginalRequestSucceeded, "succeeded", false, false},
		{"expired", "", persistence.ErrCoverArtOriginalRequestExhausted, "exhausted", true, false},
		{"progress", "", persistence.ErrCoverArtOriginalRequestExhausted, "exhausted", false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			db := testpostgres.OpenMigrated(t)
			ctx := t.Context()
			repo := persistence.NewLibraryRepository(db)
			release := uuid.New()
			const originalID = "42"
			for attempt := 1; attempt <= 30; attempt++ {
				token := uuid.New()
				if err := repo.ReserveCoverArtOriginalRequest(ctx, release, originalID, token); err != nil {
					t.Fatalf("reserve request %d of 30: %v", attempt, err)
				}
				if attempt < 30 {
					if err := repo.FinishCoverArtOriginalRequestWithPrefix(ctx, release, originalID, token,
						originalRequestPrefix(originalID, `"growth"`, attempt)); err != nil {
						t.Fatalf("commit prefix on request %d of 30: %v", attempt, err)
					}
					continue
				}
				disposition := persistence.CoverArtOriginalRequestConsumed
				if attempt == 30 {
					if err := repo.ReserveCoverArtOriginalRequest(ctx, release, originalID, uuid.New()); !errors.Is(err, persistence.ErrCoverArtOriginalRequestBusy) {
						t.Fatalf("last allowed request is live, not yet exhausted: %v", err)
					}
					if tt.expire {
						if _, err := db.NewRaw(`UPDATE cover_art_original_request_budget
							SET claim_expires_at=clock_timestamp()-interval '1 second'
							WHERE release_mbid=? AND original_id=?`, release, originalID).Exec(ctx); err != nil {
							t.Fatal(err)
						}
						break
					}
					// A tentative charge of the last slot for a redirect
					// must not make the ensuing original unreachable.
					if err := repo.FinishCoverArtOriginalRequest(ctx, release, originalID, token, persistence.CoverArtOriginalRequestRedirect); err != nil {
						t.Fatalf("refund final slot: %v", err)
					}
					token = uuid.New()
					if err := repo.ReserveCoverArtOriginalRequest(ctx, release, originalID, token); err != nil {
						t.Fatalf("reserve final refunded slot: %v", err)
					}
					if tt.progress {
						if err := repo.FinishCoverArtOriginalRequestWithPrefix(ctx, release, originalID, token,
							originalRequestPrefix(originalID, `"growth"`, attempt)); err != nil {
							t.Fatalf("commit prefix on final request: %v", err)
						}
						break
					}
					disposition = tt.disposition
				}
				if err := repo.FinishCoverArtOriginalRequest(ctx, release, originalID, token, disposition); err != nil {
					t.Fatalf("settle request %d of 30: %v", attempt, err)
				}
			}
			fresh := persistence.NewLibraryRepository(db)
			if err := fresh.ReserveCoverArtOriginalRequest(ctx, release, originalID, uuid.New()); !errors.Is(err, tt.wantErr) {
				t.Fatalf("reserve request 31 after restart: got %v, want %v", err, tt.wantErr)
			}
			var count int
			var state string
			if err := db.NewRaw(`SELECT request_count, state FROM cover_art_original_request_budget
				WHERE release_mbid=? AND original_id=?`, release, originalID).Scan(ctx, &count, &state); err != nil {
				t.Fatal(err)
			}
			if count != 30 || state != tt.wantState {
				t.Fatalf("persisted count/state = %d/%s, want 30/%s", count, state, tt.wantState)
			}
		})
	}
}

func originalRequestPrefix(id, etag string, size int) persistence.CoverArtArchiveResume {
	return persistence.CoverArtArchiveResume{
		ImageID: id, MIME: "image/png", ETag: etag, TotalSizeBytes: 100, Data: make([]byte, size),
	}
}

func TestCoverArtOriginalRequestSettlementAndExpiry(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	repo := persistence.NewLibraryRepository(db)
	release := uuid.New()
	const originalID = "42"
	reserve := func(repo *persistence.LibraryRepository) uuid.UUID {
		t.Helper()
		token := uuid.New()
		if err := repo.ReserveCoverArtOriginalRequest(ctx, release, originalID, token); err != nil {
			t.Fatalf("reserve: %v", err)
		}
		return token
	}
	finish := func(token uuid.UUID, disposition persistence.CoverArtOriginalRequestDisposition) {
		t.Helper()
		if err := repo.FinishCoverArtOriginalRequest(ctx, release, originalID, token, disposition); err != nil {
			t.Fatalf("finish %s: %v", disposition, err)
		}
	}
	assertCount := func(want int) {
		t.Helper()
		var count int
		if err := db.NewRaw(`SELECT request_count FROM cover_art_original_request_budget
			WHERE release_mbid=? AND original_id=?`, release, originalID).Scan(ctx, &count); err != nil {
			t.Fatal(err)
		}
		if count != want {
			t.Fatalf("charged requests = %d, want %d", count, want)
		}
	}

	refunded := make([]uuid.UUID, 0, 2)
	for _, refund := range []persistence.CoverArtOriginalRequestDisposition{persistence.CoverArtOriginalRequestRedirect, persistence.CoverArtOriginalRequestNotDispatched} {
		token := reserve(repo)
		refunded = append(refunded, token)
		finish(uuid.New(), refund)
		assertCount(1)
		finish(token, refund)
		finish(token, refund) // An ambiguous commit may lead to exactly this replay.
		finish(token, persistence.CoverArtOriginalRequestSucceeded)
		assertCount(0)
	}

	fresh := persistence.NewLibraryRepository(db)
	// A and B have both settled. Replaying A cannot make it a new active
	// claim that an old A refund would be allowed to settle.
	if err := fresh.ReserveCoverArtOriginalRequest(ctx, release, originalID, refunded[0]); !errors.Is(err, persistence.ErrCoverArtOriginalRequestBusy) {
		t.Fatalf("replayed first token after second token settled: %v", err)
	}
	assertCount(0)
	lost := reserve(fresh)
	finish(refunded[0], persistence.CoverArtOriginalRequestRedirect)
	assertCount(1)
	if err := fresh.ReserveCoverArtOriginalRequest(ctx, release, originalID, uuid.New()); !errors.Is(err, persistence.ErrCoverArtOriginalRequestBusy) {
		t.Fatalf("delayed first refund released current claim: %v", err)
	}
	if _, err := db.NewRaw(`UPDATE cover_art_original_request_budget
		SET claim_expires_at=clock_timestamp()-interval '1 minute'
		WHERE release_mbid=? AND original_id=?`, release, originalID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	finish(lost, persistence.CoverArtOriginalRequestRedirect)
	assertCount(1)
	current := reserve(fresh)
	finish(lost, persistence.CoverArtOriginalRequestNotDispatched)
	finish(lost, persistence.CoverArtOriginalRequestSucceeded)
	assertCount(2)
	if err := fresh.ReserveCoverArtOriginalRequest(ctx, release, originalID, uuid.New()); !errors.Is(err, persistence.ErrCoverArtOriginalRequestBusy) {
		t.Fatalf("stale finish released the newer claim: %v", err)
	}
	finish(current, persistence.CoverArtOriginalRequestNotDispatched)
	assertCount(1)
	if err := fresh.ReserveCoverArtOriginalRequest(ctx, release, originalID, lost); !errors.Is(err, persistence.ErrCoverArtOriginalRequestBusy) {
		t.Fatalf("expired token was admitted after newer claim settled: %v", err)
	}
	assertCount(1)
}

func TestCoverArtOriginalRequestNotDueAndSeedsOnlyFreshCheckpoints(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	repo := persistence.NewLibraryRepository(db)
	release := uuid.New()
	for _, id := range []string{"41", "42"} {
		if err := repo.SaveCoverArtArchiveResume(ctx, release.String(), persistence.CoverArtArchiveResume{
			ImageID: id, MIME: "image/png", ETag: `"strong"`, TotalSizeBytes: 100, Data: []byte{1, 2},
		}); err != nil {
			t.Fatal(err)
		}
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.NewRaw(query, args...).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE cover_art_archive_resume SET updated_at=clock_timestamp()-interval '25 hours'
		WHERE release_mbid=? AND image_id='42'`, release)
	for _, tt := range []struct {
		id   string
		want int
	}{{"41", 2}, {"42", 0}, {persistence.CoverArtOriginalUnresolvedFront, 0}} {
		token := uuid.New()
		if err := repo.ReserveCoverArtOriginalRequest(ctx, release, tt.id, token); err != nil {
			t.Fatal(err)
		}
		if err := repo.FinishCoverArtOriginalRequest(ctx, release, tt.id, token, persistence.CoverArtOriginalRequestConsumed); err != nil {
			t.Fatal(err)
		}
		var bytes, count int
		var etag *string
		if err := db.NewRaw(`SELECT confirmed_prefix_bytes, request_count, representation_etag FROM cover_art_original_request_budget
			WHERE release_mbid=? AND original_id=?`, release, tt.id).Scan(ctx, &bytes, &count, &etag); err != nil {
			t.Fatal(err)
		}
		if bytes != tt.want || count != 1 || (tt.want > 0 && (etag == nil || *etag != `"strong"`)) || (tt.want == 0 && etag != nil) {
			t.Fatalf("id %q: prefix=%d, count=%d, ETag=%v; want prefix=%d and count=1", tt.id, bytes, count, etag, tt.want)
		}
	}
	exec(`UPDATE cover_art_original_request_budget SET retry_at=clock_timestamp()+interval '1 hour'
		WHERE release_mbid=? AND original_id='41'`, release)
	if err := repo.ReserveCoverArtOriginalRequest(ctx, release, "41", uuid.New()); !errors.Is(err, persistence.ErrCoverArtOriginalRequestNotDue) {
		t.Fatalf("reserve before retry_at: %v", err)
	}
	exec(`UPDATE cover_art_original_request_budget SET retry_at=clock_timestamp()-interval '1 second'
		WHERE release_mbid=? AND original_id='41'`, release)
	exec(`UPDATE cover_art_archive_resume SET updated_at=clock_timestamp()-interval '48 hours'
		WHERE release_mbid=? AND image_id='41'`, release)
	if err := repo.DeleteExpiredCoverArtArchiveResumes(ctx, time.Now().Add(-persistence.CoverArtArchiveResumeTTL)); err != nil {
		t.Fatal(err)
	}
	token := uuid.New()
	if err := repo.ReserveCoverArtOriginalRequest(ctx, release, "41", token); err != nil {
		t.Fatal(err)
	}
	var bytes, count int
	if err := db.NewRaw(`SELECT confirmed_prefix_bytes, request_count FROM cover_art_original_request_budget
		WHERE release_mbid=? AND original_id='41'`, release).Scan(ctx, &bytes, &count); err != nil {
		t.Fatal(err)
	}
	if bytes != 2 || count != 2 {
		t.Fatalf("after not-due and checkpoint deletion: prefix=%d, count=%d; want 2/2", bytes, count)
	}
	if err := repo.FinishCoverArtOriginalRequestWithPrefix(ctx, release, "41", token,
		originalRequestPrefix("41", `"strong"`, 3)); err != nil {
		t.Fatal(err)
	}
	var misses int
	if err := db.NewRaw(`SELECT no_progress_streak FROM cover_art_original_request_budget
		WHERE release_mbid=? AND original_id='41'`, release).Scan(ctx, &misses); err != nil || misses != 0 {
		t.Fatalf("growth beyond the seeded witness after deletion: misses=%d, err=%v; want 0", misses, err)
	}
}
