//go:build integration

package jobs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestAutomaticFirstCoverDurableProofPostgreSQL(t *testing.T) {
	t.Parallel()
	for _, scenario := range []struct {
		name   string
		repair bool
		orphan string
		local  bool
	}{
		{name: "a different writer repairs the current decision before settlement", repair: true},
		{name: "exhausted missing front is actionable but never absence"},
		{name: "cancelled provider delivery hands off fallback", orphan: "cancelled"},
		{name: "deleted provider delivery is replaced without claiming exhaustion", orphan: "pruned"},
		{name: "unlinked malformed witness settles without replacing the image", orphan: "cancelled", local: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			db := testpostgres.OpenMigratedWithRiver(t)
			client, listener, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
				river.AddWorker(workers, river.WorkFunc(func(context.Context, *river.Job[persistence.AutomaticAlbumFirstCoverArgs]) error { return nil }))
				river.AddWorker(workers, river.WorkFunc(func(context.Context, *river.Job[persistence.PublicationAutoAlbumArgs]) error { return nil }))
			})
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			manager := persistence.NewSetupManagerRepository(db)
			library := persistence.NewLibraryRepository(db).WithAutomaticFirstCoverWakes(client)
			applyID, editionID, positionID, trackID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
			releaseID, delivery := seedAutomaticAlbumArtworkRequest(t, ctx, db, applyID, editionID.String())
			scope := []persistence.PublicationAutoAlbumPosition{{PositionID: positionID, WorkIDs: []uuid.UUID{uuid.New()}}}
			encoded, err := json.Marshal(scope)
			if err != nil {
				t.Fatal(err)
			}
			for _, step := range []struct {
				sql  string
				args []any
			}{
				{`INSERT INTO local_track(id,title,metadata)
					VALUES (?,'Exact cover track','{"artist_credit_origin":{"version":1,"kind":"provider_position"}}')`, []any{trackID}},
				{`INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,0)`, []any{positionID, releaseID, trackID}},
			} {
				if _, err := db.ExecContext(ctx, step.sql, step.args...); err != nil {
					t.Fatal(err)
				}
			}
			if scenario.local {
				if _, err := db.ExecContext(ctx, `DELETE FROM provider_local_release WHERE local_release_id=?`, releaseID); err != nil {
					t.Fatal(err)
				}
				editionID = uuid.Nil
				var pngData bytes.Buffer
				if err := png.Encode(&pngData, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
					t.Fatal(err)
				}
				digest := sha256.Sum256(pngData.Bytes())
				if err := library.SavePublicationCoverDerivativeReady(ctx, digest[:], pngData.Bytes()); err != nil {
					t.Fatal(err)
				}
				if _, err := db.ExecContext(ctx, `INSERT INTO release_publication_cover
					(release_id,selected_generation,selected_bytes,selected_mime,selected_sha256,selected_size,automatic_source_cover)
					VALUES (?,?,?,'image/png',?,?,'{"version":1}')`,
					releaseID, uuid.New(), pngData.Bytes(), digest[:], pngData.Len()); err != nil {
					t.Fatal(err)
				}
			}
			request := persistence.PublicationAutoAlbumRequest{ApplyOperationID: applyID, Delivery: delivery, ReleaseID: releaseID, Scope: scope}
			if err := db.NewRaw(`UPDATE publication_automatic_album SET scope=?::jsonb,
				output_epoch=(SELECT output_epoch FROM publication_namespace_state WHERE singleton)
				WHERE apply_operation_id=? RETURNING output_epoch`, string(encoded), applyID).Scan(ctx, &request.OutputEpoch); err != nil {
				t.Fatal(err)
			}
			readiness := func(want bool) {
				t.Helper()
				snapshot, err := manager.ReadLibraryFirstPublicationContext(ctx, releaseID, positionID)
				if err != nil {
					t.Fatal(err)
				}
				if ready, err := manager.ReadAutomaticAlbumCurrentCover(ctx, snapshot); err != nil || ready != want {
					t.Fatalf("readiness = %t, %v; want %t", ready, err, want)
				}
			}
			readiness(false)
			for range 2 {
				if ok, err := manager.EnqueueAutomaticAlbumFirstCover(ctx, request, positionID, editionID, client); err != nil || !ok {
					t.Fatalf("request missing cover: %t, %v", ok, err)
				}
			}
			args := persistence.AutomaticAlbumFirstCoverArgs{
				ApplyOperationID: applyID, Delivery: delivery, ReleaseID: releaseID, EditionID: editionID, PositionID: positionID,
			}
			var execution persistence.AutomaticAlbumJobExecution
			var jobs []int64
			if err := db.NewRaw(`SELECT id FROM river_job WHERE kind=?`, args.Kind()).Scan(ctx, &jobs); err != nil || len(jobs) != 1 {
				t.Fatalf("request replay duplicated acquisition: jobs=%v, error=%v", jobs, err)
			}
			execution.ID = jobs[0]
			if err := db.NewRaw(`UPDATE river_job SET state='running',attempt=1,attempted_at=clock_timestamp()
				WHERE id=? RETURNING attempt,attempted_at`, execution.ID).Scan(ctx, &execution.Attempt, &execution.AttemptedAt); err != nil {
				t.Fatal(err)
			}
			if !scenario.local {
				if err := library.RecordCoverArtArchiveFrontError(ctx, editionID.String(), "temporary failure"); err != nil {
					t.Fatal(err)
				}
			}
			readiness(false)
			if err := manager.RecoverTerminalAutomaticAlbumPlanners(ctx); err != nil {
				t.Fatal(err)
			}
			switch scenario.orphan {
			case "cancelled", "pruned":
				if err := InstallRiverTerminalTrigger(ctx, db.DB); err != nil {
					t.Fatal(err)
				}
				config, err := pgx.ParseConfig(testpostgres.URL(t, db))
				if err != nil {
					t.Fatal(err)
				}
				listenCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
				listening, done := make(chan struct{}), make(chan struct{})
				recovered := make(chan error, 1)
				go func() {
					defer close(done)
					RunRiverTerminalListener(listenCtx, config, func(ctx context.Context, jobID int64) error {
						err := manager.RecoverAutomaticFirstCoverDeliveries(ctx, jobID, client)
						if jobID == execution.ID {
							recovered <- err
						}
						return err
					}, func(context.Context) error {
						select {
						case <-listening:
						default:
							close(listening)
						}
						return nil
					}, nil)
				}()
				defer func() { cancel(); <-done }()
				select {
				case <-listening:
				case <-listenCtx.Done():
					t.Fatal("terminal listener did not subscribe")
				}
				mutation := `UPDATE river_job SET state='cancelled',finalized_at=now() WHERE id=?`
				if scenario.orphan == "pruned" {
					mutation = `DELETE FROM river_job WHERE id=?`
				}
				if _, err := db.ExecContext(ctx, mutation, execution.ID); err != nil {
					t.Fatal(err)
				}
				select {
				case err := <-recovered:
					if err != nil {
						t.Fatal(err)
					}
				case <-listenCtx.Done():
					t.Fatal("lost or terminal cover delivery did not wake live recovery")
				}
			default:
				deliveryCtx, settled := deliverydiagnostic.WithOutcome(ctx)
				deliveryCtx = deliverydiagnostic.WithExecutionStamp(deliveryCtx, deliverydiagnostic.ExecutionStamp{
					JobID: execution.ID, Attempt: execution.Attempt, AttemptedAt: *execution.AttemptedAt,
				})
				facts := deliverydiagnostic.Facts{Reason: "http_deadline", Impact: deliverydiagnostic.ImpactFallback}
				outputToCommit := deliverydiagnostic.DeliveryOutput{Facts: facts}
				if err := manager.FinishAutomaticAlbumFirstCover(deliveryCtx, args, execution, true, client, &outputToCommit); err != nil {
					t.Fatal(err)
				}
				if result, ok := settled(); !ok || result.Reason != facts.Reason || !deliverydiagnostic.FailureWasPersisted(deliveryCtx) {
					t.Fatalf("committed cover diagnostic not reported: %+v, %t", result, ok)
				}
				var output struct {
					Reason   string
					Position string
					Failed   bool
				}
				if err := db.NewRaw(`SELECT metadata->'output'->>'delivery_reason' AS reason,
					metadata->'output'->'delivery_object'->>'id' AS position,
					(metadata->'output'->>'delivery_failed')::boolean AS failed FROM river_job WHERE id=?`,
					execution.ID).Scan(ctx, &output); err != nil ||
					output.Reason != facts.Reason || output.Position != positionID.String() || !output.Failed {
					t.Fatalf("cover evidence not stored with the settled demand: %+v, %v", output, err)
				}
			}
			if scenario.orphan != "" && !scenario.local {
				var fallback bool
				if err := db.NewRaw(`SELECT COALESCE((job.args->>'fallback')::boolean,false)
					FROM publication_automatic_album_cover_demand demand JOIN river_job job ON job.id=demand.job_id
					WHERE demand.apply_operation_id=? AND job.kind=? AND job.id<>? AND job.state='available'`, applyID, args.Kind(), execution.ID).
					Scan(ctx, &fallback); err != nil || fallback != (scenario.orphan == "cancelled") {
					t.Fatalf("recovered cover delivery fallback=%t: %v", fallback, err)
				}
				readiness(false)
				return
			}
			if !scenario.repair {
				if _, err := manager.EnqueueAutomaticAlbumFirstCover(ctx, request, positionID, editionID, client); !errors.Is(err, persistence.ErrAutomaticAlbumFirstCoverUnavailable) {
					t.Fatalf("unrepaired exhaustion = %v", err)
				}
				var failed bool
				if err := db.NewRaw(`SELECT failed AND completed_at IS NOT NULL AND artwork_failure_reason=? AND artwork_failure_release_id=?
					FROM scan_pipeline_album WHERE apply_operation_id=?`, persistence.ScanPipelineAutomaticAlbumCoverUnavailable, releaseID, applyID).
					Scan(ctx, &failed); err != nil || !failed {
					t.Fatalf("terminal scan cover action = %t, %v", failed, err)
				}
				readiness(false)
				if scenario.local {
					cover, err := library.ReadReleaseCover(ctx, releaseID)
					if err != nil || cover.SelectedGeneration == nil || cover.Revision != 1 {
						t.Fatalf("exhaustion did not preserve the unproven image: %+v, %v", cover.SelectedGeneration, err)
					}
				}
				var newBudgets int
				if err := db.NewRaw(`SELECT count(*) FROM river_job WHERE kind=? AND id<>?`, args.Kind(), execution.ID).Scan(ctx, &newBudgets); err != nil || newBudgets != 0 {
					t.Fatalf("recovery renewed exact cover budget: jobs=%d, err=%v", newBudgets, err)
				}
				return
			}
			var lastWake int64
			if err := db.NewRaw(`SELECT job_id FROM scan_pipeline_album WHERE apply_operation_id=?`, applyID).Scan(ctx, &lastWake); err != nil {
				t.Fatal(err)
			}
			assertWoke := func() {
				t.Helper()
				var latest int64
				if err := db.NewRaw(`SELECT job.id FROM scan_pipeline_album album JOIN river_job job ON job.id=album.job_id
					WHERE album.apply_operation_id=? AND job.kind=? AND job.queue=?`, applyID,
					(persistence.PublicationAutoAlbumArgs{}).Kind(), persistence.PublicationAutoAlbumQueue).
					Scan(ctx, &latest); err != nil || latest == lastWake {
					t.Fatalf("committed cover fact did not wake the dispatcher: previous=%d latest=%d err=%v", lastWake, latest, err)
				}
				lastWake = latest
			}
			var pngData bytes.Buffer
			if err := png.Encode(&pngData, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
				t.Fatal(err)
			}
			// A failed dispatcher wake must roll back the exact front fact.
			failingWriter := persistence.NewLibraryRepository(db).WithAutomaticFirstCoverWakes(prerequisiteFailInserter{})
			if err := failingWriter.SaveCoverArtArchiveFront(ctx, editionID.String(), "", pngData.Bytes(), "image/png"); err == nil {
				t.Fatal("expected writer to fail atomically with the dispatcher wake")
			}
			result, err := library.ReadCoverArtArchiveFront(ctx, editionID.String())
			if err != nil || result.Status == persistence.CoverArtArchiveFrontPresent {
				t.Fatalf("failed writer committed front: %+v, %v", result, err)
			}
			if err := library.SaveCoverArtArchiveFront(ctx, editionID.String(), "", pngData.Bytes(), "image/png"); err != nil {
				t.Fatal(err)
			}
			assertWoke()
			readiness(false)
			if err := library.SelectAutomaticFirstCover(ctx, releaseID, editionID, 1, pngData.Bytes(), "image/png"); err != nil {
				t.Fatal(err)
			}
			assertWoke()
			readiness(false)
			digest := sha256.Sum256(pngData.Bytes())
			if err := library.SavePublicationCoverDerivativeReady(ctx, digest[:], pngData.Bytes()); err != nil {
				t.Fatal(err)
			}
			assertWoke()
			readiness(true)
			if _, err := manager.EnqueueAutomaticAlbumFirstCover(ctx, request, positionID, editionID, client); !errors.Is(err, persistence.ErrPublicationAlbumArtworkChanged) {
				t.Fatalf("terminal delivery overruled repaired current proof: %v", err)
			}
			var pending bool
			if err := db.NewRaw(`SELECT completed_at IS NULL AND NOT failed FROM scan_pipeline_album WHERE apply_operation_id=?`, applyID).
				Scan(ctx, &pending); err != nil || !pending {
				t.Fatalf("repaired demand was settled as failed: open=%t, %v", pending, err)
			}
		})
	}
}
