//go:build integration

package persistence

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestObservedPublicationReconciliationMissingOrStale(t *testing.T) {
	t.Parallel()
	f := newPublicationExecutionFixture(t)
	ctx := t.Context()
	visible, epoch := f.guard.ExpectedPositionID, f.guard.Epoch
	positions := addObservedReconciliationPositions(t, f, 3)
	latent, deleted, zero := positions[0], positions[1], positions[2]
	if _, err := f.db.NewRaw(`DELETE FROM release_track WHERE id=?`, deleted).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.NewRaw(`INSERT INTO publication_reconciliation_request(output_epoch,position_id) VALUES (?,?)`, epoch, zero).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return requestPublicationReconciliationWith(ctx, tx, epoch, []uuid.UUID{visible}, []string{"seed"})
	}); err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		name     string
		observed map[uuid.UUID]int64
	}{
		{"missing positive generation", map[uuid.UUID]int64{latent: 1}},
		{"missing zero generation", map[uuid.UUID]int64{latent: 0}},
		{"absence is not an existing zero generation", map[uuid.UUID]int64{zero: absentPublicationRequestGeneration}},
		{"stale visible target rolls back matching latent target", map[uuid.UUID]int64{visible: 2, latent: absentPublicationRequestGeneration}},
		{"deleted target rolls back matching visible target", map[uuid.UUID]int64{visible: 1, deleted: absentPublicationRequestGeneration}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			visibleTargets, err := recordObservedReconciliationForTest(t.Context(), f.db, epoch, tt.observed)
			if !errors.Is(err, ErrPublicationAdmissionConflict) || len(visibleTargets) != 0 {
				t.Fatalf("record observed targets = %v, %v; want admission conflict", visibleTargets, err)
			}
			var generations, dirty []int64
			if err := f.db.NewRaw(`SELECT requested_generation FROM publication_reconciliation_request
				ORDER BY requested_generation`).Scan(t.Context(), &generations); err != nil {
				t.Fatal(err)
			}
			if err := f.db.NewRaw(`SELECT generation FROM publication_reconciliation_dirty_scope
				ORDER BY generation`).Scan(t.Context(), &dirty); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(generations, []int64{0, 1}) || !slices.Equal(dirty, []int64{1}) {
				t.Fatalf("request/dirty generations after rollback = %v/%v, want [0 1]/[1]", generations, dirty)
			}
		})
	}
}

func TestObservedPublicationReconciliationConcurrentChanges(t *testing.T) {
	t.Parallel()
	f := newPublicationExecutionFixture(t)
	positions := addObservedReconciliationPositions(t, f, 3)
	epoch := f.guard.Epoch
	for i, tt := range []struct {
		name           string
		generation     int64
		deletePosition bool
	}{
		{name: "absence versus concurrent insert", generation: absentPublicationRequestGeneration},
		{name: "positive generation versus concurrent delete and replacement", generation: 1},
		{name: "absence versus concurrent position deletion", generation: absentPublicationRequestGeneration, deletePosition: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			position := positions[i]
			const insert = `INSERT INTO publication_reconciliation_request(output_epoch,position_id,requested_generation)
				VALUES (?,?,1)`
			if tt.generation > 0 {
				if _, err := f.db.NewRaw(insert, epoch, position).Exec(ctx); err != nil {
					t.Fatal(err)
				}
			}
			holder, err := f.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = holder.Rollback() }()
			var pid int
			if err := holder.NewRaw(`SELECT pg_backend_pid()`).Scan(ctx, &pid); err != nil {
				t.Fatal(err)
			}
			if tt.deletePosition {
				if _, err := holder.ExecContext(ctx, `DELETE FROM release_track WHERE id=?`, position); err != nil {
					t.Fatal(err)
				}
			} else {
				if tt.generation > 0 {
					if _, err := holder.ExecContext(ctx, `DELETE FROM publication_reconciliation_request
						WHERE output_epoch=? AND position_id=?`, epoch, position); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := holder.ExecContext(ctx, insert, epoch, position); err != nil {
					t.Fatal(err)
				}
			}
			result := make(chan error, 1)
			go func() {
				_, err := recordObservedReconciliationForTest(ctx, f.db, epoch, map[uuid.UUID]int64{position: tt.generation})
				result <- err
			}()
			waitForPublicationNamespaceBlocker(t, ctx, f.db, pid, result)
			if err := holder.Commit(); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-result:
				if !errors.Is(err, ErrPublicationAdmissionConflict) {
					t.Fatalf("record observed target = %v, want admission conflict", err)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			var generations []int64
			if err := f.db.NewRaw(`SELECT requested_generation FROM publication_reconciliation_request
				WHERE output_epoch=? AND position_id=?`, epoch, position).Scan(ctx, &generations); err != nil {
				t.Fatal(err)
			}
			var want []int64
			if !tt.deletePosition {
				want = []int64{1}
			}
			if !slices.Equal(generations, want) {
				t.Fatalf("request generations = %v, want %v", generations, want)
			}
		})
	}
}

