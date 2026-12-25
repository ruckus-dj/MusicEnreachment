//go:build integration

package persistence_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/uptrace/bun"
)

// Intervene at the actual child write, not at an earlier authority read.
type mandatoryBudgetWriteHook struct {
	db        *bun.DB
	fence     persistence.ProviderDeliveryFence
	match     string
	rollback  bool
	charge    bool
	expire    bool
	disable   bool
	authority string
	hits      int
	err       error
}

func (h *mandatoryBudgetWriteHook) BeforeQuery(ctx context.Context, event *bun.QueryEvent) context.Context {
	q := strings.ToUpper(strings.Join(strings.Fields(event.Query), " "))
	if h.hits != 0 || !strings.Contains(q, h.match) {
		return ctx
	}
	h.hits++
	writer, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	tx, err := h.db.BeginTx(writer, nil)
	if err != nil {
		h.err = err
		return ctx
	}
	defer func() { _ = tx.Rollback() }()
	if h.disable {
		_, err = tx.ExecContext(writer, `INSERT INTO catalog_policy(code,priority,enabled) VALUES ('musicbrainz',10,false)`)
	} else if h.authority != "" {
		var id string
		err = tx.NewRaw(h.authority, h.fence.OperationID).Scan(writer, &id)
		if err == nil {
			// This fixture intentionally writes raw authority rows at the
			// race barrier. Publish the scoped revision just as a production
			// authority writer would, in that same transaction.
			_, err = tx.ExecContext(writer, `UPDATE artist_search_revision
				SET base_revision=CASE WHEN last_writer=pg_current_xact_id() THEN base_revision ELSE revision END,
					last_writer=pg_current_xact_id(), revision=revision+1
				WHERE run_id=(SELECT parent_run_id FROM matching_provider_dependency WHERE request_id=?)`, h.fence.OperationID)
		}
	} else if h.expire {
		_, err = tx.ExecContext(writer, `UPDATE operation SET provider_delivery_claimed_at=clock_timestamp()-interval '6 minutes'
			WHERE id=?`, h.fence.OperationID)
	} else if h.charge {
		_, err = tx.ExecContext(writer, `UPDATE operation SET mandatory_artist_search_attempts=mandatory_artist_search_attempts+1,
			mandatory_artist_search_last_charged_epoch=? WHERE id=?`, h.fence.ExecutionEpoch, h.fence.OperationID)
	} else {
		_, err = tx.ExecContext(writer, `UPDATE operation SET provider_execution_epoch=provider_execution_epoch+1 WHERE id=?`, h.fence.OperationID)
	}
	if err == nil && !h.rollback {
		err = tx.Commit()
	}
	h.err = err
	return ctx
}

func (*mandatoryBudgetWriteHook) AfterQuery(context.Context, *bun.QueryEvent) {}

func TestMandatoryArtistSearchAuthorityDuringDebitPostgreSQL(t *testing.T) {
	t.Parallel()
	next := mandatoryArtistSearchCases(t)
	const owner = `SELECT parent_run_id FROM matching_provider_dependency WHERE request_id=?`
	for name, query := range map[string]string{
		"disabled": "",
		"parent":   `UPDATE operation SET attempt=attempt+1 WHERE id=(` + owner + `) RETURNING id::text`,
		"target": `UPDATE incoming_matching_generation SET requested_generation=requested_generation+1
			WHERE current_run_id=(` + owner + `) RETURNING group_id::text`,
		"source": `UPDATE provider_source SET endpoint='https://other.invalid'
			WHERE id=(SELECT provider_source_id FROM operation WHERE id=?) RETURNING id::text`,
	} {
		for _, rollback := range []bool{false, true} {
			t.Run(name+map[bool]string{true: "/rollback", false: "/commit"}[rollback], func(t *testing.T) {
				run := next(t)
				hook := &mandatoryBudgetWriteHook{db: run.db, fence: run.fence, rollback: rollback, authority: query, disable: name == "disabled",
					match: "UPDATE OPERATION SET MANDATORY_ARTIST_SEARCH_ATTEMPTS="}
				count, err := persistence.NewProviderCacheRepository(run.db.WithQueryHook(hook)).ReserveMandatoryArtistSearchAttempt(run.ctx, run.fence)
				want := persistence.ErrMandatoryArtistSearchStale
				if name == "disabled" {
					want = persistence.ErrCatalogDisabled
				}
				if hook.err != nil || hook.hits != 1 || (rollback && (err != nil || count != 1)) ||
					(!rollback && (!errors.Is(err, want) || count != 0)) {
					t.Fatalf("charge=%d err=%v hits=%d writer=%v", count, err, hook.hits, hook.err)
				}
				var saved int
				if err := run.db.NewRaw(`SELECT mandatory_artist_search_attempts FROM operation WHERE id=?`, run.fence.OperationID).Scan(run.ctx, &saved); err != nil || saved != count {
					t.Fatalf("saved=%d err=%v", saved, err)
				}
			})
		}
	}
}

