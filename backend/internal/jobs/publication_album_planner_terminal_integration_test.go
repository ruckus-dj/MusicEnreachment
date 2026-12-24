//go:build integration

package jobs

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestAutomaticAlbumTerminalPlannerRecoveryPostgreSQL(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"notification", "catchup", "pruned", "position_owner"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			db := testpostgres.OpenMigratedWithRiver(t)
			client, listener, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
				river.AddWorker(workers, river.WorkFunc(func(context.Context, *river.Job[persistence.PublicationAutoAlbumArgs]) error { return nil }))
			})
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			repo := persistence.NewSetupManagerRepository(db)
			repo.SetRiverInserter(client)
			applyID := uuid.New()
			delivery := insertAutomaticAlbumRequest(t, ctx, db, applyID)
			planner, err := client.Insert(ctx, persistence.PublicationAutoAlbumArgs{ApplyOperationID: applyID, Delivery: delivery}, &river.InsertOpts{Queue: persistence.PublicationAutoAlbumQueue})
			if err != nil {
				t.Fatal(err)
			}
			assertGrant := func(wantPending bool) {
				t.Helper()
				var pending, completed, failed bool
				err := db.NewRaw(`SELECT EXISTS (
					SELECT 1 FROM publication_automatic_album WHERE apply_operation_id=? AND album_delivery=?
				), completed_at IS NOT NULL, failed FROM scan_pipeline_album WHERE apply_operation_id=?`,
					applyID, delivery, applyID).Scan(ctx, &pending, &completed, &failed)
				if err != nil || pending != wantPending || completed == wantPending || failed == wantPending {
					t.Fatalf("want pending=%t: grant=%t completed=%t failed=%t err=%v", wantPending, pending, completed, failed, err)
				}
			}
			recoverNotification := func() {
				t.Helper()
				if err := repo.RecoverTerminalAutomaticAlbumPlanner(ctx, planner.Job.ID); err != nil {
					t.Fatal(err)
				}
			}
			recoverCatchup := func() {
				t.Helper()
				if err := repo.RecoverTerminalAutomaticAlbumPlanners(ctx); err != nil {
					t.Fatal(err)
				}
			}
			recoverNotification()
			recoverCatchup()
			assertGrant(true)

			if mode == "position_owner" {
				position := uuid.New()
				if _, err := db.NewRaw(`UPDATE publication_automatic_album
					SET scope=jsonb_build_array(jsonb_build_object('position_id',?::uuid)) WHERE apply_operation_id=?`,
					position, applyID).Exec(ctx); err != nil {
					t.Fatal(err)
				}
				if _, err := db.NewRaw(`INSERT INTO publication_automatic_album_position
					(apply_operation_id,album_delivery,position_id,position_job_id) VALUES (?,?,?,?)`,
					applyID, delivery, position, planner.Job.ID+1).Exec(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := db.NewRaw(`UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, planner.Job.ID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			if mode == "pruned" {
				if _, err := db.NewRaw(`DELETE FROM river_job WHERE id=?`, planner.Job.ID).Exec(ctx); err != nil {
					t.Fatal(err)
				}
			}
			wantPending := mode == "position_owner" || mode == "pruned"
			if mode == "notification" || mode == "position_owner" {
				recoverNotification()
				assertGrant(wantPending)
			}
			recoverCatchup()
			recoverNotification()
			assertGrant(wantPending)
			if mode == "pruned" {
				recoverCatchup()
				var replacements int
				err := db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=? AND queue=? AND args->>'apply_operation_id'=? AND args->>'delivery'=?`,
					(persistence.PublicationAutoAlbumArgs{}).Kind(), persistence.PublicationAutoAlbumQueue, applyID.String(), delivery.String()).Scan(ctx, &replacements)
				if err != nil || replacements != 1 {
					t.Fatalf("want exactly one scoped planner replacement: got %d, err=%v", replacements, err)
				}
			}
		})
	}
}
