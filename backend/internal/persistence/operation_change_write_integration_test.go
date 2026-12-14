//go:build integration

package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestOperationWritesNotifyOnlyCommittedChangedRowsPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, testpostgres.URL(t, db))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	if _, err := conn.Exec(ctx, "LISTEN "+pgx.Identifier{OperationChangeChannel}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	assertWakes := func(ids ...uuid.UUID) {
		t.Helper()
		// A later committed notification acts as a barrier, so checking for
		// silence doesn't depend on a sleep or on interrupting the listener.
		const marker = "test-marker"
		if _, err := db.ExecContext(ctx, `SELECT pg_notify(?, ?)`, OperationChangeChannel, marker); err != nil {
			t.Fatal(err)
		}
		want := make(map[string]bool, len(ids))
		for _, id := range ids {
			want[id.String()] = true
		}
		for {
			event, err := conn.WaitForNotification(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if event.Payload == marker {
				break
			}
			if !want[event.Payload] {
				t.Fatalf("unexpected operation wake %q", event.Payload)
			}
			delete(want, event.Payload)
		}
		if len(want) != 0 {
			t.Fatalf("missing operation wakes: %v", want)
		}
	}
	repo := NewSetupManagerRepository(db)
	first, second := uuid.New(), uuid.New()
	model := &Operation{ID: first, Kind: "refresh_genre_catalog_v1", State: "queued", Stage: "queued", InputSnapshot: json.RawMessage(`{}`)}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := repo.CreateOperationWith(ctx, tx, model); err != nil {
			return err
		}
		assertWakes()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if model.CreatedAt.IsZero() || model.UpdatedAt.IsZero() {
		t.Fatal("model INSERT did not hydrate database timestamps")
	}
	assertWakes(first)

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	const insert = `INSERT INTO operation(id,kind,state,stage,input_snapshot)
		VALUES (?,'refresh_genre_catalog_v1','queued','queued','{}'::jsonb)`
	if _, err := tx.ExecContext(ctx, operationWriteSQL(insert), second); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	assertWakes()
	if _, err := db.ExecContext(ctx, operationWriteSQL(insert), second); err != nil {
		t.Fatal(err)
	}
	assertWakes(second)

	result, err := db.ExecContext(ctx, operationWriteSQL(`UPDATE operation SET stage='refreshing' WHERE id IN (?)`),
		bun.List([]uuid.UUID{first, second, uuid.New()}))
	if err != nil {
		t.Fatal(err)
	}
	if err := requireRowsAffected(result, 2, "update operations"); err != nil {
		t.Fatal(err)
	}
	assertWakes(first, second)

	model.Stage = "finalizing"
	result, err = execOperationUpdate(ctx, db, db.NewUpdate().Model(model).Column("stage").WherePK())
	if err != nil {
		t.Fatal(err)
	}
	if err := requireRowsAffected(result, 1, "update operation model"); err != nil {
		t.Fatal(err)
	}
	assertWakes(first)
	result, err = execOperationDelete(ctx, db, db.NewDelete().Model((*Operation)(nil)).Where("id=?", uuid.New()))
	if err != nil {
		t.Fatal(err)
	}
	if err := requireRowsAffected(result, 0, "delete missing operation"); err != nil {
		t.Fatal(err)
	}
	assertWakes()

	returning := operationWriteReturningSQL(`UPDATE operation SET stage='finished' WHERE id=?`,
		"id, stage, (stage='finished') AS finished", "stage, finished")
	var stage string
	var finished bool
	if err := db.NewRaw(returning, first).Scan(ctx, &stage, &finished); err != nil {
		t.Fatal(err)
	}
	if stage != "finished" || !finished {
		t.Fatalf("custom RETURNING data: stage=%q, finished=%v", stage, finished)
	}
	assertWakes(first)
	if err := db.NewRaw(returning, uuid.New()).Scan(ctx, &stage, &finished); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("custom RETURNING on missing operation: %v", err)
	}
	assertWakes()

	result, err = execOperationDelete(ctx, db, db.NewDelete().Model((*Operation)(nil)).Where("id IN (?)", bun.List([]uuid.UUID{first, second})))
	if err != nil {
		t.Fatal(err)
	}
	if err := requireRowsAffected(result, 2, "delete operation models"); err != nil {
		t.Fatal(err)
	}
	assertWakes(first, second)
}
