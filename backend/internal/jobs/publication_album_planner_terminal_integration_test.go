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
	for _, mode := range []string{"notification", "catchup", "cover_successor", "cover_ready"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			db := testpostgres.OpenMigratedWithRiver(t)
			client, listener, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
				river.AddWorker(workers, river.WorkFunc(func(context.Context, *river.Job[persistence.PublicationAutoAlbumArgs]) error { return nil }))
				river.AddWorker(workers, river.WorkFunc(func(context.Context, *river.Job[persistence.AutomaticAlbumLyricsArgs]) error { return nil }))
				river.AddWorker(workers, river.WorkFunc(func(context.Context, *river.Job[persistence.LibraryEditionArtworkArgs]) error { return nil }))
			})
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			repo := persistence.NewSetupManagerRepository(db)
			applyID, edition := uuid.New(), uuid.New()
			releaseID, delivery := seedAutomaticAlbumArtworkRequest(t, ctx, db, applyID, edition.String())
			positions := []persistence.PublicationAutoAlbumPosition{{PositionID: uuid.New()}}
			scope, err := json.Marshal(positions)
			if err != nil {
				t.Fatal(err)
			}
			var epoch uuid.UUID
			var layout json.RawMessage
			if err := db.NewRaw(`UPDATE publication_automatic_album SET scope=?::jsonb WHERE apply_operation_id=? RETURNING output_epoch,local_layout`, string(scope), applyID).Scan(ctx, &epoch, &layout); err != nil {
				t.Fatal(err)
			}
			request := persistence.PublicationAutoAlbumRequest{ApplyOperationID: applyID, Delivery: delivery, OutputEpoch: epoch, ReleaseID: releaseID, Scope: positions, LocalLayout: layout}
			planner, err := client.Insert(ctx, persistence.PublicationAutoAlbumArgs{ApplyOperationID: applyID, Delivery: delivery}, &river.InsertOpts{Queue: persistence.PublicationAutoAlbumQueue})
			if err != nil {
				t.Fatal(err)
			}
			inputs := []persistence.AutomaticAlbumPositionInput{{PositionID: positions[0].PositionID, Fingerprint: "one", LyricsInput: json.RawMessage(`{}`)}}
			if err := repo.BeginAutomaticAlbumPrerequisites(ctx, request, inputs, client); err != nil {
				t.Fatal(err)
			}
			// A live planner must survive both a terminal notification and catchup.
			if err := repo.RecoverTerminalAutomaticAlbumPlanner(ctx, planner.Job.ID); err != nil {
				t.Fatal(err)
			}
			if err := repo.RecoverTerminalAutomaticAlbumPlanners(ctx); err != nil {
				t.Fatal(err)
			}
			var liveGrant int
			if err := db.NewRaw(`SELECT count(*) FROM publication_automatic_album WHERE apply_operation_id=? AND album_delivery=?`, applyID, delivery).Scan(ctx, &liveGrant); err != nil || liveGrant != 1 {
				t.Fatalf("live planner grant=%d err=%v", liveGrant, err)
			}
			if mode == "cover_successor" {
				if err := repo.DeferAutomaticAlbumArtwork(ctx, applyID, delivery, edition.String(), client); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "cover_ready" {
				if _, err := db.NewRaw(`DELETE FROM provider_local_release WHERE local_release_id=?`, releaseID).Exec(ctx); err != nil {
					t.Fatal(err)
				}
				if err := repo.MarkAutomaticAlbumCoverReady(ctx, applyID, delivery, uuid.Nil, client); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := db.NewRaw(`UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, planner.Job.ID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			if mode != "catchup" {
				if err := repo.RecoverTerminalAutomaticAlbumPlanner(ctx, planner.Job.ID); err != nil {
					t.Fatal(err)
				}
			}
			if err := repo.RecoverTerminalAutomaticAlbumPlanners(ctx); err != nil {
				t.Fatal(err)
			}
			if err := repo.RecoverTerminalAutomaticAlbumPlanner(ctx, planner.Job.ID); err != nil {
				t.Fatal(err)
			}
			var grantCount int
			if err := db.NewRaw(`SELECT count(*) FROM publication_automatic_album WHERE apply_operation_id=? AND album_delivery=?`, applyID, delivery).Scan(ctx, &grantCount); err != nil {
				t.Fatal(err)
			}
			var completed, failed bool
			var attributedJob int64
			if err := db.NewRaw(`SELECT completed_at IS NOT NULL,failed,job_id FROM scan_pipeline_album WHERE apply_operation_id=?`, applyID).Scan(ctx, &completed, &failed, &attributedJob); err != nil {
				t.Fatal(err)
			}
			if mode == "cover_successor" {
				var coverJob int64
				if err := db.NewRaw(`SELECT artwork_job_id FROM publication_automatic_album WHERE apply_operation_id=?`, applyID).Scan(ctx, &coverJob); err != nil {
					t.Fatal(err)
				}
				if grantCount != 1 || completed || failed || coverJob <= 0 || attributedJob != coverJob {
					t.Fatalf("successor lost: grant=%d completed=%v failed=%v cover=%d scan_job=%d", grantCount, completed, failed, coverJob, attributedJob)
				}
			} else if mode == "cover_ready" {
				ready, err := repo.AutomaticAlbumCoverAlreadyReleased(ctx, applyID, delivery)
				if err != nil || !ready || grantCount != 1 || completed || failed {
					t.Fatalf("ready successor lost: ready=%v grant=%d completed=%v failed=%v err=%v", ready, grantCount, completed, failed, err)
				}
			} else if grantCount != 0 || !completed || !failed {
				t.Fatalf("planner not settled: grant=%d completed=%v failed=%v", grantCount, completed, failed)
			}
		})
	}
}