func TestMandatoryArtistSearchChildWriteEpochRacePostgreSQL(t *testing.T) {
	t.Parallel()
	next := mandatoryArtistSearchCases(t)
	for _, action := range []string{"claim", "charge", "defer"} {
		for _, rollback := range []bool{false, true} {
			name := action + "/commit"
			if rollback {
				name = action + "/rollback"
			}
			t.Run(name, func(t *testing.T) {
				run := next(t)
				fence := run.fence
				if action == "claim" {
					run.exec(t, `UPDATE operation SET provider_delivery_claimed_at=NULL WHERE id=?`, fence.OperationID)
				}
				var beforeAttempts int
				var beforeEpoch int64
				var beforeClaim *time.Time
				if err := run.db.NewRaw(`SELECT mandatory_artist_search_attempts, provider_execution_epoch, provider_delivery_claimed_at
					FROM operation WHERE id=?`, fence.OperationID).Scan(run.ctx, &beforeAttempts, &beforeEpoch, &beforeClaim); err != nil {
					t.Fatal(err)
				}
				match := map[string]string{
					"claim":  "UPDATE OPERATION SET STATE='RUNNING', STAGE='FETCHING_PROVIDER'",
					"charge": "UPDATE OPERATION SET MANDATORY_ARTIST_SEARCH_ATTEMPTS=MANDATORY_ARTIST_SEARCH_ATTEMPTS+1",
					"defer":  "UPDATE OPERATION SET MANDATORY_ARTIST_SEARCH_RETRY_AT=GREATEST",
				}[action]
				hook := &mandatoryBudgetWriteHook{db: run.db, fence: fence, match: match, rollback: rollback}
				repo := persistence.NewProviderCacheRepository(run.db.WithQueryHook(hook))
				var err error
				var success bool
				switch action {
				case "claim":
					var got persistence.ProviderDeliveryFence
					got, _, err = repo.ClaimMandatoryArtistSearchDelivery(run.ctx, fence.OperationID, fence.Attempt, fence.RiverJobID)
					success = got.ExecutionEpoch != 0
				case "charge":
					var count int
					count, err = repo.ReserveMandatoryArtistSearchAttempt(run.ctx, fence)
					success = count == beforeAttempts+1
				case "defer":
					success, err = repo.DeferMandatoryArtistSearch(run.ctx, fence, beforeAttempts, time.Now().Add(time.Hour))
				}
				if hook.hits != 1 || hook.err != nil {
					t.Fatalf("intervening transaction: hits=%d error=%v", hook.hits, hook.err)
				}
				if rollback {
					if err != nil || !success {
						t.Fatalf("winner after rollback: success=%t err=%v", success, err)
					}
					return
				}
				if success || !errors.Is(err, persistence.ErrMandatoryArtistSearchStale) {
					t.Errorf("stale writer: success=%t err=%v", success, err)
				}
				var attempts int
				var epoch int64
				var claimed *time.Time
				if err := run.db.NewRaw(`SELECT mandatory_artist_search_attempts, provider_execution_epoch, provider_delivery_claimed_at
					FROM operation WHERE id=?`, fence.OperationID).Scan(run.ctx, &attempts, &epoch, &claimed); err != nil {
					t.Fatal(err)
				}
				if attempts != beforeAttempts || epoch != beforeEpoch+1 || (claimed == nil) != (beforeClaim == nil) ||
					(claimed != nil && !claimed.Equal(*beforeClaim)) {
					t.Errorf("stale write changed child: attempts=%d epoch=%d claim=%v; before attempts=%d epoch=%d claim=%v",
						attempts, epoch, claimed, beforeAttempts, beforeEpoch, beforeClaim)
				}
			})
		}
	}
	// The worker checks snoozing. Here the losing repository call must
	// distinguish an already charged epoch from a stale one.
	t.Run("charge/same epoch", func(t *testing.T) {
		run := next(t)
		hook := &mandatoryBudgetWriteHook{
			db: run.db, fence: run.fence, charge: true,
			match: "UPDATE OPERATION SET MANDATORY_ARTIST_SEARCH_ATTEMPTS=MANDATORY_ARTIST_SEARCH_ATTEMPTS+1",
		}
		count, err := persistence.NewProviderCacheRepository(run.db.WithQueryHook(hook)).ReserveMandatoryArtistSearchAttempt(run.ctx, run.fence)
		if hook.hits != 1 || hook.err != nil || count != 0 || !errors.Is(err, persistence.ErrMandatoryArtistSearchAlreadyReserved) {
			t.Fatalf("duplicate charge: hits=%d writer=%v count=%d err=%v", hook.hits, hook.err, count, err)
		}
		assertMandatoryArtistSearchBudget(t, run, run.fence, 1, nil)
	})
}

