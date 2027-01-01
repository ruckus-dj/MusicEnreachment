//go:build integration

package jobs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

type prerequisiteFailInserter struct{}

func (prerequisiteFailInserter) InsertTx(context.Context, *sql.Tx, river.JobArgs, *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	return nil, errors.New("injected enqueue failure")
}

type automaticAlbumPositionAdmitFunc func(context.Context, persistence.AutomaticAlbumPositionArgs, persistence.AutomaticAlbumJobExecution) error

func (f automaticAlbumPositionAdmitFunc) AdmitAutomaticAlbumPosition(ctx context.Context, args persistence.AutomaticAlbumPositionArgs, execution persistence.AutomaticAlbumJobExecution) error {
	return f(ctx, args, execution)
}

func TestAutomaticAlbumPositionWaitCommittedSnoozePostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	repo := persistence.NewSetupManagerRepository(db)
	client, listener, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		busy := automaticAlbumPositionAdmitFunc(func(context.Context, persistence.AutomaticAlbumPositionArgs, persistence.AutomaticAlbumJobExecution) error {
			return service.ErrAutomaticAlbumCurrentPositionBusy
		})
		river.AddWorker(workers, NewAutomaticAlbumPositionWorker(busy, repo, nil))
	})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	applyID, position := uuid.New(), uuid.New()
	_, delivery := seedAutomaticAlbumArtworkRequest(t, ctx, db, applyID, uuid.NewString())
	args := persistence.AutomaticAlbumPositionArgs{ApplyOperationID: applyID, Delivery: delivery, PositionID: position}
	if _, err := db.ExecContext(ctx, `INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
		VALUES (?,'matching_evaluation_v1','succeeded','succeeded','{}',now())`, applyID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE publication_automatic_album SET
		output_epoch=(SELECT output_epoch FROM publication_namespace_state WHERE singleton),
		scope=jsonb_build_array(jsonb_build_object('position_id',?::text)) WHERE apply_operation_id=?`,
		position, applyID); err != nil {
		t.Fatal(err)
	}
	insert, err := client.Insert(ctx, args, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO publication_automatic_album_position
		(apply_operation_id,album_delivery,position_id,position_job_id) VALUES (?,?,?,?)`,
		applyID, delivery, position, insert.Job.ID); err != nil {
		t.Fatal(err)
	}
	events, unsubscribe := client.Subscribe(river.EventKindJobSnoozed, river.EventKindJobFailed)
	defer unsubscribe()
	// Measure the real River delivery and wake, excluding database setup.
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	func() {
		if err := client.Start(ctx); err != nil {
			t.Fatal(err)
		}
		defer stopRiverClient(t, client)
		select {
		case event := <-events:
			if event.Kind != river.EventKindJobSnoozed || event.Job.ID != insert.Job.ID ||
				event.Job.State != rivertype.JobStateScheduled || event.Job.Attempt != 0 ||
				time.Until(event.Job.ScheduledAt) < 45*time.Second {
				t.Fatalf("unexpected position wait event: %+v", event)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}()

	// No owner remains by the time the snooze commits. The event handler must
	// advance the job before the fallback, not create a replacement.
	if err := repo.WakePublicationPositionWaitForJob(ctx, insert.Job.ID); err != nil {
		t.Fatal(err)
	}
	var due, cleared bool
	if err := db.NewRaw(`SELECT scheduled_at<=now(),NOT jsonb_exists(metadata,?)
		FROM river_job WHERE id=?`, persistence.PublicationPositionWaitMetadata, insert.Job.ID).Scan(ctx, &due, &cleared); err != nil || !due || !cleared {
		t.Fatalf("position wait not accelerated: due=%t cleared=%t err=%v", due, cleared, err)
	}
}

func TestCurrentAutomaticAlbumDispatchPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	client, listener, err := PrepareWithWorkers(ctx, testpostgres.URL(t, db), db.DB, func(workers *river.Workers) {
		river.AddWorker(workers, river.WorkFunc(func(context.Context, *river.Job[persistence.AutomaticAlbumPositionArgs]) error { return nil }))
		river.AddWorker(workers, river.WorkFunc(func(context.Context, *river.Job[persistence.PublicationAutoAlbumArgs]) error { return nil }))
	})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	repo := persistence.NewSetupManagerRepository(db)
	repo.SetRiverInserter(client)
	applyID, edition := uuid.New(), uuid.New()
	releaseID, delivery := seedAutomaticAlbumArtworkRequest(t, ctx, db, applyID, edition.String())
	position, consumed := uuid.New(), uuid.New()
	track := uuid.New()
	if _, err := db.ExecContext(ctx, `WITH saved AS (
		INSERT INTO local_track(id,title) VALUES (?,'Exact outcome track') RETURNING id
	), fixture_position AS (
		INSERT INTO release_track(id,release_id,track_id,position) SELECT ?,?,id,0 FROM saved RETURNING release_id, medium
	), fixture_medium AS (
		INSERT INTO release_medium(release_id,medium)
		SELECT DISTINCT release_id, medium FROM fixture_position
		ON CONFLICT (release_id,medium) DO NOTHING
	) SELECT 1 FROM fixture_position`, track, position, releaseID); err != nil {
		t.Fatal(err)
	}
	scope := []persistence.PublicationAutoAlbumPosition{{PositionID: position}, {PositionID: consumed}}
	encoded, err := json.Marshal(scope)
	if err != nil {
		t.Fatal(err)
	}
	request := persistence.PublicationAutoAlbumRequest{ApplyOperationID: applyID, Delivery: delivery, ReleaseID: releaseID, Scope: scope}
	if _, err := db.NewRaw(`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
		VALUES (?,'matching_evaluation_v1','succeeded','succeeded','{}',now())`, applyID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`UPDATE publication_automatic_album SET scope=?::jsonb,
		output_epoch=(SELECT output_epoch FROM publication_namespace_state WHERE singleton), local_layout=jsonb_build_object(
		'layout_target','{"schema_version":1,"target":{},"captures":[],"grouping_revision":0,"pair_threshold":"0.7"}'::jsonb,
		'catalog_digest',repeat('0',64),'sources','[{}]'::jsonb) WHERE apply_operation_id=?
		RETURNING output_epoch,local_layout`, string(encoded), applyID).Scan(ctx, &request.OutputEpoch, &request.LocalLayout); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewRaw(`INSERT INTO publication_automatic_album_position
		(apply_operation_id,position_id,album_delivery,done) VALUES (?,?,?,true)`,
		applyID, consumed, delivery).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if released, err := repo.AutomaticAlbumPositionsAlreadyDispatched(ctx, applyID, delivery); err != nil || released {
		t.Fatalf("consumed sibling blocked the returned slot: released=%t, err=%v", released, err)
	}
	if positions, err := repo.ReadAutomaticAlbumConsumedPositions(ctx, applyID, delivery); err != nil || len(positions) != 1 || positions[0] != consumed {
		t.Fatalf("consumed scope = %v, %v", positions, err)
	}
	if dispatched, err := repo.DispatchCurrentAutomaticAlbum(ctx, request, []uuid.UUID{consumed}, client); dispatched ||
		!errors.Is(err, persistence.ErrPublicationAdmissionConflict) || persistence.AutomaticAlbumDispatchConflictReason(err) != "position_dispatch_selected_consumed" {
		t.Fatalf("consumed sibling: dispatched=%t reason=%q err=%v", dispatched, persistence.AutomaticAlbumDispatchConflictReason(err), err)
	}
	if _, err := repo.DispatchCurrentAutomaticAlbum(ctx, request, []uuid.UUID{position}, prerequisiteFailInserter{}); err == nil {
		t.Fatal("expected atomic insertion failure")
	}
	for range 2 {
		if dispatched, err := repo.DispatchCurrentAutomaticAlbum(ctx, request, []uuid.UUID{position}, client); err != nil || !dispatched {
			t.Fatalf("dispatch = %t, %v", dispatched, err)
		}
	}
	var jobIDs []int64
	args := persistence.AutomaticAlbumPositionArgs{ApplyOperationID: applyID, Delivery: delivery, PositionID: position}
	if err := db.NewRaw(`SELECT id FROM river_job WHERE kind=? AND args->>'apply_operation_id'=?`, args.Kind(), applyID.String()).Scan(ctx, &jobIDs); err != nil || len(jobIDs) != 1 {
		t.Fatalf("position deliveries=%v, error=%v", jobIDs, err)
	}
	var bareRouting bool
	if err := db.NewRaw(`SELECT scope=?::jsonb AND EXISTS (
		SELECT 1 FROM publication_automatic_album_position p
		WHERE p.apply_operation_id=album.apply_operation_id AND p.position_id=? AND p.album_delivery=album.album_delivery
			AND p.position_job_id=? AND NOT p.done AND NOT p.failed)
		FROM publication_automatic_album album WHERE apply_operation_id=?`, string(encoded), position, jobIDs[0], applyID).Scan(ctx, &bareRouting); err != nil || !bareRouting {
		t.Fatalf("durable scope recorded asset payload: bare routing=%t, error=%v", bareRouting, err)
	}
	if err := repo.CompletePublicationAutoAlbumDelivery(ctx, applyID, delivery, true); err != nil {
		t.Fatal(err)
	}
	var execution persistence.AutomaticAlbumJobExecution
	execution.ID = jobIDs[0]
	if err := db.NewRaw(`UPDATE river_job SET state='running',attempt=1,attempted_at=clock_timestamp()
		WHERE id=? RETURNING attempt,attempted_at`, execution.ID).Scan(ctx, &execution.Attempt, &execution.AttemptedAt); err != nil {
		t.Fatal(err)
	}
	ready, err := repo.ReadAutomaticAlbumReadyPosition(ctx, args, execution)
	if err != nil || ready == nil || !ready.CurrentData {
		t.Fatalf("ready = %+v, error=%v", ready, err)
	}
	deliver := func(args persistence.AutomaticAlbumPositionArgs, execution persistence.AutomaticAlbumJobExecution, outcome error) error {
		t.Helper()
		worker := NewAutomaticAlbumPositionWorker(automaticAlbumPositionAdmitFunc(func(context.Context, persistence.AutomaticAlbumPositionArgs, persistence.AutomaticAlbumJobExecution) error {
			return outcome
		}), repo, nil)
		return worker.Work(ctx, &river.Job[persistence.AutomaticAlbumPositionArgs]{
			JobRow: &rivertype.JobRow{ID: execution.ID, Attempt: execution.Attempt, MaxAttempts: execution.Attempt, AttemptedAt: execution.AttemptedAt},
			Args:   args,
		})
	}
	for _, pending := range []error{service.ErrAutomaticAlbumCurrentSourcePending, service.ErrAutomaticAlbumCurrentPositionBusy} {
		var snooze *river.JobSnoozeError
		if err := deliver(args, execution, pending); !errors.As(err, &snooze) {
			t.Fatalf("%v should leave a reconsideration delivery even on the last attempt: %v", pending, err)
		}
	}
	var unfinished bool
	if err := db.NewRaw(`SELECT completed_at IS NULL FROM scan_pipeline_album WHERE apply_operation_id=?`, applyID).Scan(ctx, &unfinished); err != nil || !unfinished {
		t.Fatalf("scan attribution was falsely completed after source loss: unfinished=%t err=%v", unfinished, err)
	}
	if ready, err := repo.ReadAutomaticAlbumReadyPosition(ctx, args, execution); err != nil || ready == nil {
		t.Fatalf("source loss settled durable album demand: %+v, %v", ready, err)
	}
	var activeAttempt bool
	if err := db.NewRaw(`SELECT EXISTS (SELECT 1 FROM track_publication_attempt WHERE position_id=?)`, position).
		Scan(ctx, &activeAttempt); err != nil || activeAttempt {
		t.Fatalf("source loss admitted a publication: active=%t err=%v", activeAttempt, err)
	}
	if err := repo.RedispatchCurrentAutomaticAlbumPosition(ctx, args, execution, client); err != nil {
		t.Fatal(err)
	}
	if ready, err := repo.ReadAutomaticAlbumReadyPosition(ctx, args, execution); err != nil || ready != nil {
		t.Fatalf("superseded position can still run: %+v, %v", ready, err)
	}
	var freshDelivery uuid.UUID
	if err := db.NewRaw(`SELECT album_delivery FROM publication_automatic_album album WHERE apply_operation_id=?
		AND scope=?::jsonb
		AND NOT EXISTS (SELECT 1 FROM publication_automatic_album_position WHERE apply_operation_id=album.apply_operation_id AND position_id=?)
		AND EXISTS (SELECT 1 FROM publication_automatic_album_position WHERE apply_operation_id=album.apply_operation_id AND position_id=? AND done)`,
		applyID, string(encoded), position, consumed).Scan(ctx, &freshDelivery); err != nil || freshDelivery == delivery {
		t.Fatalf("dispatcher demand was not restored: fresh=%s, error=%v", freshDelivery, err)
	}
	request.Delivery, args.Delivery = freshDelivery, freshDelivery
	if dispatched, err := repo.DispatchCurrentAutomaticAlbum(ctx, request, []uuid.UUID{position}, client); err != nil || !dispatched {
		t.Fatalf("fresh dispatch = %t, %v", dispatched, err)
	}
	if err := db.NewRaw(`UPDATE river_job SET state='running',attempt=1,attempted_at=clock_timestamp()
		WHERE kind=? AND args->>'delivery'=? RETURNING id,attempt,attempted_at`, args.Kind(), freshDelivery.String()).
		Scan(ctx, &execution.ID, &execution.Attempt, &execution.AttemptedAt); err != nil {
		t.Fatal(err)
	}
	lost := execution.ID
	if _, err := db.NewRaw(`DELETE FROM river_job WHERE id=?`, lost).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := repo.RecoverTerminalAutomaticAlbumChildren(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT id FROM river_job WHERE kind=? AND args->>'delivery'=?`,
		args.Kind(), freshDelivery.String()).Scan(ctx, &execution.ID); err != nil || execution.ID == lost {
		t.Fatalf("restore exact album position delivery: new=%d, old=%d, %v", execution.ID, lost, err)
	}
	if _, err := db.NewRaw(`UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, execution.ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := repo.RecoverTerminalAutomaticAlbumChildren(ctx); err != nil {
		t.Fatal(err)
	}
	var terminalPositionSettled bool
	if err := db.NewRaw(`SELECT completed_at IS NOT NULL AND failed
		AND NOT EXISTS (SELECT 1 FROM publication_automatic_album WHERE apply_operation_id=?)
		FROM scan_pipeline_album WHERE apply_operation_id=?`, applyID, applyID).Scan(ctx, &terminalPositionSettled); err != nil || !terminalPositionSettled {
		t.Fatalf("terminal position was not settled as failed: settled=%t err=%v", terminalPositionSettled, err)
	}
	outcomes, err := repo.ListRecentAutomaticPublicationOutcomes(ctx)
	if err != nil || len(outcomes) != 1 || outcomes[0].PositionID != position || outcomes[0].TrackTitle != "Exact outcome track" || outcomes[0].State != "blocked" ||
		outcomes[0].PublicationOperationID != nil || outcomes[0].Reason != "automatic_publication_delivery_interrupted" {
		t.Fatalf("terminal position outcome = %+v, %v", outcomes, err)
	}
}

func TestCurrentAutomaticAlbumCoverUsesExactFrontPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigrated(t)
	repo := persistence.NewSetupManagerRepository(db)
	library := persistence.NewLibraryRepository(db)
	edition := uuid.New()
	snapshot := &persistence.LibraryFirstPublicationContext{
		ArtworkEditionMBID:  edition,
		EffectiveCoverInput: persistence.PublicationAttemptCoverInput{ReleaseID: uuid.New(), Mode: "automatic", State: "absent"},
	}
	expectReady := func(want bool) {
		t.Helper()
		if got, err := repo.ReadAutomaticAlbumCurrentCover(ctx, snapshot); err != nil || got != want {
			t.Fatalf("current cover ready = %t, %v; want %t", got, err, want)
		}
	}
	expectReady(false)
	if err := library.RecordCoverArtArchiveFrontError(ctx, edition.String(), "temporary failure"); err != nil {
		t.Fatal(err)
	}
	expectReady(false)
	if err := library.MarkCoverArtArchiveFrontAbsent(ctx, edition.String(), []string{"apple_music", "caa"}); err != nil {
		t.Fatal(err)
	}
	expectReady(true)
	snapshot.EffectiveCoverInput.Mode = "manual"
	expectReady(false) // A draft is not an applied selection or a no-cover decision.
	snapshot.EffectiveCoverInput.Mode = "automatic"
	if err := library.RecordCoverArtArchiveFrontError(ctx, edition.String(), "later refresh failed"); err != nil {
		t.Fatal(err)
	}
	expectReady(false)

	var data bytes.Buffer
	if err := png.Encode(&data, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	if err := library.SaveCoverArtArchiveFront(ctx, edition.String(), "1", data.Bytes(), "image/png"); err != nil {
		t.Fatal(err)
	}
	expectReady(false) // The front exists, but it is not selected.
	generation := uuid.New()
	snapshot.EffectiveCoverInput.State, snapshot.EffectiveCoverInput.Generation = "value", &generation
	digest := sha256.Sum256(data.Bytes())
	snapshot.EffectiveCoverInput.SHA256 = digest[:]
	expectReady(false) // Selected, but the derivative is pending.
	snapshot.EffectiveCoverInput.Derivative.State = persistence.PublicationCoverDerivativeReady
	expectReady(true)
	snapshot.ArtworkEditionMBID = uuid.New()
	expectReady(false) // The selection belongs to a different edition.
	snapshot.EffectiveCoverInput.Mode = "manual"
	expectReady(true) // An explicit effective manual choice takes precedence.
}
