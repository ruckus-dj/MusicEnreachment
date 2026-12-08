//go:build integration

package jobs

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestPublicationReconciliationListenerCommittedRequestPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	repo := persistence.NewSetupManagerRepository(db)
	client, err := river.NewClient(riverdatabasesql.New(db.DB), &river.Config{})
	if err != nil {
		t.Fatal(err)
	}
	config, err := pgx.ParseConfig(testpostgres.URL(t, db))
	if err != nil {
		t.Fatal(err)
	}
	release, track, position, artist, recording := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	queries := []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO local_release(id,title) VALUES (?,'listener')`, []any{release}},
		{`INSERT INTO local_track(id,title) VALUES (?,'track')`, []any{track}},
		{`INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,0)`, []any{position, release, track}},
		{`INSERT INTO local_artist(id,name) VALUES (?,'artist')`, []any{artist}},
		{`INSERT INTO local_recording(id,title) VALUES (?,'track')`, []any{recording}},
		{`INSERT INTO recording_artist(recording_id,position,artist_id,name,name_join_phrase) VALUES (?,0,?,'artist','')`, []any{recording, artist}},
		{`UPDATE release_track SET recording_id=? WHERE id=?`, []any{recording, position}},
		{`INSERT INTO track_artist(track_id,artist_id,position,name,name_join_phrase) VALUES (?,?,0,'artist','')`, []any{track, artist}},
		{`INSERT INTO release_artist(release_id,position,artist_id,name,name_join_phrase) VALUES (?,0,?,'artist','')`, []any{release, artist}},
		{`UPDATE local_track SET metadata=jsonb_set(metadata,'{artist_credit_origin}','{"version":1,"kind":"recording_fallback"}'::jsonb,true) WHERE id=?`, []any{track}},
	}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		for _, query := range queries {
			if _, err := tx.ExecContext(ctx, query.sql, query.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var epoch uuid.UUID
	if err := db.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &epoch); err != nil {
		t.Fatal(err)
	}

	type result struct {
		epoch, position uuid.UUID
		changed         bool
		err             error
	}
	dispatched := make(chan result, 4)
	caught := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunPublicationReconciliationListener(ctx, config, func(ctx context.Context, epoch, position uuid.UUID) error {
			changed, err := repo.DispatchPublicationReconciliationPosition(ctx, epoch, position, client)
			dispatched <- result{epoch, position, changed, err}
			return err
		}, func(context.Context) error {
			caught <- struct{}{}
			return nil // No timer or catch-up dispatch can mask a lost wake.
		}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()
	defer func() { cancel(); <-done }()
	select {
	case <-caught:
	case <-ctx.Done():
		t.Fatal("listener did not subscribe")
	}

	rollback := errors.New("rollback request")
	err = db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := repo.RequestPublicationReconciliationWith(ctx, tx, epoch, []uuid.UUID{position}, []string{"album"}); err != nil {
			return err
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatalf("rollback: %v", err)
	}
	select {
	case got := <-dispatched:
		t.Fatalf("rolled-back request dispatched: %+v", got)
	case <-time.After(150 * time.Millisecond):
	}

	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return repo.RequestPublicationReconciliationWith(ctx, tx, epoch, []uuid.UUID{position}, []string{"album"})
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-dispatched:
		if got.epoch != epoch || got.position != position || !got.changed || got.err != nil {
			t.Fatalf("dispatch = %+v, want exact committed identity and a job", got)
		}
	case <-ctx.Done():
		t.Fatal("committed request did not dispatch")
	}
	var count int
	if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=?`, persistence.PublicationReconciliationOperationKind).Scan(ctx, &count); err != nil || count != 1 {
		t.Fatalf("reconciliation jobs=%d err=%v", count, err)
	}
}