func TestMandatoryArtistSearchExpiredBeforeWritePostgreSQL(t *testing.T) {
	t.Parallel()
	run := prepareMandatoryArtistSearchBudget(t)
	for _, action := range []string{"charge", "defer"} {
		t.Run(action, func(t *testing.T) {
			run.exec(t, `UPDATE operation SET provider_delivery_claimed_at=clock_timestamp() WHERE id=?`, run.fence.OperationID)
			hook := &mandatoryBudgetWriteHook{db: run.db, fence: run.fence, expire: true,
				match: "UPDATE OPERATION SET MANDATORY_ARTIST_SEARCH_"}
			repo := persistence.NewProviderCacheRepository(run.db.WithQueryHook(hook))
			var err error
			if action == "charge" {
				_, err = repo.ReserveMandatoryArtistSearchAttempt(run.ctx, run.fence)
			} else {
				_, err = repo.DeferMandatoryArtistSearch(run.ctx, run.fence, 0, time.Now().Add(time.Minute))
			}
			if hook.hits != 1 || hook.err != nil || !errors.Is(err, persistence.ErrMandatoryArtistSearchExpired) {
				t.Fatalf("expired delivery: hits=%d writer=%v err=%v", hook.hits, hook.err, err)
			}
			var intact bool
			if err := run.db.NewRaw(`SELECT mandatory_artist_search_attempts=0 AND mandatory_artist_search_retry_at IS NULL
				AND mandatory_artist_search_last_charged_epoch IS NULL AND provider_execution_epoch=?
				AND provider_delivery_claimed_at < clock_timestamp()-interval '5 minutes'
				FROM operation WHERE id=?`, run.fence.ExecutionEpoch, run.fence.OperationID).Scan(run.ctx, &intact); err != nil || !intact {
				t.Fatalf("expired claim changed: intact=%v err=%v", intact, err)
			}
		})
	}
}

func TestMandatoryArtistSearchExpiresDuringWritePostgreSQL(t *testing.T) {
	for _, action := range []string{"charge", "defer"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			run := prepareMandatoryArtistSearchBudget(t)
			ctx, cancel := context.WithTimeout(run.ctx, 10*time.Second)
			defer cancel()
			writer, err := run.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = writer.Rollback() }()
			var pid int
			if err := writer.NewRaw(`SELECT pg_backend_pid()`).Scan(ctx, &pid); err != nil {
				t.Fatal(err)
			}
			run.exec(t, `UPDATE operation SET provider_delivery_claimed_at=clock_timestamp()-interval '298 seconds'
				WHERE id=?`, run.fence.OperationID)
			// This writer rolls back. The original tuple satisfies the WHERE
			// clause before waiting and is still the same tuple after expiry.
			if _, err := writer.ExecContext(ctx, `UPDATE operation SET updated_at=clock_timestamp() WHERE id=?`,
				run.fence.OperationID); err != nil {
				t.Fatal(err)
			}
			db, fence := run.db, run.fence
			repo := persistence.NewProviderCacheRepository(db)
			done := make(chan error, 1)
			go func() {
				var err error
				if action == "charge" {
					_, err = repo.ReserveMandatoryArtistSearchAttempt(ctx, fence)
				} else {
					_, err = repo.DeferMandatoryArtistSearch(ctx, fence, 0, time.Now().Add(time.Minute))
				}
				done <- err
			}()
			observedLiveWait := false
			for {
				var waiting, expired bool
				if err := db.NewRaw(`SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE ?=ANY(pg_blocking_pids(pid))
					AND query LIKE '%UPDATE operation SET mandatory_artist_search_%'),
					provider_delivery_claimed_at < clock_timestamp()-interval '5 minutes'
					FROM operation WHERE id=?`, pid, fence.OperationID).Scan(ctx, &waiting, &expired); err != nil {
					t.Fatal(err)
				}
				if expired {
					if !observedLiveWait || !waiting {
						t.Fatal("did not observe child UPDATE waiting across the expiry boundary")
					}
					break
				}
				observedLiveWait = observedLiveWait || waiting
				select {
				case err := <-done:
					t.Fatalf("finished before expiry: %v", err)
				case <-time.After(25 * time.Millisecond):
				}
			}
			if err := writer.Rollback(); err != nil {
				t.Fatal(err)
			}
			if err := <-done; !errors.Is(err, persistence.ErrMandatoryArtistSearchExpired) {
				t.Fatalf("expired while waiting: %v", err)
			}
			var intact bool
			if err := db.NewRaw(`SELECT mandatory_artist_search_attempts=0 AND mandatory_artist_search_retry_at IS NULL
				AND mandatory_artist_search_last_charged_epoch IS NULL AND provider_execution_epoch=?
				AND provider_delivery_claimed_at IS NOT NULL FROM operation WHERE id=?`,
				fence.ExecutionEpoch, fence.OperationID).Scan(ctx, &intact); err != nil || !intact {
				t.Fatalf("expired write survived rollback: intact=%t err=%v", intact, err)
			}
		})
	}
}