func TestObservedPublicationReconciliationMixedSuccess(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newPublicationExecutionFixture(t)
	visible, epoch := f.guard.ExpectedPositionID, f.guard.Epoch
	latent := addObservedReconciliationPositions(t, f, 3)
	// Retain ordinary demand at a now-latent position to exercise the merge.
	if _, err := f.db.NewRaw(`INSERT INTO publication_reconciliation_request
		(output_epoch,position_id,requested_generation,requires_current)
		VALUES (?,?,3,false),(?,?,4,true),(?,?,0,false)`, epoch, latent[0], epoch, visible, epoch, latent[2]).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.NewRaw(`INSERT INTO publication_reconciliation_dirty_scope(output_epoch,position_id,scope,generation)
		VALUES (?,?,?,4)`, epoch, visible, "scope 'quoted'").Exec(ctx); err != nil {
		t.Fatal(err)
	}
	listener, err := pgx.Connect(ctx, testpostgres.URL(t, f.db))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close(ctx) }()
	if _, err := listener.Exec(ctx, `LISTEN publication_reconciliation_wake`); err != nil {
		t.Fatal(err)
	}

	got, err := recordObservedReconciliationForTest(ctx, f.db, epoch, map[uuid.UUID]int64{
		visible: 4, latent[0]: 3, latent[1]: absentPublicationRequestGeneration, latent[2]: 0,
	})
	if err != nil || !slices.Equal(got, []uuid.UUID{visible}) {
		t.Fatalf("visible targets = %v, %v; want [%v]", got, err, visible)
	}
	var rows []struct {
		PositionID                      uuid.UUID
		RequestedGeneration, Generation int64
		RequiresCurrent                 bool
		Scope                           string
	}
	if err := f.db.NewRaw(`SELECT position_id,requested_generation,generation,requires_current,scope
		FROM publication_reconciliation_request JOIN publication_reconciliation_dirty_scope USING(output_epoch,position_id)
		WHERE output_epoch=?`, epoch).Scan(ctx, &rows); err != nil {
		t.Fatal(err)
	}
	expected := map[uuid.UUID]int64{visible: 5, latent[0]: 4, latent[1]: 1, latent[2]: 1}
	if len(rows) != len(expected)*2 {
		t.Fatalf("dirty scopes = %+v, want two per target", rows)
	}
	for _, row := range rows {
		if row.RequestedGeneration != expected[row.PositionID] || row.Generation != row.RequestedGeneration ||
			row.RequiresCurrent != (row.PositionID == latent[1] || row.PositionID == latent[2]) ||
			(row.Scope != "scope 'quoted'" && row.Scope != "second") {
			t.Fatalf("incorrect request or dirty scope: %+v", row)
		}
	}
	positions := append(latent, visible)
	slices.SortFunc(positions, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for _, position := range positions {
		wake, err := listener.WaitForNotification(waitCtx)
		if err != nil || wake.Payload != epoch.String()+":"+position.String() {
			t.Fatalf("wake = %+v, %v; want wake for %v", wake, err, position)
		}
	}
}

