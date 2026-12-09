//go:build integration

package persistence

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestScanPipelineAttributesEverySourceSelectionReconciliation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture := newPublicationExecutionFixture(t)
	repository := NewSetupManagerRepository(fixture.db)
	secondPosition, variant, association, parent := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	if err := fixture.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		for _, stmt := range []struct {
			query string
			args  []any
		}{
			{`INSERT INTO release_track(id,release_id,track_id,medium,position)
				SELECT ?,release_id,track_id,medium,position+1 FROM release_track WHERE id=?`, []any{secondPosition, fixture.guard.ExpectedPositionID}},
			{`INSERT INTO media_variant(id,size_bytes) VALUES(?,10)`, []any{variant}},
			{`INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method,metadata)
				SELECT ?,track_id,?,false,true,'manual','{}' FROM release_track WHERE id=?`,
				[]any{association, variant, fixture.guard.ExpectedPositionID}},
		} {
			if _, err := tx.NewRaw(stmt.query, stmt.args...).Exec(ctx); err != nil {
				return err
			}
		}
		var sources []PublicationSourceAssociation
		if err := tx.NewRaw(`SELECT id,track_id,media_variant_id,source_metadata_result_id,selected,compatible,decision_method,policy_version,metadata,updated_at
			FROM track_source WHERE id=?`, association).Scan(ctx, &sources); err != nil {
			return err
		}
		return repository.applyFirstPublicationSourceSelection(ctx, tx, fixture.guard.ExpectedPositionID, fixture.guard.Epoch, parent,
			PublicationSourceSelection{MediaVariantID: variant}, PublicationAudioInput{MediaVariantID: variant},
			FirstPublicationSourceSelection{AssociationID: association, Associations: sources})
	}); err != nil {
		t.Fatal(err)
	}
	var positions []uuid.UUID
	if err := fixture.db.NewRaw(`SELECT event.position_id FROM scan_pipeline_publication edge
		JOIN publication_reconciliation_event event ON event.operation_id=edge.operation_id
		WHERE edge.parent_operation_id=? AND event.state='pending'`, parent).Scan(ctx, &positions); err != nil {
		t.Fatal(err)
	}
	seen := make(map[uuid.UUID]bool, len(positions))
	for _, position := range positions {
		seen[position] = true
	}
	if len(positions) != 2 || !seen[fixture.guard.ExpectedPositionID] || !seen[secondPosition] {
		t.Fatalf("source selection must attribute reconciliation for both borrowing positions: %v", positions)
	}
}

