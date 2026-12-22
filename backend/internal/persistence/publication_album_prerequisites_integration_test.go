//go:build integration

package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestCurrentAutomaticAlbumSiblingCompletionsDoNotSerializePostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	releaseID, positions, epoch := seedPublicationNamespaceConcurrency(t, ctx, db)
	row := automaticAlbumPrerequisiteRow{ApplyOperationID: uuid.New(), Delivery: uuid.New(), ReleaseID: releaseID, OutputEpoch: epoch}
	args := make([]AutomaticAlbumPositionArgs, 2)
	executions := make([]AutomaticAlbumJobExecution, 2)
	scope := make([]PublicationAutoAlbumPosition, 2)
	for i := range args {
		args[i] = AutomaticAlbumPositionArgs{ApplyOperationID: row.ApplyOperationID, Delivery: row.Delivery, PositionID: positions[i]}
		scope[i] = PublicationAutoAlbumPosition{PositionID: positions[i]}
	}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := seedAutomaticAlbumDiagnosticGrant(ctx, tx, row, scope); err != nil {
			return err
		}
		for i, arg := range args {
			execution := &executions[i]
			if err := tx.NewRaw(`INSERT INTO river_job(kind,queue,args,state,attempt,attempted_at)
				VALUES (?,?,?::jsonb,'running',1,clock_timestamp()) RETURNING id,attempt,attempted_at`,
				arg.Kind(), PublicationAutoAlbumQueue, string(mustJSON(arg))).Scan(ctx, &execution.ID, &execution.Attempt, &execution.AttemptedAt); err != nil {
				return err
			}
			if err := insertAutomaticAlbumPosition(ctx, tx, &row, arg.PositionID, execution.ID, false, false); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	blocker, _ := beginPublicationNamespaceBlocker(t, ctx, db)
	defer func() { _ = blocker.Rollback() }()
	if err := consumeAutomaticAlbumReadyPosition(ctx, blocker, args[0], executions[0], "", nil); err != nil {
		t.Fatalf("hold uncommitted first child completion: %v", err)
	}
	checked := testpostgres.CheckOptimisticSQL(t, db)
	repo := NewSetupManagerRepository(checked)
	siblingCtx, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	if err := db.RunInTx(siblingCtx, nil, func(ctx context.Context, tx bun.Tx) error {
		ready, err := readAutomaticAlbumReadyPosition(ctx, tx, args[0], executions[0])
		if err != nil {
			return err
		}
		if ready == nil {
			return errors.New("uncommitted child completion is visible")
		}
		return nil
	}); err != nil {
		t.Fatalf("read transactional readiness during uncommitted completion: %v", err)
	}
	if ready, err := repo.ReadAutomaticAlbumReadyPosition(siblingCtx, args[0], executions[0]); err != nil || ready == nil {
		t.Fatalf("read-only readiness waited on the already locked child: %v, %v", ready, err)
	}
	stale := executions[1]
	stale.Attempt++
	facts := deliverydiagnostic.Facts{Reason: "database_unavailable", Impact: deliverydiagnostic.ImpactFailed, SQLState: "08006"}
	staleCtx, _ := automaticAlbumDiagnosticContext(siblingCtx, stale)
	if err := repo.CompleteAutomaticAlbumReadyPosition(staleCtx, args[1], stale, true, &facts); err != nil {
		t.Fatal(err)
	}
	assertAutomaticAlbumDiagnostic(t, siblingCtx, db, executions[1], nil)
	if ready, err := repo.ReadAutomaticAlbumReadyPosition(siblingCtx, args[1], executions[1]); err != nil || ready == nil {
		t.Fatalf("stale attempt changed sibling ownership: %v, %v", ready, err)
	}
	if err := repo.CompleteAutomaticAlbumReadyPosition(siblingCtx, args[1], executions[1], false, nil); err != nil {
		t.Fatalf("sibling completion waited on the first child: %v", err)
	}
	var onlySecondDone bool
	if err := db.NewRaw(`SELECT scope=?::jsonb
		AND (SELECT count(*) FROM publication_automatic_album_position p WHERE p.apply_operation_id=a.apply_operation_id AND p.done)=1
		AND EXISTS (SELECT 1 FROM publication_automatic_album_position p WHERE p.apply_operation_id=a.apply_operation_id AND p.position_id=? AND p.done)
		FROM publication_automatic_album a WHERE apply_operation_id=?`,
		string(mustJSON(scope)), args[1].PositionID, row.ApplyOperationID).Scan(ctx, &onlySecondDone); err != nil || !onlySecondDone {
		t.Fatalf("sibling completion rewrote the grant or another position: %t, %v", onlySecondDone, err)
	}
	if err := blocker.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, executions[0].ID); err != nil {
		t.Fatal(err)
	}
	retry := &publicationInstallWriteBarrier{match: "'album_interruption'", before: func() {
		writeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if err := db.NewRaw(`UPDATE river_job SET state='running',finalized_at=NULL,attempted_at=clock_timestamp()
			WHERE id=? RETURNING attempted_at`, executions[0].ID).Scan(writeCtx, executions[0].AttemptedAt); err != nil {
			t.Fatal(err)
		}
	}}
	recovery := NewSetupManagerRepository(checked.WithQueryHook(retry))
	if err := recovery.RecoverTerminalAutomaticAlbumChild(ctx, executions[0].ID); err != nil || !retry.hit {
		t.Fatalf("terminal child race: hit=%t, err=%v", retry.hit, err)
	}
	if ready, err := repo.ReadAutomaticAlbumReadyPosition(ctx, args[0], executions[0]); err != nil || ready == nil {
		t.Fatalf("recovery retired the new execution: %v, %v", ready, err)
	}
	deliveryCtx, stamp := automaticAlbumDiagnosticContext(ctx, executions[0])
	if err := repo.CompleteAutomaticAlbumReadyPosition(deliveryCtx, args[0], executions[0], true, &facts); err != nil {
		t.Fatal(err)
	}
	if !deliverydiagnostic.RiverFailureWasPersisted(deliveryCtx) {
		t.Fatal("position completion did not report the committed diagnostic")
	}
	want := deliverydiagnostic.DeliveryOutput{
		Facts: facts, Failed: true, Object: &deliverydiagnostic.WorkObject{Kind: "position", ID: args[0].PositionID},
	}.SafeFor(stamp)
	assertAutomaticAlbumDiagnostic(t, ctx, db, executions[0], &want)
	if ready, err := repo.ReadAutomaticAlbumReadyPosition(ctx, args[0], executions[0]); err != nil || ready != nil {
		t.Fatalf("finished child retains dispatch authority: %v, %v", ready, err)
	}
	var finished bool
	if err := db.NewRaw(`SELECT NOT EXISTS (SELECT 1 FROM publication_automatic_album WHERE apply_operation_id=?)
		AND (SELECT count(*) FROM automatic_publication_outcome WHERE apply_operation_id=?)=2`,
		row.ApplyOperationID, row.ApplyOperationID).Scan(ctx, &finished); err != nil || !finished {
		t.Fatalf("sibling completions did not converge: finished=%t, %v", finished, err)
	}
}

