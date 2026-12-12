//go:build integration

package persistence

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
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
		if _, err := tx.NewRaw(`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
			VALUES (?,'matching_evaluation_v1','succeeded','local_fallback_applied','{}',clock_timestamp())`, row.ApplyOperationID).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO publication_automatic_album(apply_operation_id,album_delivery,output_epoch,release_id,scope,local_layout)
			VALUES (?,?,?,?,?::jsonb,jsonb_build_object(
				'layout_target','{"schema_version":1,"target":{},"captures":[],"grouping_revision":0,"pair_threshold":0.7,"policy_version":"test"}'::jsonb,
				'catalog_digest',repeat('0',64),'sources','[{}]'::jsonb))`,
			row.ApplyOperationID, row.Delivery, row.OutputEpoch, row.ReleaseID, string(mustJSON(scope))).Exec(ctx); err != nil {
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
	if ready, err := lockAutomaticAlbumReadyPosition(ctx, blocker, args[0], executions[0]); err != nil || ready == nil {
		t.Fatalf("lock first child: %v, %v", ready, err)
	}
	repo := NewSetupManagerRepository(db)
	siblingCtx, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	if ready, err := repo.ReadAutomaticAlbumReadyPosition(siblingCtx, args[0], executions[0]); err != nil || ready == nil {
		t.Fatalf("read-only readiness waited on the already locked child: %v, %v", ready, err)
	}
	stale := executions[1]
	stale.Attempt++
	if err := repo.CompleteAutomaticAlbumReadyPosition(siblingCtx, args[1], stale, true); err != nil {
		t.Fatal(err)
	}
	if ready, err := repo.ReadAutomaticAlbumReadyPosition(siblingCtx, args[1], executions[1]); err != nil || ready == nil {
		t.Fatalf("stale attempt changed sibling ownership: %v, %v", ready, err)
	}
	if err := repo.CompleteAutomaticAlbumReadyPosition(siblingCtx, args[1], executions[1], false); err != nil {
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
	if err := repo.CompleteAutomaticAlbumReadyPosition(ctx, args[0], executions[0], false); err != nil {
		t.Fatal(err)
	}
	if ready, err := repo.ReadAutomaticAlbumReadyPosition(ctx, args[0], executions[0]); err != nil || ready != nil {
		t.Fatalf("finished child retains dispatch authority: %v, %v", ready, err)
	}
}

func TestAutomaticAlbumPrerequisitesLockBeforePositionPostgreSQL(t *testing.T) {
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
			writer, pid := beginPublicationNamespaceBlocker(t, ctx, db)
			defer func() { _ = writer.Rollback() }()
			// Pause a prerequisite writer after its album lock. Wait until
			// PostgreSQL confirms the dispatcher is queued behind it.
			if _, err := writer.ExecContext(ctx, `SELECT apply_operation_id FROM publication_automatic_album
				WHERE apply_operation_id=? FOR UPDATE`, request.ApplyOperationID); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- tt.run(ctx) }()
			waitForPublicationNamespaceBlocker(t, ctx, db, pid, done)
			// NOWAIT makes the old reverse edge fail deterministically instead
			// of making the test depend on PostgreSQL's deadlock victim choice.
			if _, err := writer.ExecContext(ctx, `SELECT id FROM release_track WHERE id=? FOR KEY SHARE NOWAIT`, position.PositionID); err != nil {
				t.Fatalf("waiting on the album must not hold the prerequisite writer's position: %v", err)
			}
			if _, err := writer.ExecContext(ctx, `SELECT release_id FROM release_publication_cover WHERE release_id=? FOR UPDATE NOWAIT`, releaseID); err != nil {
				t.Fatalf("waiting on the album must not hold cover authority: %v", err)
			}
			if err := writer.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := <-done; !errors.Is(err, tt.want) {
				t.Fatalf("dispatcher returned %v, want %v", err, tt.want)
			}

			// Ordinary position contention must still fail immediately.
			holder, _ := beginPublicationNamespaceBlocker(t, ctx, db)
			defer func() { _ = holder.Rollback() }()
			if _, err := holder.ExecContext(ctx, `SELECT id FROM release_track WHERE id=? FOR UPDATE`, position.PositionID); err != nil {
				t.Fatal(err)
			}
			var pgErr *pgconn.PgError
			if err := tt.run(ctx); !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
				t.Fatalf("locked position must fail with NOWAIT, got %v", err)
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
	})
}