func TestScanPipelineCountsDistinctPendingPublicationPositions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture := newPublicationExecutionFixture(t)
	db, guard := fixture.db, fixture.guard
	repository := NewSetupManagerRepository(db)
	inventory := NewSourceInventoryRepository(db)
	scan, group, matching, second := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		for _, stmt := range []struct {
			query string
			args  []any
		}{
			{`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
				VALUES (?,'scan_source','succeeded','finished','{}',clock_timestamp()),
				(?,'matching_evaluation_v1','succeeded','finished','{}',clock_timestamp())`, []any{scan, matching}},
			{`INSERT INTO scan_pipeline_run(scan_operation_id,scan_attempt,started_at,scan_finished_at)
				VALUES(?,1,clock_timestamp(),clock_timestamp())`, []any{scan}},
			{`INSERT INTO scan_pipeline_match_request VALUES(?,1,?,1,false)`, []any{scan, group}},
			{`INSERT INTO scan_pipeline_match_admission(group_id,generation,run_id,acknowledged_at)
				VALUES(?,1,?,clock_timestamp())`, []any{group, matching}},
			{`INSERT INTO release_track(id,release_id,track_id,medium,position)
				SELECT ?,release_id,track_id,medium,position+1 FROM release_track WHERE id=?`, []any{second, guard.ExpectedPositionID}},
			{`INSERT INTO scan_pipeline_publication VALUES(?,?)`, []any{matching, guard.OperationID}},
		} {
			if _, err := tx.NewRaw(stmt.query, stmt.args...).Exec(ctx); err != nil {
				return err
			}
		}
		if err := repository.RequestPublicationReconciliationWith(ctx, tx, guard.Epoch,
			[]uuid.UUID{guard.ExpectedPositionID, second}, []string{"automatic_matching"}); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO scan_pipeline_publication
			SELECT ?,operation_id FROM publication_reconciliation_event WHERE position_id IN (?,?)`,
			matching, guard.ExpectedPositionID, second).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`WITH planner AS (
			INSERT INTO river_job(kind,args,state) VALUES('publication_auto_album_v1','{}','available') RETURNING id
		) INSERT INTO scan_pipeline_album(apply_operation_id,job_id) SELECT ?,id FROM planner`, matching).Exec(ctx); err != nil {
			return err
		}
		// The status reader only needs the grant, not the matching receipt that owns it.
		if _, err := tx.NewRaw(`SET LOCAL session_replication_role=replica`).Exec(ctx); err != nil {
			return err
		}
		_, err := tx.NewRaw(`INSERT INTO publication_automatic_album(apply_operation_id,output_epoch,release_id,scope,album_delivery)
			SELECT ?,?,release_id,jsonb_build_array(jsonb_build_object('position_id',id),
				jsonb_build_object('position_id',?::uuid),jsonb_build_object('position_id',?::uuid)),?
			FROM release_track WHERE id=?`,
			matching, guard.Epoch, second, uuid.New(), uuid.New(), guard.ExpectedPositionID).Exec(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.NewRaw(query, args...).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	assertPending := func(phase string, pending int, finished bool) {
		t.Helper()
		status, err := inventory.ReadScanPipelineStatus(ctx, scan, 1)
		if err != nil || status.Publication.Pending != pending || (status.FinishedAt != nil) != finished {
			t.Fatalf("%s: pending=%d, finished=%v; status=%+v, err=%v", phase, pending, finished, status, err)
		}
	}
	assertPending("overlapping reconcile, track and album work", 2, false)

	exec(`WITH done AS (
		UPDATE publication_reconciliation_event SET state='completed',completed_at=clock_timestamp()
		WHERE position_id IN (?,?) RETURNING operation_id
	) UPDATE operation SET state='succeeded',stage='finished',finished_at=clock_timestamp()
	WHERE id IN (SELECT operation_id FROM done)`, guard.ExpectedPositionID, second)
	assertPending("uninitialized album counts only live positions", 2, false)

	obsoleteEpoch := uuid.New()
	exec(`UPDATE publication_automatic_album SET output_epoch=? WHERE apply_operation_id=?`, obsoleteEpoch, matching)
	assertPending("track attempt only", 1, false)
	exec(`WITH obsolete AS (
		UPDATE track_publication_attempt SET epoch=? WHERE operation_id=? RETURNING operation_id,epoch
	) UPDATE operation SET input_snapshot=jsonb_set(input_snapshot,'{output_epoch}',to_jsonb(obsolete.epoch))
	FROM obsolete WHERE operation.id=obsolete.operation_id`, obsoleteEpoch, guard.OperationID)
	assertPending("obsolete album and track attempt epoch", 0, false)
	exec(`UPDATE publication_automatic_album SET output_epoch=?,
		scope=jsonb_set(scope,'{0,prerequisites}','{}'::jsonb) WHERE apply_operation_id=?`, guard.Epoch, matching)
	exec(`UPDATE river_job SET state='completed',finalized_at=clock_timestamp()
		WHERE id=(SELECT job_id FROM scan_pipeline_album WHERE apply_operation_id=?)`, matching)
	assertPending("initialized album keeps only selected position after planner completion", 1, false)

	exec(`UPDATE publication_automatic_album SET scope=jsonb_set(scope,'{0,prerequisites,done}','true'::jsonb)
		WHERE apply_operation_id=?`, matching)
	assertPending("done position no longer contributes before album settlement", 0, false)

	exec(`UPDATE scan_pipeline_album SET completed_at=clock_timestamp() WHERE apply_operation_id=?`, matching)
	exec(`UPDATE publication_automatic_album SET scope=scope #- '{0,prerequisites,done}' WHERE apply_operation_id=?`, matching)
	assertPending("completed album no longer contributes, but obsolete attempt still holds the scan open", 0, false)
	exec(`UPDATE operation SET state='succeeded',stage='finished',finished_at=clock_timestamp() WHERE id=?`, guard.OperationID)
	assertPending("all automatic publication work settled", 0, true)
}