func TestFirstAutomaticAlbumAdmissionConsumesExactReadyPositionPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	releaseID, positions, epoch := seedPublicationNamespaceConcurrency(t, ctx, db)
	row := automaticAlbumPrerequisiteRow{ApplyOperationID: uuid.New(), Delivery: uuid.New(), ReleaseID: releaseID, OutputEpoch: epoch}
	args := AutomaticAlbumPositionArgs{ApplyOperationID: row.ApplyOperationID, Delivery: row.Delivery, PositionID: positions[0]}
	var execution AutomaticAlbumJobExecution
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := seedAutomaticAlbumDiagnosticGrant(ctx, tx, row, []PublicationAutoAlbumPosition{{PositionID: args.PositionID}}); err != nil {
			return err
		}
		if err := tx.NewRaw(`INSERT INTO river_job(kind,queue,args,state,attempt,attempted_at)
			VALUES (?,?,?::jsonb,'running',1,clock_timestamp()) RETURNING id,attempt,attempted_at`,
			args.Kind(), PublicationAutoAlbumQueue, string(mustJSON(args))).Scan(ctx, &execution.ID, &execution.Attempt, &execution.AttemptedAt); err != nil {
			return err
		}
		return insertAutomaticAlbumPosition(ctx, tx, &row, args.PositionID, execution.ID, false, false)
	}); err != nil {
		t.Fatal(err)
	}

	blocker, _ := beginPublicationNamespaceBlocker(t, ctx, db)
	defer func() { _ = blocker.Rollback() }()
	if _, err := blocker.ExecContext(ctx, `SELECT apply_operation_id FROM publication_automatic_album WHERE apply_operation_id=? FOR UPDATE`, row.ApplyOperationID); err != nil {
		t.Fatal(err)
	}
	if _, err := blocker.ExecContext(ctx, `SELECT id FROM river_job WHERE id=? FOR UPDATE`, execution.ID); err != nil {
		t.Fatal(err)
	}
	operationID := uuid.New()
	admissionCtx, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	consume := func(args AutomaticAlbumPositionArgs, execution AutomaticAlbumJobExecution) error {
		return db.RunInTx(admissionCtx, nil, func(ctx context.Context, tx bun.Tx) error {
			return completeAutomaticAlbumReadyPositionTx(ctx, tx, args, execution, "", &operationID)
		})
	}
	otherAttemptedAt := execution.AttemptedAt.Add(time.Second)
	otherDelivery := args
	otherDelivery.Delivery = uuid.New()
	for _, tt := range []struct {
		name string
		args AutomaticAlbumPositionArgs
		job  AutomaticAlbumJobExecution
	}{
		{"job id", args, AutomaticAlbumJobExecution{execution.ID + 1, execution.Attempt, execution.AttemptedAt}},
		{"attempt", args, AutomaticAlbumJobExecution{execution.ID, execution.Attempt + 1, execution.AttemptedAt}},
		{"attempted at", args, AutomaticAlbumJobExecution{execution.ID, execution.Attempt, &otherAttemptedAt}},
		{"grant delivery", otherDelivery, execution},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := consume(tt.args, tt.job); !errors.Is(err, ErrPublicationAdmissionConflict) ||
				!errors.Is(err, ErrPublicationAlbumDeliveryStale) {
				t.Fatalf("expected a stale delivery, not an ordinary admission conflict: %v", err)
			}
		})
	}
	if err := consume(args, execution); err != nil {
		t.Fatalf("valid admission could not consume the ready position without locking the grant and job: %v", err)
	}
	if err := consume(args, execution); !errors.Is(err, ErrPublicationAdmissionConflict) {
		t.Fatalf("second admission did not reject the consumed position: %v", err)
	}
	var admitted bool
	if err := db.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM publication_automatic_album_position p JOIN automatic_publication_outcome o USING (apply_operation_id,position_id)
		WHERE p.apply_operation_id=? AND p.position_id=? AND p.done AND NOT p.failed
			AND o.state='admitted' AND o.publication_operation_id=?)`, row.ApplyOperationID, args.PositionID, operationID).
		Scan(ctx, &admitted); err != nil || !admitted {
		t.Fatalf("admission did not atomically settle the ledger and outcome: %t, %v", admitted, err)
	}
}

func TestAutomaticAlbumPlannerTerminalDiagnosticPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	releaseID, positions, epoch := seedPublicationNamespaceConcurrency(t, ctx, db)
	row := automaticAlbumPrerequisiteRow{ApplyOperationID: uuid.New(), Delivery: uuid.New(), ReleaseID: releaseID, OutputEpoch: epoch}
	args := PublicationAutoAlbumArgs{ApplyOperationID: row.ApplyOperationID, Delivery: row.Delivery}
	var execution AutomaticAlbumJobExecution
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := seedAutomaticAlbumDiagnosticGrant(ctx, tx, row, []PublicationAutoAlbumPosition{{PositionID: positions[0]}}); err != nil {
			return err
		}
		return tx.NewRaw(`INSERT INTO river_job(kind,queue,args,state,attempt,attempted_at)
			VALUES (?,?,?::jsonb,'running',2,clock_timestamp()) RETURNING id,attempt,attempted_at`,
			args.Kind(), PublicationAutoAlbumQueue, string(mustJSON(args))).Scan(ctx, &execution.ID, &execution.Attempt, &execution.AttemptedAt)
	}); err != nil {
		t.Fatal(err)
	}
	repo := NewSetupManagerRepository(db)
	facts := deliverydiagnostic.Facts{Reason: "database_unavailable", Impact: deliverydiagnostic.ImpactFailed, SQLState: "08006"}
	stale := execution
	stale.Attempt--
	staleCtx, _ := automaticAlbumDiagnosticContext(ctx, stale)
	if err := repo.SettleAutomaticAlbumPlanner(staleCtx, args.ApplyOperationID, args.Delivery, true, &facts); err != nil {
		t.Fatal(err)
	}
	assertAutomaticAlbumDiagnostic(t, ctx, db, execution, nil)
	deliveryCtx, _ := automaticAlbumDiagnosticContext(ctx, execution)
	blocker, pid := beginPublicationNamespaceBlocker(t, ctx, db)
	defer func() { _ = blocker.Rollback() }()
	if _, err := blocker.ExecContext(ctx, `UPDATE river_job SET attempted_at=attempted_at+interval '1 second' WHERE id=?`, execution.ID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- repo.SettleAutomaticAlbumPlanner(deliveryCtx, args.ApplyOperationID, args.Delivery, true, &facts)
	}()
	waitForPublicationNamespaceBlocker(t, ctx, db, pid, done)
	if err := blocker.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if deliverydiagnostic.RiverFailureWasPersisted(deliveryCtx) {
		t.Fatal("rolled back settlement reported a committed diagnostic")
	}
	assertAutomaticAlbumDiagnostic(t, ctx, db, execution, nil)
	if err := db.NewRaw(`SELECT attempted_at FROM river_job WHERE id=?`, execution.ID).Scan(ctx, &execution.AttemptedAt); err != nil {
		t.Fatal(err)
	}
	deliveryCtx, stamp := automaticAlbumDiagnosticContext(ctx, execution)
	if err := repo.SettleAutomaticAlbumPlanner(deliveryCtx, args.ApplyOperationID, args.Delivery, true, &facts); err != nil {
		t.Fatal(err)
	}
	if !deliverydiagnostic.RiverFailureWasPersisted(deliveryCtx) {
		t.Fatal("planner settlement did not report the committed diagnostic")
	}
	want := deliverydiagnostic.DeliveryOutput{
		Facts: facts, Failed: true, Object: &deliverydiagnostic.WorkObject{Kind: "album_delivery", ID: args.Delivery},
	}.SafeFor(stamp)
	assertAutomaticAlbumDiagnostic(t, ctx, db, execution, &want)
	var state string
	if err := db.NewRaw(`SELECT state FROM automatic_publication_outcome WHERE apply_operation_id=? AND position_id=?`,
		args.ApplyOperationID, positions[0]).Scan(ctx, &state); err != nil || state != string(automaticPositionBlocked) {
		t.Fatalf("planner failure outcome = %q, %v", state, err)
	}
}

func seedAutomaticAlbumDiagnosticGrant(ctx context.Context, tx bun.Tx, row automaticAlbumPrerequisiteRow, scope []PublicationAutoAlbumPosition) error {
	if _, err := tx.NewRaw(`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
		VALUES (?,'matching_evaluation_v1','succeeded','local_fallback_applied','{}',clock_timestamp())`, row.ApplyOperationID).Exec(ctx); err != nil {
		return err
	}
	_, err := tx.NewRaw(`INSERT INTO publication_automatic_album(apply_operation_id,album_delivery,output_epoch,release_id,scope,local_layout)
		VALUES (?,?,?,?,?::jsonb,jsonb_build_object(
			'layout_target','{"schema_version":1,"target":{},"captures":[],"grouping_revision":0,"pair_threshold":0.7,"policy_version":"test"}'::jsonb,
			'catalog_digest',repeat('0',64),'sources','[{}]'::jsonb))`,
		row.ApplyOperationID, row.Delivery, row.OutputEpoch, row.ReleaseID, string(mustJSON(scope))).Exec(ctx)
	return err
}

func automaticAlbumDiagnosticContext(ctx context.Context, execution AutomaticAlbumJobExecution) (context.Context, deliverydiagnostic.ExecutionStamp) {
	stamp := deliverydiagnostic.ExecutionStamp{JobID: execution.ID, Attempt: execution.Attempt, AttemptedAt: *execution.AttemptedAt}
	ctx, _ = deliverydiagnostic.WithOutcome(deliverydiagnostic.WithExecutionStamp(ctx, stamp))
	return ctx, stamp
}

func assertAutomaticAlbumDiagnostic(t *testing.T, ctx context.Context, db *bun.DB, execution AutomaticAlbumJobExecution, want *deliverydiagnostic.DeliveryOutput) {
	t.Helper()
	var raw []byte
	if err := db.NewRaw(`SELECT COALESCE(metadata->'output','null'::jsonb) FROM river_job WHERE id=?`, execution.ID).Scan(ctx, &raw); err != nil {
		t.Fatal(err)
	}
	var got *deliverydiagnostic.DeliveryOutput
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if want == nil {
		if got != nil {
			t.Fatalf("unexpected River output: %s", raw)
		}
		return
	}
	if got == nil || got.Object == nil || *got.Object != *want.Object || !got.Failed || got.Attempt != want.Attempt ||
		!got.AttemptedAt.Equal(want.AttemptedAt) || got.Reason != want.Reason || got.Impact != want.Impact || got.SQLState != want.SQLState {
		t.Fatalf("River output = %s; want %+v", raw, want)
	}
}

func TestAutomaticAlbumDispatchReplayDoesNotLockPlanningInputsPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	releaseID, positions, epoch := seedPublicationNamespaceConcurrency(t, ctx, db)
	position := PublicationAutoAlbumPosition{PositionID: positions[0], WorkIDs: []uuid.UUID{uuid.New()}}
	request := PublicationAutoAlbumRequest{
		ApplyOperationID: uuid.New(), Delivery: uuid.New(), OutputEpoch: epoch, ReleaseID: releaseID,
		Scope: []PublicationAutoAlbumPosition{position},
	}
	scope := string(mustJSON(request.Scope))
	if _, err := db.ExecContext(ctx, `INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
		VALUES (?,'matching_evaluation_v1','succeeded','local_fallback_applied','{}',clock_timestamp())`, request.ApplyOperationID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO publication_automatic_album(apply_operation_id,album_delivery,output_epoch,release_id,scope,local_layout)
		VALUES (?,?,?,?,?::jsonb,jsonb_build_object(
			'layout_target','{"schema_version":1,"target":{},"captures":[],"grouping_revision":0,"pair_threshold":0.7,"policy_version":"test"}'::jsonb,
			'catalog_digest',repeat('0',64),'sources','[{}]'::jsonb))`,
		request.ApplyOperationID, request.Delivery, epoch, releaseID, scope); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO publication_automatic_album_position
		(apply_operation_id,album_delivery,position_id,position_job_id) VALUES (?,?,?,1)`,
		request.ApplyOperationID, request.Delivery, position.PositionID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO release_publication_cover(release_id) VALUES (?)`, releaseID); err != nil {
		t.Fatal(err)
	}

	repo := NewSetupManagerRepository(db)
	inserter := new(sourceAnalysisAdmissionTestInserter)
	verify := func(ctx context.Context) error {
		return repo.VerifyAutomaticAlbumPrerequisites(ctx, request, position.PositionID,
			PublicationSourceSelection{WorkID: position.WorkIDs[0]})
	}
	for _, tt := range []struct {
		name string
		run  func(context.Context) error
		want error
	}{
		{"lyrics", func(ctx context.Context) error {
			lookups := []AutomaticAlbumFirstLyricsArgs{{
				ApplyOperationID: request.ApplyOperationID, Delivery: request.Delivery, PositionID: position.PositionID,
			}}
			_, err := repo.EnqueueAutomaticAlbumFirstLyrics(ctx, request, lookups,
				func(context.Context, *LibraryFirstPublicationContext, map[string]string) (string, error) {
					return "", errors.New("unexpected lyrics reclassification for an existing handoff")
				}, inserter)
			return err
		}, nil},
		{"cover", func(ctx context.Context) error {
			_, err := repo.EnqueueAutomaticAlbumFirstCover(ctx, request, position.PositionID, uuid.Nil, inserter)
			return err
		}, nil},
		{"manual review", func(ctx context.Context) error {
			_, err := repo.SettleAutomaticAlbumManualReview(ctx, request, ScanPipelinePublicationManualFailure{
				Reason: ScanPipelineAutomaticAlbumManualLyricsRequired, ReleaseID: releaseID, PositionID: position.PositionID,
			}, func(*LibraryFirstPublicationContext, map[string]string) (ScanPipelinePublicationManualReason, error) {
				return "", errors.New("unexpected manual reclassification for an existing handoff")
			}, inserter)
			return err
		}, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			writer, _ := beginPublicationNamespaceBlocker(t, ctx, db)
			defer func() { _ = writer.Rollback() }()
			// The existing handoff makes these replays read-only. They
			// must finish even while another transaction holds these rows.
			if _, err := writer.ExecContext(ctx, `SELECT apply_operation_id FROM publication_automatic_album
				WHERE apply_operation_id=? FOR UPDATE`, request.ApplyOperationID); err != nil {
				t.Fatal(err)
			}
			if _, err := writer.ExecContext(ctx, `SELECT id FROM release_track WHERE id=? FOR UPDATE`, position.PositionID); err != nil {
				t.Fatal(err)
			}
			if _, err := writer.ExecContext(ctx, `SELECT release_id FROM release_publication_cover WHERE release_id=? FOR UPDATE`, releaseID); err != nil {
				t.Fatal(err)
			}
			replayCtx, stop := context.WithTimeout(ctx, 5*time.Second)
			defer stop()
			if err := tt.run(replayCtx); !errors.Is(err, tt.want) {
				t.Fatalf("dispatcher returned %v, want %v", err, tt.want)
			}
		})
	}

	t.Run("verification does not wait on grant or position writers", func(t *testing.T) {
		reader, _ := beginPublicationNamespaceBlocker(t, ctx, db)
		defer func() { _ = reader.Rollback() }()
		if _, err := reader.ExecContext(ctx, `SELECT apply_operation_id FROM publication_automatic_album
			WHERE apply_operation_id=? FOR UPDATE`, request.ApplyOperationID); err != nil {
			t.Fatal(err)
		}
		if _, err := reader.ExecContext(ctx, `SELECT id FROM release_track WHERE id=? FOR UPDATE`, position.PositionID); err != nil {
			t.Fatal(err)
		}
		verifyCtx, stop := context.WithTimeout(ctx, 5*time.Second)
		defer stop()
		if err := verify(verifyCtx); !errors.Is(err, ErrPublicationAdmissionConflict) {
			t.Fatalf("verification must reject stale authority without claiming grant or position, got %v", err)
		}
		if err := db.RunInTx(verifyCtx, nil, func(ctx context.Context, tx bun.Tx) error {
			return validatePublicationAutoAlbum(ctx, tx, PublicationAdmission{
				PositionID: position.PositionID, ExpectedReleaseID: request.ReleaseID, ExpectedEpoch: request.OutputEpoch,
				Source: &PublicationSourceSelection{WorkID: position.WorkIDs[0]},
			}, &request)
		}); !errors.Is(err, ErrPublicationAdmissionConflict) {
			t.Fatalf("admission must reject stale authority without claiming grant or position, got %v", err)
		}
	})
}
