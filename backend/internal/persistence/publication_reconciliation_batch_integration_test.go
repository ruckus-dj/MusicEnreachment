//go:build integration

package persistence

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestPublicationReconciliationRequestLargeFanout(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture := newPublicationExecutionFixture(t)
	db, guard := fixture.db, fixture.guard
	first, epoch := guard.ExpectedPositionID, guard.Epoch

	const latentCount = 256
	var positions []uuid.UUID
	if err := db.NewRaw(`INSERT INTO release_track(id,release_id,track_id,medium,position)
		SELECT gen_random_uuid(),release_id,track_id,medium,position+n
		FROM release_track CROSS JOIN generate_series(1,?) AS series(n) WHERE id=?
		RETURNING id`, latentCount, first).Scan(ctx, &positions); err != nil {
		t.Fatal(err)
	}
	positions = append(positions, first)
	targetCount := len(positions)
	wantWakes := make(map[string]bool, targetCount)
	for _, position := range positions {
		wantWakes[epoch.String()+":"+position.String()] = true
	}
	positions = append(positions, positions[0], first, uuid.New())
	scopes := []string{"scope 'quoted' and \\ escaped"}
	for i := range 11 {
		scopes = append(scopes, fmt.Sprintf("scope-%02d", i))
	}
	dirtyCount := targetCount * len(scopes)
	scopes = append(scopes, scopes[0])

	// One pair already exists and must be updated, not counted as skipped.
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return requestPublicationReconciliationWith(ctx, tx, epoch, []uuid.UUID{first}, scopes[:1])
	}); err != nil {
		t.Fatal(err)
	}

	listener, err := pgx.Connect(ctx, testpostgres.URL(t, db))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close(ctx) }()
	if _, err := listener.Exec(ctx, `LISTEN publication_reconciliation_wake`); err != nil {
		t.Fatal(err)
	}

	hook := new(reconciliationBatchQueryCount)
	writer := db.WithQueryHook(hook)
	record := func(result error) error {
		return writer.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			before := hook.count
			visible, err := recordPublicationReconciliationRequests(ctx, tx, epoch, positions, scopes)
			if err != nil {
				return err
			}
			if queries := hook.count - before; queries > 5 {
				return fmt.Errorf("recording %d dirty scopes executed %d statements, want at most 5", dirtyCount, queries)
			}
			if !slices.Equal(visible, []uuid.UUID{first}) {
				return fmt.Errorf("visible targets = %v, want only retained first attempt %s", visible, first)
			}
			return result
		})
	}

	rollback := errors.New("roll back writer")
	if err := record(rollback); !errors.Is(err, rollback) {
		t.Fatal(err)
	}
	var count int
	if err := db.NewRaw(`SELECT count(*) FROM publication_reconciliation_dirty_scope`).Scan(ctx, &count); err != nil || count != 1 {
		t.Fatalf("dirty scopes after rollback = %d, %v; want 1 seed row", count, err)
	}
	// The sentinel commits after the aborted request; any leaked wake would
	// arrive ahead of it. This avoids inferring silence from a short timeout.
	if _, err := db.NewRaw(`SELECT pg_notify(?, 'sentinel')`, PublicationReconciliationWakeChannel).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if wake, err := listener.WaitForNotification(waitCtx); err != nil || wake.Payload != "sentinel" {
		t.Fatalf("first wake after rollback = %+v, %v; want only sentinel", wake, err)
	}

	if err := record(nil); err != nil {
		t.Fatal(err)
	}
	for range targetCount {
		wake, err := listener.WaitForNotification(waitCtx)
		if err != nil || !wantWakes[wake.Payload] {
			t.Fatalf("unexpected wake = %+v, %v; %d expected wakes remain", wake, err, len(wantWakes))
		}
		delete(wantWakes, wake.Payload)
	}

	var counts struct {
		Requests int `bun:"requests"`
		Dirty    int `bun:"dirty"`
	}
	if err := db.NewRaw(`SELECT
		(SELECT count(*) FROM publication_reconciliation_request
		 WHERE requested_generation=CASE WHEN position_id=? THEN 2 ELSE 1 END
		   AND requires_current=(position_id<>?)) AS requests,
		(SELECT count(*) FROM publication_reconciliation_dirty_scope
		 WHERE generation=CASE WHEN position_id=? THEN 2 ELSE 1 END) AS dirty`,
		first, first, first).Scan(ctx, &counts); err != nil {
		t.Fatal(err)
	}
	if counts.Requests != targetCount || counts.Dirty != dirtyCount {
		t.Fatalf("requests/scopes with correct state = %d/%d, want %d/%d", counts.Requests, counts.Dirty, targetCount, dirtyCount)
	}
}

type reconciliationBatchQueryCount struct {
	count int
}

func (*reconciliationBatchQueryCount) BeforeQuery(ctx context.Context, _ *bun.QueryEvent) context.Context {
	return ctx
}

func (hook *reconciliationBatchQueryCount) AfterQuery(context.Context, *bun.QueryEvent) {
	hook.count++
}