func TestScanPipelineWaitsForAutomaticAlbumCoverSettlement(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := testpostgres.OpenMigratedWithRiver(t)
	scan, group, apply := uuid.New(), uuid.New(), uuid.New()
	err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var plannerJobID, coverJobID int64
		if err := tx.NewRaw(`INSERT INTO river_job(kind,args,state,finalized_at)
			VALUES (?,'{}','discarded',clock_timestamp()) RETURNING id`, (PublicationAutoAlbumArgs{}).Kind()).Scan(ctx, &plannerJobID); err != nil {
			return err
		}
		if err := tx.NewRaw(`INSERT INTO river_job(kind,args,state)
			VALUES (?,'{}','available') RETURNING id`, (AutomaticAlbumFirstCoverArgs{}).Kind()).Scan(ctx, &coverJobID); err != nil {
			return err
		}
		positionID := uuid.New()
		for _, stmt := range []struct {
			query string
			args  []any
		}{
			{`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
				VALUES (?,'scan_source','succeeded','finished','{}',clock_timestamp()),
				(?,'matching_evaluation_v1','succeeded','finished','{}',clock_timestamp())`, []any{scan, apply}},
			{`INSERT INTO scan_pipeline_run(scan_operation_id,scan_attempt,started_at,scan_finished_at)
				VALUES(?,1,clock_timestamp(),clock_timestamp())`, []any{scan}},
			{`INSERT INTO scan_pipeline_match_request VALUES(?,1,?,1,false)`, []any{scan, group}},
			{`INSERT INTO scan_pipeline_match_admission(group_id,generation,run_id,acknowledged_at)
				VALUES(?,1,?,clock_timestamp())`, []any{group, apply}},
			{`INSERT INTO scan_pipeline_album(apply_operation_id,job_id) VALUES(?,?)`, []any{apply, plannerJobID}},
			{`SET LOCAL session_replication_role=replica`, nil}, // No full matching receipt needed for the owner.
			{`INSERT INTO publication_automatic_album(apply_operation_id,output_epoch,release_id,scope,album_delivery)
				VALUES (?,?,?,jsonb_build_array(jsonb_build_object('position_id',?::uuid,'first_cover_demand',
					jsonb_build_object('edition_id',?::uuid,'position_id',?::uuid,'job_id',?::bigint))),?)`,
				[]any{apply, uuid.New(), uuid.New(), positionID, uuid.Nil, positionID, coverJobID, uuid.New()}},
		} {
			if _, err := tx.NewRaw(stmt.query, stmt.args...).Exec(ctx); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	inventory := NewSourceInventoryRepository(db)
	status, err := inventory.ReadScanPipelineStatus(ctx, scan, 1)
	if err != nil || status.FinishedAt != nil || status.Publication.Pending != 0 || status.Publication.TerminalErrors != 0 {
		t.Fatalf("unmapped album must hold the scan open without adding a pending position: %+v, %v", status, err)
	}
	if _, err := db.ExecContext(ctx, `WITH stale AS (
		DELETE FROM publication_automatic_album WHERE apply_operation_id=? RETURNING apply_operation_id
	) UPDATE scan_pipeline_album SET completed_at=clock_timestamp()
	WHERE apply_operation_id IN (SELECT apply_operation_id FROM stale)`, apply); err != nil {
		t.Fatal(err)
	}
	status, err = inventory.ReadScanPipelineStatus(ctx, scan, 1)
	if err != nil || status.FinishedAt == nil || status.Publication.Pending != 0 || status.Publication.TerminalErrors != 0 {
		t.Fatalf("obsolete album settlement must not inherit the discarded job state: %+v, %v", status, err)
	}
}

func TestScanPipelineParkedPublicationResumesOrRequiresOperator(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		discard bool
	}{
		{name: "successful result wakes a successor"},
		{name: "retained terminal attempt needs manual retry", discard: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			fixture := preparePublicationResultFixture(t)
			repository := NewSetupManagerRepository(fixture.db)
			inventory := NewSourceInventoryRepository(fixture.db)
			guard, _ := startPublicationReconciliationForResult(t, ctx, repository, fixture.guard.Epoch, fixture.guard.ExpectedPositionID)
			parked, err := repository.ParkPublicationReconciliationBusyAttempt(ctx, guard, guard.ObservedGeneration, PublicationReconciliationBusyAttemptReason)
			if err != nil || !parked {
				t.Fatalf("park reconciliation: %t, %v", parked, err)
			}
			scan, group, matching := uuid.New(), uuid.New(), uuid.New()
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := fixture.db.NewRaw(query, args...).Exec(ctx); err != nil {
					t.Fatal(err)
				}
			}
			exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
				VALUES (?,'scan_source','succeeded','finished','{}',clock_timestamp()),
					(?,'matching_evaluation_v1','succeeded','finished','{}',clock_timestamp())`, scan, matching)
			exec(`INSERT INTO scan_pipeline_run(scan_operation_id,scan_attempt,started_at,scan_finished_at)
				VALUES(?,1,clock_timestamp(),clock_timestamp())`, scan)
			exec(`INSERT INTO scan_pipeline_match_request VALUES(?,1,?,1,false)`, scan, group)
			exec(`INSERT INTO scan_pipeline_match_admission(group_id,generation,run_id,acknowledged_at)
				VALUES(?,1,?,clock_timestamp())`, group, matching)
			exec(`INSERT INTO scan_pipeline_publication VALUES(?,?)`, matching, guard.OperationID)

			if tc.discard {
				exec(`UPDATE river_job SET state='discarded',finalized_at=clock_timestamp() WHERE id=?`, fixture.guard.RiverJobID)
				failed, err := repository.FailTerminalPublication(ctx, TerminalPublicationCandidate{
					OperationID: fixture.guard.OperationID, ApplicationAttempt: fixture.guard.ApplicationAttempt,
					RiverJobID: fixture.guard.RiverJobID, RiverState: "discarded",
				})
				if err != nil || !failed {
					t.Fatalf("fail retained publication: %t, %v", failed, err)
				}
				status, err := inventory.ReadScanPipelineStatus(ctx, scan, 1)
				if err != nil || status.FinishedAt == nil || status.Publication.Pending != 0 || status.Publication.ManualRequired != 1 {
					t.Fatalf("terminal retained attempt must not hold the scan open: %+v, %v", status, err)
				}
				return
			}
			committed, err := repository.CommitPublicationResult(ctx, fixture.guard, publicationResultForFixture(fixture))
			if err != nil || !committed {
				t.Fatalf("commit publication: %t, %v", committed, err)
			}
			var successor uuid.UUID
			err = fixture.db.NewRaw(`SELECT edge.operation_id FROM scan_pipeline_publication edge
				JOIN publication_reconciliation_event event ON event.operation_id=edge.operation_id
				WHERE edge.parent_operation_id=? AND event.state='pending'`, guard.OperationID).Scan(ctx, &successor)
			if err != nil || successor == uuid.Nil || successor == guard.OperationID {
				t.Fatalf("publication result did not attach its reconciliation wake: %s, %v", successor, err)
			}
			status, err := inventory.ReadScanPipelineStatus(ctx, scan, 1)
			if err != nil || status.FinishedAt != nil || status.Publication.Pending != 1 || status.Publication.ManualRequired != 0 {
				t.Fatalf("successor must replace parked reconciliation: %+v, %v", status, err)
			}
		})
	}
}
