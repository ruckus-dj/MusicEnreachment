//go:build integration

package jobs

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestPublicationReconciliationReleaseWakeAndRestartPostgreSQL(t *testing.T) {
	t.Parallel()
	for _, restart := range []bool{false, true} {
		name := "release wake"
		if restart {
			name = "missed wake restart catch-up"
		}
		t.Run(name, func(t *testing.T) {
			db := testpostgres.OpenMigratedWithRiver(t)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			repo := persistence.NewSetupManagerRepository(db)
			planner := service.NewLibraryPublications(repo, nil, nil, tools.Platform{}).
				WithPublicationCoordinator(publication.NewCoordinator())
			config, err := pgx.ParseConfig(testpostgres.URL(t, db))
			if err != nil {
				t.Fatal(err)
			}
			release, track, position, operation := uuid.New(), uuid.New(), uuid.New(), uuid.New()
			var epoch uuid.UUID
			if err := db.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &epoch); err != nil {
				t.Fatal(err)
			}
			artist := uuid.New()
			if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				for _, q := range []struct {
					sql  string
					args []any
				}{
					{`INSERT INTO local_release(id,title) VALUES (?,'release')`, []any{release}},
					{`INSERT INTO local_artist(id,name) VALUES (?,'artist')`, []any{artist}},
					{`INSERT INTO release_artist(release_id,position,artist_id,name) VALUES (?,0,?,'artist')`, []any{release, artist}},
					{`INSERT INTO local_track(id,title) VALUES (?,'track')`, []any{track}},
					{`WITH fixture_position AS (
						INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,0) RETURNING release_id, medium
					), fixture_medium AS (
						INSERT INTO release_medium(release_id,medium)
						SELECT DISTINCT release_id, medium FROM fixture_position
						ON CONFLICT (release_id,medium) DO NOTHING
					) SELECT 1 FROM fixture_position`, []any{position, release, track}},
				} {
					if _, err := tx.ExecContext(ctx, q.sql, q.args...); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			var jobID int64
			if err := db.NewRaw(`INSERT INTO river_job(kind,args,queue,state,attempt)
				VALUES ('publish_track_v1',jsonb_build_object('operation_id',?::text),'publication','running',1) RETURNING id`, operation.String()).Scan(ctx, &jobID); err != nil {
				t.Fatal(err)
			}
			if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				if _, err := tx.ExecContext(ctx, `INSERT INTO operation(id,kind,state,stage,input_snapshot,attempt,river_job_id)
					VALUES (?,'publish_track_v1','queued','queued',
					jsonb_build_object('version',1,'position_id',?::text,'output_epoch',?::text,'intent_kind','audio'),1,?)`,
					operation, position.String(), epoch.String(), jobID); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `INSERT INTO track_publication_attempt
					(operation_id,position_id,epoch,candidate_generation,intent_kind,phase,frozen_inputs,namespace_manifest)
					VALUES (?,?,?,?,'audio','queued','{}','{}')`, operation, position, epoch, uuid.New())
				return err
			}); err != nil {
				t.Fatal(err)
			}

			type event struct {
				kind string
				err  error
			}
			events := make(chan event, 16)
			start := func() (context.CancelFunc, <-chan struct{}) {
				listenerCtx, stop := context.WithCancel(ctx)
				done := make(chan struct{})
				go func() {
					defer close(done)
					RunPublicationReconciliationListener(listenerCtx, config,
						func(ctx context.Context, e, p uuid.UUID) error {
							err := planner.ApplyPendingPublicationChanges(ctx, e, p)
							events <- event{"dispatch", err}
							return err
						},
						func(ctx context.Context) error {
							err := planner.DrainPendingPublicationChanges(ctx)
							events <- event{"catch-up", err}
							return err
						}, slog.New(slog.NewTextHandler(io.Discard, nil)))
				}()
				return stop, done
			}
			wait := func(kind string) {
				t.Helper()
				select {
				case got := <-events:
					if got.kind != kind || got.err != nil {
						t.Fatalf("listener event = %+v, want successful %s", got, kind)
					}
				case <-ctx.Done():
					t.Fatalf("timed out waiting for %s", kind)
				}
			}
			stop, done := start()
			defer func() { stop(); <-done }()
			wait("catch-up")
			if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				return repo.RequestPublicationReconciliationWith(ctx, tx, epoch, []uuid.UUID{position}, []string{"source_selection"})
			}); err != nil {
				t.Fatal(err)
			}
			// The production dispatcher must consume the producer's wake while
			// the first delivery still owns the position.
			wait("dispatch")
			var requested, reconciled int64
			checkPending := func(wantReconciled int64) {
				t.Helper()
				if err := db.NewRaw(`SELECT requested_generation,reconciled_generation FROM publication_reconciliation_request
					WHERE output_epoch=? AND position_id=?`, epoch, position).Scan(ctx, &requested, &reconciled); err != nil ||
					requested != 1 || reconciled != wantReconciled {
					t.Fatalf("request generations = %d/%d, err=%v; want 1/%d", requested, reconciled, err, wantReconciled)
				}
			}
			checkPending(0)
			if restart {
				stop()
				<-done
			}
			if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				if _, err := tx.ExecContext(ctx, `DELETE FROM track_publication_attempt WHERE operation_id=?`, operation); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `UPDATE operation SET state='failed',stage='finished',safe_error='not installed',finished_at=now() WHERE id=?`, operation)
				if err != nil {
					return err
				}
				return persistence.NotifyPublicationReconciliationPosition(ctx, tx, epoch, position)
			}); err != nil {
				t.Fatal(err)
			}
			if restart {
				checkPending(0) // The release notification had no listener.
				stop, done = start()
				wait("catch-up")
			} else {
				wait("dispatch")
			}
			checkPending(1)
			var publications, attempts, operations, jobs, grants, albumPositions int
			if err := db.NewRaw(`SELECT (SELECT count(*) FROM track_publication),
				(SELECT count(*) FROM track_publication_attempt),
				(SELECT count(*) FROM operation), (SELECT count(*) FROM river_job),
				(SELECT count(*) FROM publication_automatic_album),
				(SELECT count(*) FROM publication_automatic_album_position)`).
				Scan(ctx, &publications, &attempts, &operations, &jobs, &grants, &albumPositions); err != nil ||
				publications != 0 || attempts != 0 || operations != 1 || jobs != 1 || grants != 0 || albumPositions != 0 {
				t.Fatalf("unpublished reconciliation created competing work or first grant: publications=%d attempts=%d operations=%d jobs=%d albums=%d positions=%d err=%v",
					publications, attempts, operations, jobs, grants, albumPositions, err)
			}
		})
	}
}