func TestObservedPublicationReconciliationOverlappingBatches(t *testing.T) {
	t.Parallel()
	f := newPublicationExecutionFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	positions := addObservedReconciliationPositions(t, f, 3)
	epoch := f.guard.Epoch
	if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return requestPublicationReconciliationWith(ctx, tx, epoch, positions[:2], []string{"seed"})
	}); err != nil {
		t.Fatal(err)
	}

	type outcome struct {
		scope string
		err   error
	}
	start, ready := make(chan struct{}), make(chan struct{}, 2)
	done := make(chan outcome, 2)
	for i, scope := range []string{"writer-a", "writer-b"} {
		observed := map[uuid.UUID]int64{positions[i]: 1, positions[1-i]: 1, positions[2]: absentPublicationRequestGeneration}
		go func() {
			// Give both contenders a snapshot of the same starting rows so
			// the loser exercises retryable SQL errors, not only a stale read.
			err := f.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead}, func(ctx context.Context, tx bun.Tx) error {
				var snapshotEpoch uuid.UUID
				if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &snapshotEpoch); err != nil {
					return err
				}
				ready <- struct{}{}
				select {
				case <-start:
				case <-ctx.Done():
					return ctx.Err()
				}
				_, err := recordObservedPublicationReconciliationRequests(ctx, tx, epoch, observed, []string{scope})
				return err
			})
			done <- outcome{scope, err}
		}()
	}
	for range 2 {
		select {
		case <-ready:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	close(start)
	var winner string
	for range 2 {
		select {
		case result := <-done:
			if result.err == nil && winner == "" {
				winner = result.scope
				continue
			}
			var pgErr *pgconn.PgError
			if !errors.Is(result.err, ErrPublicationAdmissionConflict) ||
				!errors.As(result.err, &pgErr) || (pgErr.Code != "40P01" && pgErr.Code != "40001") {
				t.Fatalf("writer %s returned %v, want a retryable database conflict", result.scope, result.err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if winner == "" {
		t.Fatal("neither writer committed")
	}
	var rows []struct {
		PositionID                      uuid.UUID
		Scope                           string
		RequestedGeneration, Generation int64
	}
	if err := f.db.NewRaw(`SELECT position_id,scope,requested_generation,generation
		FROM publication_reconciliation_request JOIN publication_reconciliation_dirty_scope USING(output_epoch,position_id)
		WHERE output_epoch=? AND scope<>'seed'`, epoch).Scan(ctx, &rows); err != nil {
		t.Fatal(err)
	}
	want := map[uuid.UUID]int64{positions[0]: 2, positions[1]: 2, positions[2]: 1}
	for _, row := range rows {
		if row.Scope != winner || row.RequestedGeneration != want[row.PositionID] || row.Generation != row.RequestedGeneration {
			t.Fatalf("batch from %s was not the sole committed writer: %+v", winner, row)
		}
		delete(want, row.PositionID)
	}
	if len(want) != 0 {
		t.Fatalf("batch from %s is missing positions: %v", winner, want)
	}
}

func addObservedReconciliationPositions(t *testing.T, f publicationExecutionFixture, count int) []uuid.UUID {
	t.Helper()
	var positions []uuid.UUID
	if err := f.db.NewRaw(`INSERT INTO release_track(id,release_id,track_id,medium,position)
		SELECT gen_random_uuid(),release_id,track_id,medium,position+n
		FROM release_track CROSS JOIN generate_series(1,?) AS series(n) WHERE id=?
		RETURNING id`, count, f.guard.ExpectedPositionID).Scan(t.Context(), &positions); err != nil {
		t.Fatal(err)
	}
	return positions
}

func recordObservedReconciliationForTest(ctx context.Context, db *bun.DB, epoch uuid.UUID, observed map[uuid.UUID]int64) ([]uuid.UUID, error) {
	var visible []uuid.UUID
	err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var err error
		visible, err = recordObservedPublicationReconciliationRequests(ctx, tx, epoch, observed, []string{"scope 'quoted'", "second", "second"})
		return err
	})
	return visible, err
}
