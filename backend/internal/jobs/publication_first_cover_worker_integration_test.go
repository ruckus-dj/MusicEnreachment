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
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/coverart"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestAutomaticFirstCoverGetsNextSharedCAAPermit(t *testing.T) {
	// This test observes the process-global CAA pool, so it must run serially.
	for _, cancelWaiting := range []bool{false, true} {
		name := "first cover precedes older ordinary waiter"
		if cancelWaiting {
			name = "cancelled first cover leaves next permit to ordinary waiter"
		}
		t.Run(name, func(t *testing.T) {
			db := testpostgres.OpenMigratedWithRiver(t)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			holder, ordinary, edition, apply := uuid.New(), uuid.New(), uuid.New(), uuid.New()
			releaseID, delivery := seedAutomaticAlbumArtworkRequest(t, ctx, db, apply, edition.String())
			_, pngBytes, _, _ := independentFrontArchive(t, edition.String())
			releasePermit := make(chan struct{})
			starts := make(chan string, 3)
			var active, maxActive atomic.Int32
			transport := testArchiveTransport(func(req *http.Request) (*http.Response, error) {
				inflight := active.Add(1)
				for {
					prior := maxActive.Load()
					if prior >= inflight || maxActive.CompareAndSwap(prior, inflight) {
						break
					}
				}
				defer active.Add(-1)
				select {
				case starts <- req.URL.Path:
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
				if req.URL.Path == "/release/"+holder.String()+"/front" {
					select {
					case <-releasePermit:
					case <-req.Context().Done():
						return nil, req.Context().Err()
					}
				}
				return &http.Response{
					StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"image/png"}},
					Body: io.NopCloser(bytes.NewReader(pngBytes)), ContentLength: int64(len(pngBytes)), Request: req,
				}, nil
			})
			repository := persistence.NewLibraryRepository(db)
			provider := service.NewProviderArtwork(repository, coverart.NewClient(&http.Client{Transport: transport}), nil)
			preparer := &busyFirstCoverFixture{provider: provider}
			client, listener, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
				river.AddWorker(workers, NewLibraryEditionArtworkWorker(provider))
				river.AddWorker(workers, NewAutomaticAlbumFirstCoverWorker(preparer, preparer, nil))
			})
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			wakes := make(chan struct{}, 1)
			coverart.SetRequestPoolObserver(func() {
				select {
				case wakes <- struct{}{}:
				default:
				}
			})
			defer coverart.SetRequestPoolObserver(nil)
			waitForPool := func(waiting int) {
				t.Helper()
				for {
					busy, limit, waiters := coverart.RequestPoolUsage()
					if limit == 1 && busy == 1 && waiters == waiting {
						return
					}
					select {
					case <-wakes:
					case <-ctx.Done():
						t.Fatalf("want %d CAA waiters; busy=%d limit=%d waiting=%d", waiting, busy, limit, waiters)
					}
				}
			}
			nextStart := func(mbid uuid.UUID) {
				t.Helper()
				select {
				case got := <-starts:
					if want := "/release/" + mbid.String() + "/front"; got != want {
						t.Fatalf("CAA started %s, want %s", got, want)
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			events, unsubscribe := client.Subscribe(river.EventKindJobCompleted, river.EventKindJobCancelled, river.EventKindJobFailed)
			defer unsubscribe()
			if err := client.Start(ctx); err != nil {
				t.Fatal(err)
			}
			defer stopRiverClient(t, client)
			defer cancel()
			background, err := client.Insert(ctx, service.LibraryEditionArtworkArgs{ReleaseMBID: holder.String(), FrontOnly: true},
				persistence.ReleaseArtworkInsertOpts(3))
			if err != nil {
				t.Fatal(err)
			}
			nextStart(holder)
			ordinaryResult := make(chan error, 1)
			go func() {
				// A separate client still uses the same process-wide CAA permit.
				archive := coverart.NewClient(&http.Client{Transport: transport})
				_, err := archive.DownloadFront(ctx, ordinary.String(), io.Discard)
				ordinaryResult <- err
			}()
			waitForPool(1)
			position := uuid.New()
			var firstCover *rivertype.JobInsertResult
			err = db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				firstCover, err = client.InsertTx(ctx, tx.Tx, persistence.AutomaticAlbumFirstCoverArgs{
					ApplyOperationID: apply, Delivery: delivery, ReleaseID: releaseID, EditionID: edition, PositionID: position,
				}, &river.InsertOpts{Queue: persistence.LibraryFirstCoversQueue, MaxAttempts: 5, Priority: 1})
				if err != nil {
					return err
				}
				_, err = tx.ExecContext(ctx, `UPDATE publication_automatic_album SET scope=jsonb_build_array(jsonb_build_object('position_id',?::text))
					WHERE apply_operation_id=?;
					INSERT INTO publication_automatic_album_cover_demand(apply_operation_id,album_delivery,position_id,edition_id,job_id)
					VALUES (?,?,?,?,?)`, position, apply, apply, delivery, position, edition, firstCover.Job.ID)
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			// A waiter exists while the edition River queue is still held by
			// the first request. The older ordinary waiter remains queued.
			waitForPool(2)
			if cancelWaiting {
				if _, err := client.JobCancel(ctx, firstCover.Job.ID); err != nil {
					t.Fatal(err)
				}
				waitForPool(1)
			}
			close(releasePermit)
			if !cancelWaiting {
				nextStart(edition)
			}
			nextStart(ordinary)
			select {
			case err := <-ordinaryResult:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			want := map[int64]river.EventKind{background.Job.ID: river.EventKindJobCompleted, firstCover.Job.ID: river.EventKindJobCompleted}
			if cancelWaiting {
				want[firstCover.Job.ID] = river.EventKindJobCancelled
			}
			for len(want) > 0 {
				select {
				case event := <-events:
					if want[event.Job.ID] != event.Kind {
						t.Fatalf("unexpected settlement %v for job %d; awaiting %v", event.Kind, event.Job.ID, want)
					}
					delete(want, event.Job.ID)
				case <-ctx.Done():
					t.Fatalf("River settlements %v: %v", want, ctx.Err())
				}
			}
			if maxActive.Load() != 1 || preparer.fallbacks.Load() != 0 || cancelWaiting && preparer.settlements.Load() != 0 {
				t.Fatalf("invalid wire concurrency or fallback after waiting: concurrent=%d fallbacks=%d settlements=%d",
					maxActive.Load(), preparer.fallbacks.Load(), preparer.settlements.Load())
			}
		})
	}
}

