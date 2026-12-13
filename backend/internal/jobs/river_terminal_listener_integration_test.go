//go:build integration

package jobs

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestRiverTerminalListenerCommittedAndReconnect(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	for range 2 {
		if err := InstallRiverTerminalTrigger(ctx, db.DB); err != nil {
			t.Fatal(err)
		}
	}
	config, err := pgx.ParseConfig(testpostgres.URL(t, db))
	if err != nil {
		t.Fatal(err)
	}
	caught := make(chan []int64, 4)
	recovered := make(chan int64, 4)
	fail := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunRiverTerminalListener(ctx, config, func(_ context.Context, id int64) error {
			recovered <- id
			select {
			case <-fail:
				return errors.New("injected recovery failure")
			default:
				return nil
			}
		}, func(ctx context.Context) error {
			rows, err := db.DB.QueryContext(ctx, `SELECT id FROM river_job WHERE kind='scan_source_v1' AND state IN ('completed','cancelled','discarded') ORDER BY id`)
			if err != nil {
				return err
			}
			defer rows.Close()
			var ids []int64
			for rows.Next() {
				var id int64
				if err := rows.Scan(&id); err != nil {
					return err
				}
				ids = append(ids, id)
			}
			if err := rows.Err(); err != nil {
				return err
			}
			caught <- ids
			return nil
		}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()
	defer func() { cancel(); <-done }()
	waitCatchUp := func() []int64 {
		t.Helper()
		select {
		case ids := <-caught:
			return ids
		case <-ctx.Done():
			t.Fatal("timed out waiting for catch-up")
			return nil
		}
	}
	waitID := func(want int64) {
		t.Helper()
		select {
		case got := <-recovered:
			if got != want {
				t.Fatalf("recovered %d, want %d", got, want)
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for recovery")
		}
	}
	noWake := func() {
		t.Helper()
		select {
		case id := <-recovered:
			t.Fatalf("unexpected recovery for %d", id)
		case <-time.After(150 * time.Millisecond):
		}
	}
	waitCatchUp()
	insert := func(kind string) int64 {
		t.Helper()
		var id int64
		if err := db.DB.QueryRowContext(ctx, `INSERT INTO river_job(kind,args,state,queue,attempt)
			VALUES($1,'{}'::jsonb,'available','source_analysis',0) RETURNING id`, kind).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	id := insert("scan_source_v1")
	other := insert("other_v1")
	if _, err := db.DB.ExecContext(ctx, `UPDATE river_job SET state='retryable' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB.ExecContext(ctx, `UPDATE river_job SET state='completed',finalized_at=now() WHERE id=$1`, other); err != nil {
		t.Fatal(err)
	}
	noWake()
	tx, err := db.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `UPDATE river_job SET state='completed',finalized_at=now() WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	noWake()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	waitID(id)

	for _, terminal := range []string{"cancelled", "discarded"} {
		id := insert((persistence.AutomaticAlbumFirstCoverArgs{}).Kind())
		if _, err := db.DB.ExecContext(ctx, `UPDATE river_job SET state=$1,finalized_at=now() WHERE id=$2`, terminal, id); err != nil {
			t.Fatal(err)
		}
		waitID(id)
	}
	for _, kind := range []string{PublicationSourceCleanupJobKind, PublicationSourceCleanupRetryJobKind} {
		for _, terminal := range []string{"completed", "cancelled", "discarded"} {
			id := insert(kind)
			if _, err := db.DB.ExecContext(ctx, `UPDATE river_job SET state=$1,finalized_at=now() WHERE id=$2`, terminal, id); err != nil {
				t.Fatal(err)
			}
			waitID(id)
		}
	}
	for _, terminal := range []string{"discarded", "completed"} {
		id := insert(persistence.SourceAnalysisRootWakeJobKind)
		if _, err := db.DB.ExecContext(ctx, `UPDATE river_job SET state=$1,finalized_at=now() WHERE id=$2`, terminal, id); err != nil {
			t.Fatal(err)
		}
		if terminal == "discarded" {
			waitID(id)
		} else {
			noWake()
		}
	}

	// A lost delivery, unlike the pruning of an already terminal one,
	// must wake the listener even without a River row to inspect.
	for _, kind := range []string{
		"scan_source_v1",
		persistence.SourceAnalysisJobKind,
		persistence.SourceAnalysisRootWakeJobKind,
		persistence.MusicBrainzTTLBackgroundJobKind,
		(persistence.MusicBrainzArtistCardArgs{}).Kind(),
		(persistence.CurrentFallbackCalculationJobArgs{}).Kind(),
		persistence.MatchingLocalRecheckDueJobKind,
		persistence.MatchingLocalRecheckFetchJobKind,
		persistence.MatchingLocalRecheckSettlementJobKind,
		persistence.MatchingRecheckMovedFinalizeJobKind,
		(persistence.PublicationAutoAlbumArgs{}).Kind(),
		(persistence.AutomaticAlbumPositionArgs{}).Kind(),
		"publish_track_v1",
		PublicationSourceCleanupJobKind,
		PublicationSourceCleanupRetryJobKind,
	} {
		id := insert(kind)
		if _, err := db.DB.ExecContext(ctx, `DELETE FROM river_job WHERE id=$1`, id); err != nil {
			t.Fatal(err)
		}
		waitID(id)
	}
	if _, err := db.DB.ExecContext(ctx, `DELETE FROM river_job WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	noWake()

	// A failed individual handler forces reconnect and a catch-up. Commit a
	// second job in the retry interval, when no listener is subscribed.
	failed := insert("scan_source_v1")
	fail <- struct{}{}
	if _, err := db.DB.ExecContext(ctx, `UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=$1`, failed); err != nil {
		t.Fatal(err)
	}
	waitID(failed)
	duringGap := insert("scan_source_v1")
	if _, err := db.DB.ExecContext(ctx, `UPDATE river_job SET state='cancelled',finalized_at=now() WHERE id=$1`, duringGap); err != nil {
		t.Fatal(err)
	}
	ids := waitCatchUp()
	found := false
	for _, got := range ids {
		if got == duringGap {
			found = true
		}
	}
	if !found {
		t.Fatalf("catch-up did not include gap job %d: %v", duringGap, ids)
	}
}
