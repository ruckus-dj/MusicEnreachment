//go:build integration

package jobs

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestAutomaticAlbumTerminalPlannerRecoveryPostgreSQL(t *testing.T) {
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
				scope, err := json.Marshal([]map[string]any{{
					"position_id":   uuid.New(),
					"prerequisites": map[string]any{"current_data": true, "position_job_id": planner.Job.ID + 1},
				}})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := db.NewRaw(`UPDATE publication_automatic_album SET scope=?::jsonb WHERE apply_operation_id=?`, string(scope), applyID).Exec(ctx); err != nil {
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
			wantPending := mode == "position_owner"
			if mode == "notification" || mode == "position_owner" {
				recoverNotification()
				assertGrant(wantPending)
			}
			recoverCatchup()
			recoverNotification()
			assertGrant(wantPending)
		})
	}
}