func TestAutomaticFirstCoverDurableProofPostgreSQL(t *testing.T) {
	t.Parallel()
	for _, scenario := range []struct {
		name   string
		repair bool
		orphan string
		local  bool
		legacy bool
	}{
		{name: "a different writer repairs the current decision before settlement", repair: true},
		{name: "manual choice supersedes detached lookup", orphan: "manual"},
		{name: "last failed resume owes only fallback after pruning", orphan: "resume"},
		{name: "exhausted missing front is actionable but never absence"},
		{name: "cancelled provider delivery hands off fallback", orphan: "cancelled"},
		{name: "deleted provider delivery is replaced without claiming exhaustion", orphan: "pruned"},
		{name: "unlinked malformed witness settles without replacing the image", orphan: "cancelled", local: true},
		{name: "exact legacy delivery can still settle diagnostics", legacy: true},
		{name: "exact legacy delivery is recovered only after termination", legacy: true, orphan: "cancelled"},
		{name: "mismatched legacy delivery is replaced without claiming exhaustion", legacy: true, orphan: "mismatched"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			db := testpostgres.OpenMigratedWithRiver(t)
			client, listener, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
				river.AddWorker(workers, &ttlDiscardWorker{})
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
				{`WITH fixture_position AS (
					INSERT INTO release_track(id,release_id,track_id,position) VALUES (?,?,?,0) RETURNING release_id, medium
				), fixture_medium AS (
					INSERT INTO release_medium(release_id,medium)
					SELECT DISTINCT release_id, medium FROM fixture_position
					ON CONFLICT (release_id,medium) DO NOTHING
				) SELECT 1 FROM fixture_position`, []any{positionID, releaseID, trackID}},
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
			if scenario.repair {
				verifyConcurrentAlbumDemand(t, ctx, client, func(ctx context.Context, inserter persistence.RiverInserter) (bool, error) {
					return manager.EnqueueAutomaticAlbumFirstCover(ctx, request, positionID, editionID, inserter)
				})
			}
			for range 2 {
				if ok, err := manager.EnqueueAutomaticAlbumFirstCover(ctx, request, positionID, editionID, client); err != nil || !ok {
					t.Fatalf("request missing cover: %t, %v", ok, err)
				}
			}
			args := persistence.AutomaticAlbumFirstCoverArgs{
				ApplyOperationID: applyID, Delivery: delivery, ReleaseID: releaseID, EditionID: editionID, PositionID: positionID,
			}
			var execution persistence.AutomaticAlbumJobExecution
			var jobs []struct {
				ID          int64
				Queue       string
				MaxAttempts int
				Priority    int
			}
			if err := db.NewRaw(`SELECT id,queue,max_attempts,priority FROM river_job WHERE kind=?`, args.Kind()).Scan(ctx, &jobs); err != nil || len(jobs) != 1 {
				t.Fatalf("request replay duplicated acquisition: jobs=%v, error=%v", jobs, err)
			}
			job := jobs[0]
			if job.Queue != persistence.LibraryFirstCoversQueue || job.MaxAttempts != 5 || job.Priority != 1 {
				t.Fatalf("first-cover delivery shape = %+v", job)
			}
			execution.ID = job.ID
			if err := db.NewRaw(`UPDATE river_job SET state='running',attempt=1,attempted_at=clock_timestamp()
				WHERE id=? RETURNING attempt,attempted_at`, execution.ID).Scan(ctx, &execution.Attempt, &execution.AttemptedAt); err != nil {
				t.Fatal(err)
			}
			if scenario.orphan == "manual" || scenario.orphan == "resume" {
				// Exercise the real demand through the gap between handoff and ACK.
				registry := settings.New(persistence.NewSettingsRepository(db), nil)
				if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", "https://provider.invalid"); err != nil {
					t.Fatal(err)
				}
				row, err := client.JobGet(ctx, execution.ID)
				if err != nil {
					t.Fatal(err)
				}
				work, err := WithMusicBrainzDelivery(ctx, db, client, row)
				if err != nil {
					t.Fatal(err)
				}
				manager.SetRiverInserter(client)
				fetch := service.NewProviderFetchService(registry, nil, persistence.NewProviderCacheRepository(db)).
					WithDurableOperations(manager, client)
				state, err := library.ReadCoverArtArchiveRelease(ctx, editionID.String())
				if err != nil {
					t.Fatal(err)
				}
				order := []string{"apple_music", "caa"}
				work, err = state.WithFrontGuard(work, order, false)
				if err != nil {
					t.Fatal(err)
				}
				if err := persistence.MediaPolicy(work, order); err != nil {
					t.Fatal(err)
				}
				if _, err := fetch.LookupReleaseURLRelations(work, editionID.String()); !errors.Is(err, persistence.ErrMediaHandoff) {
					t.Fatalf("missing media handoff: %v", err)
				}
				if err := manager.FinishAutomaticAlbumFirstCover(ctx, args, execution, true, client, nil); err != nil {
					t.Fatal(err)
				}
				var op uuid.UUID
				var attempt int
				if err := db.NewRaw(`SELECT mb_operation_id,mb_attempt FROM publication_automatic_album_cover_demand
					WHERE job_id=? AND NOT exhausted AND NOT fallback AND mb_checkpoint->>'stage'='waiting'
					AND planner_wake_generation IS NULL`, execution.ID).Scan(ctx, &op, &attempt); err != nil {
					t.Fatal(err)
				}
				if _, err := db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, execution.ID); err != nil {
					t.Fatal(err)
				}
				if err := manager.RecoverAutomaticFirstCoverDeliveries(ctx, execution.ID, client); err != nil {
					t.Fatal(err)
				}
				if ok, err := manager.EnqueueAutomaticAlbumFirstCover(ctx, request, positionID, editionID, client); err != nil || !ok {
					t.Fatalf("waiting cover lost its demand: %t, %v", ok, err)
				}
				if scenario.orphan == "resume" {
					if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
						return persistence.ResolveMediaLookupTx(ctx, tx, client, op, attempt, "failure", "")
					}); err != nil {
						t.Fatal(err)
					}
					var id int64
					if err := db.NewRaw(`UPDATE river_job SET state='running',attempt=max_attempts,attempted_at=clock_timestamp()
						WHERE kind=? AND state='available' RETURNING id`, args.Kind()).Scan(ctx, &id); err != nil {
						t.Fatal(err)
					}
					last, err := client.JobGet(ctx, id)
					if err != nil {
						t.Fatal(err)
					}
					middleware := musicBrainzDeliveryMiddleware(db, func() persistence.RiverInserter { return client })
					var snooze *river.JobSnoozeError
					if err := middleware(ctx, last, func(context.Context) error { return river.JobSnooze(time.Second) }); !errors.As(err, &snooze) {
						t.Fatalf("snooze spent final attempt: %v", err)
					}
					if err := middleware(ctx, last, func(context.Context) error { return persistence.ErrMediaStorage }); err != persistence.ErrMediaStorage {
						t.Fatalf("last resume failure: %v", err)
					}
					if _, err := db.ExecContext(ctx, `DELETE FROM river_job WHERE id=?`, id); err != nil {
						t.Fatal(err)
					}
					if err := manager.RecoverAutomaticFirstCoverDeliveries(ctx, 0, client); err != nil {
						t.Fatal(err)
					}
					var fallback bool
					if err := db.NewRaw(`SELECT d.fallback AND NOT d.exhausted AND d.mb_checkpoint IS NULL
						AND j.args->>'fallback'='true' AND (SELECT count(*) FROM river_job WHERE kind=?)=1
						FROM publication_automatic_album_cover_demand d JOIN river_job j ON j.id=d.job_id
						WHERE d.apply_operation_id=?`, args.Kind(), applyID).Scan(ctx, &fallback); err != nil || !fallback {
						t.Fatalf("spent provider budget restored: %v", err)
					}
					return
				}
				var data bytes.Buffer
				if err := png.Encode(&data, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
					t.Fatal(err)
				}
				generation := uuid.New()
				if _, err := library.SetPendingReleaseCover(ctx, releaseID, 1, generation, data.Bytes(), "image/png"); err != nil {
					t.Fatal(err)
				}
				if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
					return persistence.ResolveMediaLookupTx(ctx, tx, client, op, attempt, "failure", "")
				}); err != nil {
					t.Fatal(err)
				}
				var detached bool
				if err := db.NewRaw(`SELECT job_id IS NULL AND mb_operation_id IS NULL AND mb_attempt IS NULL AND mb_checkpoint IS NULL
					AND NOT exhausted AND NOT fallback AND NOT EXISTS (SELECT 1 FROM river_job WHERE kind=?)
					FROM publication_automatic_album_cover_demand WHERE apply_operation_id=?`, args.Kind(), applyID).
					Scan(ctx, &detached); err != nil || !detached {
					t.Fatalf("superseded media resumed: %v", err)
				}
				cover, err := library.ReadReleaseCover(ctx, releaseID)
				if err != nil || cover.Mode != "manual" || cover.PendingGeneration == nil || *cover.PendingGeneration != generation {
					t.Fatalf("manual choice lost: %v", err)
				}
				return
			}
			if scenario.legacy {
				if _, err := db.ExecContext(ctx, `UPDATE river_job SET queue=? WHERE id=?`, persistence.LibraryReleaseCoversQueue, execution.ID); err != nil {
					t.Fatal(err)
				}
				if err := manager.RecoverAutomaticFirstCoverDeliveries(ctx, 0, client); err != nil {
					t.Fatal(err)
				}
				if ok, err := manager.EnqueueAutomaticAlbumFirstCover(ctx, request, positionID, editionID, client); err != nil || !ok {
					t.Fatalf("request with running legacy cover: %t, %v", ok, err)
				}
				var exact bool
				if err := db.NewRaw(`SELECT job.id=? AND job.queue=? AND job.state='running' AND job.attempt=?
					AND job.attempted_at=? AND (SELECT count(*) FROM river_job WHERE kind=?)=1
					FROM publication_automatic_album_cover_demand demand JOIN river_job job ON job.id=demand.job_id
					WHERE demand.apply_operation_id=?`, execution.ID, persistence.LibraryReleaseCoversQueue,
					execution.Attempt, execution.AttemptedAt, args.Kind(), applyID).Scan(ctx, &exact); err != nil || !exact {
					t.Fatalf("exact legacy cover was replaced or changed: %t, %v", exact, err)
				}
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
			case "mismatched":
				if _, err := db.ExecContext(ctx, `UPDATE river_job SET args=jsonb_set(args, '{position_id}', to_jsonb(?::text))
					WHERE id=?`, uuid.NewString(), execution.ID); err != nil {
					t.Fatal(err)
				}
				if err := manager.RecoverAutomaticFirstCoverDeliveries(ctx, 0, client); err != nil {
					t.Fatal(err)
				}
			case "cancelled", "pruned":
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
				if scenario.orphan == "pruned" {
					// River does not allow deleting a running job. Model
					// interruption before requesting deletion.
					if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='retryable' WHERE id=?`, execution.ID); err != nil {
						t.Fatal(err)
					}
					if _, err := testRiverChangeDriver(db.DB).GetExecutor().JobDelete(ctx, &riverdriver.JobDeleteParams{ID: execution.ID}); err != nil {
						t.Fatal(err)
					}
				} else {
					settleTestRiverJob(t, ctx, db.DB, execution.ID, rivertype.JobStateCancelled)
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
					WHERE demand.apply_operation_id=? AND job.kind=? AND job.id<>? AND job.state='available' AND job.queue=?`,
					applyID, args.Kind(), execution.ID, persistence.LibraryFirstCoversQueue).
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
			// A planner that has already started may have read before the
			// next fact commits, so each writer must leave a successor.
			claimWake := func() {
				t.Helper()
				if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='running',attempt=1,attempted_at=clock_timestamp()
					WHERE id=?`, lastWake); err != nil {
					t.Fatal(err)
				}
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
			claimWake()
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
			claimWake()
			if err := library.SelectAutomaticFirstCover(ctx, releaseID, editionID, 1, pngData.Bytes(), "image/png"); err != nil {
				t.Fatal(err)
			}
			assertWoke()
			readiness(false)
			digest := sha256.Sum256(pngData.Bytes())
			claimWake()
			// A repair planner can still be writing after the earlier
			// provider delivery has released its demand. Pause it after
			// its River insert, then commit the final derivative and wake.
			if _, err := db.ExecContext(ctx, `UPDATE publication_automatic_album_cover_demand
				SET exhausted=false,job_id=NULL WHERE apply_operation_id=?`, applyID); err != nil {
				t.Fatal(err)
			}
			repairCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			repair := pausedAlbumDemandInserter{RiverInserter: client, entered: make(chan struct{}), resume: make(chan struct{})}
			repaired := make(chan error, 1)
			go func() {
				_, err := manager.EnqueueAutomaticAlbumFirstCover(repairCtx, request, positionID, editionID, repair)
				repaired <- err
			}()
			select {
			case <-repair.entered:
			case err := <-repaired:
				t.Fatalf("repair did not attempt an insert before proof committed: %v", err)
			case <-repairCtx.Done():
				t.Fatal(repairCtx.Err())
			}
			if err := library.SavePublicationCoverDerivativeReady(repairCtx, digest[:], pngData.Bytes()); err != nil {
				t.Fatal(err)
			}
			close(repair.resume)
			if err := <-repaired; !errors.Is(err, persistence.ErrAutomaticAlbumFirstCoverSatisfied) {
				t.Fatalf("lost repair did not recognize the newly satisfied cover: %v", err)
			}
			assertWoke()
			readiness(true)
			var clean bool
			if err := db.NewRaw(`SELECT count(*)=1 FROM river_job WHERE kind=? AND args->>'apply_operation_id'=?`,
				args.Kind(), applyID.String()).Scan(ctx, &clean); err != nil || !clean {
				t.Fatalf("losing repair left an orphan job: clean=%t, %v", clean, err)
			}
			if _, err := db.ExecContext(ctx, `UPDATE publication_automatic_album_cover_demand
				SET exhausted=true,job_id=? WHERE apply_operation_id=?`, execution.ID, applyID); err != nil {
				t.Fatal(err)
			}
			if _, err := manager.EnqueueAutomaticAlbumFirstCover(ctx, request, positionID, editionID, client); !errors.Is(err, persistence.ErrAutomaticAlbumFirstCoverSatisfied) {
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
