//go:build integration

package persistence_test

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/uptrace/bun"
)

// Intervene immediately after the parent observation, using a separate database
// connection. A bounded update also exposes accidental parent row locking.
type parentWakeIntervention struct {
	db       *sql.DB
	runID    uuid.UUID
	commit   bool
	disabled bool
	seen     int
	locked   bool
	err      error
}

func (h *parentWakeIntervention) BeforeQuery(ctx context.Context, _ *bun.QueryEvent) context.Context {
	return ctx
}

func (h *parentWakeIntervention) AfterQuery(_ context.Context, event *bun.QueryEvent) {
	if h.disabled {
		return
	}
	query := strings.ToUpper(event.Query)
	if !strings.Contains(query, "SELECT RUN.ID AS PARENT_RUN_ID") || event.Err != nil {
		return
	}
	h.seen++
	h.locked = strings.Contains(query, "FOR UPDATE OF RUN")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		h.err = err
		return
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE matching_run SET quiesced_at=now() WHERE id=$1`, h.runID)
	if err == nil {
		var rows int64
		rows, err = result.RowsAffected()
		if err == nil && rows != 1 {
			err = fmt.Errorf("quiesce updated %d rows", rows)
		}
	}
	if err == nil && h.commit {
		err = tx.Commit()
	}
	h.err = err
}

func TestMatchingParentWakeOptimisticSettlementPostgreSQL(t *testing.T) {
	for _, commit := range []bool{true, false} {
		name := "rollback"
		if commit {
			name = "commit"
		}
		t.Run(name, func(t *testing.T) {
			f := newAutomaticMatchingTargetFenceFixture(t)
			var childID uuid.UUID
			if err := f.db.NewRaw(`SELECT request_id FROM matching_provider_dependency
				WHERE parent_run_id=? AND terminal_outcome IS NULL`, f.runID).Scan(f.ctx, &childID); err != nil {
				t.Fatal(err)
			}
			// Exercise the generic provider-dependency path rather than the
			// separate mandatory artist-search settlement protocol.
			if _, err := f.db.NewRaw(`UPDATE operation SET mandatory_artist_search=false WHERE id=?`, childID).Exec(f.ctx); err != nil {
				t.Fatal(err)
			}
			child, err := f.repository.GetOperation(f.ctx, childID)
			if err != nil || child.RiverJobID == nil || child.MandatoryArtistSearch {
				t.Fatalf("expected non-mandatory provider delivery: %+v, %v", child, err)
			}
			epoch, claimed, err := f.repository.ClaimProviderOperationDelivery(f.ctx, childID, child.Attempt, *child.RiverJobID)
			if err != nil || !claimed {
				t.Fatalf("claim provider: claimed=%v err=%v", claimed, err)
			}
			var before int
			if err := f.db.NewRaw(`SELECT count(*) FROM matching_delivery WHERE run_id=?`, f.runID).Scan(f.ctx, &before); err != nil {
				t.Fatal(err)
			}
			client := openScanEnqueueRiver(t, f.db)
			hook := &parentWakeIntervention{db: f.db.DB, runID: f.runID, commit: commit}
			f.db.AddQueryHook(hook)
			settle := func() (bool, error) {
				return f.repository.TransitionProviderOperationForDeliveryWithMatchingWake(
					f.ctx, childID, child.Attempt, *child.RiverJobID, epoch, client,
					func(op *persistence.Operation) error {
						now := time.Now().UTC()
						op.State, op.Stage, op.FinishedAt = "succeeded", "provider_response_saved", &now
						return nil
					})
			}
			if !commit {
				hook.disabled = true
				if _, err := f.db.ExecContext(f.ctx, `ALTER TABLE matching_delivery
					ADD CONSTRAINT fixture_registration_failure CHECK (false) NOT VALID`); err != nil {
					t.Fatal(err)
				}
				changed, settleErr := settle()
				if changed || settleErr == nil || !strings.Contains(settleErr.Error(), "fixture_registration_failure") {
					t.Fatalf("expected registration failure: changed=%v err=%v", changed, settleErr)
				}
				var pending bool
				var state string
				var deliveries int
				if err := f.db.NewRaw(`SELECT d.terminal_outcome IS NULL AND r.provider_wake_generation=0, o.state,
					(SELECT count(*) FROM matching_delivery WHERE run_id=d.parent_run_id)
					FROM matching_provider_dependency d JOIN operation o ON o.id=d.request_id
					JOIN matching_run r ON r.id=d.parent_run_id
					WHERE d.parent_run_id=? AND d.request_id=?`, f.runID, childID).
					Scan(f.ctx, &pending, &state, &deliveries); err != nil || !pending || state == "succeeded" || deliveries != before {
					t.Fatalf("failed settlement did not roll back: pending=%v state=%q deliveries=%d err=%v settlement=%v",
						pending, state, deliveries, err, settleErr)
				}
				if _, err := f.db.ExecContext(f.ctx, `ALTER TABLE matching_delivery DROP CONSTRAINT fixture_registration_failure`); err != nil {
					t.Fatal(err)
				}
				hook.disabled = false
			}
			changed, settleErr := settle()
			if hook.seen != 1 || hook.locked || hook.err != nil || settleErr != nil || !changed {
				t.Fatalf("parent observation: seen=%d FOR UPDATE OF run=%v independent update=%v; changed=%v settlement=%v",
					hook.seen, hook.locked, hook.err, changed, settleErr)
			}
			var outcome string
			var settled, quiesced bool
			var deliveries int
			err = f.db.NewRaw(`SELECT d.terminal_outcome,d.settled_at IS NOT NULL,r.quiesced_at IS NOT NULL,
				(SELECT count(*) FROM matching_delivery WHERE run_id=r.id)
				FROM matching_provider_dependency d JOIN matching_run r ON r.id=d.parent_run_id
				WHERE d.parent_run_id=? AND d.request_id=?`, f.runID, childID).
				Scan(f.ctx, &outcome, &settled, &quiesced, &deliveries)
			want := before + 1
			if commit {
				want = before
			}
			if err != nil || outcome != "succeeded" || !settled || quiesced != commit || deliveries != want {
				t.Fatalf("outcome=%q settled=%v quiesced=%v deliveries=%d want=%d err=%v",
					outcome, settled, quiesced, deliveries, want, err)
			}
		})
	}
}
