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
	if _, err := db.ExecContext(ctx, `INSERT INTO track_publication(position_id,epoch,generation,relative_path,ownership,actual_audio,actual_metadata,actual_assets,quality_policy_version,validated_at)
		VALUES (?,?,?,'track.flac','{}','{}','{}','{}',1,now())`, position, epoch, uuid.New()); err != nil {
		t.Fatal(err)
	}

	type result struct {
		epoch, position uuid.UUID
		guard           *persistence.PublicationReconciliationDeliveryGuard
		err             error
	}
	dispatched := make(chan result, 4)
	type catchup struct {
		guards []persistence.PublicationReconciliationDeliveryGuard
		err    error
	}
	caught := make(chan catchup, 4)
	done := make(chan struct{})
	listenerCtx, stopListener := context.WithCancel(ctx)
	go func() {
		defer close(done)
		RunPublicationReconciliationListener(listenerCtx, config, func(ctx context.Context, epoch, position uuid.UUID) error {
			guard, err := repo.ReadPendingPublicationUpdate(ctx, epoch, position)
			dispatched <- result{epoch, position, guard, err}
			return err
		}, func(ctx context.Context) error {
			guards, err := repo.ListPendingPublicationUpdates(ctx)
			caught <- catchup{guards, err}
			return err
		}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()
	defer func() { stopListener(); <-done }()
	select {
	case got := <-caught:
		if got.err != nil || len(got.guards) != 0 {
			t.Fatalf("initial catch-up = %+v, want no pending changes", got)
		}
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
	if guard, err := repo.ReadPendingPublicationUpdate(ctx, epoch, position); err != nil || guard != nil {
		t.Fatalf("rolled-back pending update = %+v, %v", guard, err)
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
		if got.epoch != epoch || got.position != position || got.guard == nil || got.err != nil {
			t.Fatalf("notification = %+v, want exact committed pending update", got)
		}
		guard := got.guard
		if guard.OutputEpoch != epoch || guard.PositionID != position || guard.ObservedGeneration <= 0 ||
			guard.OperationID != uuid.Nil || guard.RiverJobID != 0 || guard.ClaimToken != uuid.Nil ||
			guard.ApplicationAttempt != 0 || guard.RiverAttempt != 0 || guard.DeliveryEpoch != 0 {
			t.Fatalf("unexpected direct pending guard: %+v", guard)
		}
	case <-ctx.Done():
		t.Fatal("committed request did not dispatch")
	}
	var operations, jobs int
	if err := db.NewRaw(`SELECT (SELECT count(*) FROM operation WHERE kind='publication_reconcile_v1'),
		(SELECT count(*) FROM river_job WHERE kind='publication_reconcile_v1')`).Scan(ctx, &operations, &jobs); err != nil || operations != 0 || jobs != 0 {
		t.Fatalf("generic reconciliation operations=%d jobs=%d err=%v", operations, jobs, err)
	}

	// Reconnect catch-up must rediscover durable pending work even without a new
	// notification. The notification callback deliberately did not consume it.
	stopListener()
	<-done
	reconnected := make(chan catchup, 1)
	reconnectCtx, stopReconnect := context.WithCancel(ctx)
	reconnectDone := make(chan struct{})
	go func() {
		defer close(reconnectDone)
		RunPublicationReconciliationListener(reconnectCtx, config, func(context.Context, uuid.UUID, uuid.UUID) error {
			return nil
		}, func(ctx context.Context) error {
			guards, err := repo.ListPendingPublicationUpdates(ctx)
			reconnected <- catchup{guards, err}
			return err
		}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()
	defer func() { stopReconnect(); <-reconnectDone }()
	select {
	case got := <-reconnected:
		if got.err != nil || len(got.guards) != 1 || got.guards[0].OutputEpoch != epoch || got.guards[0].PositionID != position || got.guards[0].ObservedGeneration <= 0 {
			t.Fatalf("reconnect catch-up = %+v, want committed pending update", got)
		}
	case <-ctx.Done():
		t.Fatal("listener did not reconnect and catch up")
	}
}
