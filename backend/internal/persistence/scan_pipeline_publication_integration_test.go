//go:build integration

package persistence

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

const deleteAttemptAndWakePendingSQL = `WITH released AS (
	DELETE FROM track_publication_attempt WHERE operation_id=? RETURNING epoch,position_id` + wakeReleasedPublicationSQL

func TestPendingPublicationWakeAfterAttemptDeletion(t *testing.T) {
	t.Parallel()
	for _, pending := range []bool{false, true} {
		name := "without dirty work"
		if pending {
			name = "with dirty work"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			fixture := newPublicationExecutionFixture(t)
			db, guard := fixture.db, fixture.guard
			if pending {
				repository := NewSetupManagerRepository(db)
				if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
					return repository.RequestPublicationReconciliationWith(ctx, tx, guard.Epoch,
						[]uuid.UUID{guard.ExpectedPositionID}, []string{"automatic_matching"})
				}); err != nil {
					t.Fatal(err)
				}
			}
			listener, err := pgx.Connect(ctx, testpostgres.URL(t, db))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = listener.Close(ctx) }()
			if _, err := listener.Exec(ctx, `LISTEN publication_reconciliation_wake`); err != nil {
				t.Fatal(err)
			}
			deleteAttempt := func(ctx context.Context, tx bun.Tx) error {
				if _, err := tx.NewRaw(deleteAttemptAndWakePendingSQL, guard.OperationID).Exec(ctx); err != nil {
					return err
				}
				_, err := tx.NewRaw(`UPDATE operation SET state='succeeded',stage='finished',finished_at=now()
					WHERE id=?`, guard.OperationID).Exec(ctx)
				return err
			}
			assertQuiet := func() {
				t.Helper()
				quietCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
				defer cancel()
				if notification, err := listener.WaitForNotification(quietCtx); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("unexpected wake: %+v, %v", notification, err)
				}
			}
			if pending {
				rollback := errors.New("roll back attempt deletion")
				err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
					if err := deleteAttempt(ctx, tx); err != nil {
						return err
					}
					return rollback
				})
				if !errors.Is(err, rollback) {
					t.Fatal(err)
				}
				assertQuiet()
			}
			if err := db.RunInTx(ctx, nil, deleteAttempt); err != nil {
				t.Fatal(err)
			}
			if !pending {
				assertQuiet()
				return
			}
			waitCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			wake, err := listener.WaitForNotification(waitCtx)
			if err != nil || wake.Payload != guard.Epoch.String()+":"+guard.ExpectedPositionID.String() {
				t.Fatalf("attempt deletion wake = %+v, %v", wake, err)
			}
		})
	}
}

func TestFirstPublicationReturnWakesConcurrentReconciliationDemand(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture := newPublicationExecutionFixture(t)
	db, guard := fixture.db, fixture.guard
	repo := NewSetupManagerRepository(db)
	insertAbandonmentNamespaceFixture(t, fixture)
	installationID := uuid.New()
	verification, _, _ := publicationFFmpegVersionFixture()
	verified := time.Now().UTC()
	if err := repo.CreateInstallation(ctx, &ToolInstallation{
		ID: installationID, PackageKind: "ffmpeg", PlatformGOOS: runtime.GOOS, PlatformGOARCH: runtime.GOARCH,
		SourceName: "fixture", ReleaseIdentity: "return-fixture", RelativePath: filepath.Join("ffmpeg", "return-fixture"),
		State: "ready", ExecutableVerificationOutput: verification, Version: "ffmpeg 7.0 + ffprobe 7.0",
		ArtifactIdentities: []byte(`{}`), VerifiedAt: &verified,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE operation SET tools_read_required=true WHERE id=?`, guard.OperationID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO operation_tool_read_hold(operation_id,installation_id) VALUES (?,?)`,
			guard.OperationID, installationID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if outcome, err := repo.ClaimPublicationDelivery(ctx, guard); err != nil || outcome != PublicationDeliveryAcquired {
		t.Fatalf("claim returning delivery: %v, %v", outcome, err)
	}
	listener, err := pgx.Connect(ctx, testpostgres.URL(t, db))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close(ctx) }()
	if _, err := listener.Exec(ctx, `LISTEN publication_reconciliation_wake`); err != nil {
		t.Fatal(err)
	}
	expectedWake := guard.Epoch.String() + ":" + guard.ExpectedPositionID.String()
	assertWake := func() {
		t.Helper()
		waitCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		wake, err := listener.WaitForNotification(waitCtx)
		if err != nil || wake.Payload != expectedWake {
			t.Fatalf("reconciliation wake = %+v, %v; want %s", wake, err, expectedWake)
		}
	}
	returnTx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = returnTx.Rollback() }()
	delivery, err := readPublicationStartDelivery(ctx, returnTx, guard, "test first publication return")
	if err != nil || delivery == nil {
		t.Fatalf("read returning delivery: %+v, %v", delivery, err)
	}
	delivery.Attempt.CurrentFirstScope = &CurrentFirstPublicationScope{}
	if err := returnCurrentFirstStartTx(ctx, returnTx, delivery, nil, installationID, nil, true); err != nil {
		t.Fatal(err)
	}
	// The deletion trigger did not see pending demand. The mutation commits
	// first, so its wake still observes a retained attempt and cannot plan.
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return repo.RequestPublicationReconciliationWith(ctx, tx, guard.Epoch,
			[]uuid.UUID{guard.ExpectedPositionID}, []string{"source_selection"})
	}); err != nil {
		t.Fatal(err)
	}
	assertWake()
	if pending, err := repo.ReadPendingPublicationUpdate(ctx, guard.Epoch, guard.ExpectedPositionID); err != nil || pending != nil {
		t.Fatalf("uncommitted return exposed pending work: %+v, %v", pending, err)
	}
	if pending, err := repo.ListPendingPublicationUpdates(ctx); err != nil || len(pending) != 0 {
		t.Fatalf("catch-up exposed work behind retained attempt: %+v, %v", pending, err)
	}
	if err := returnTx.Commit(); err != nil {
		t.Fatal(err)
	}
	assertWake()
	pending, err := repo.ReadPendingPublicationUpdate(ctx, guard.Epoch, guard.ExpectedPositionID)
	if err != nil || pending == nil {
		t.Fatalf("settled return did not release pending work: %+v, %v", pending, err)
	}
	// A new repository instance models the durable part of startup catch-up:
	// neither the consumed notification nor the original reader owns the work.
	restarted := NewSetupManagerRepository(db)
	catchup, err := restarted.ListPendingPublicationUpdates(ctx)
	if err != nil || len(catchup) != 1 || catchup[0] != *pending {
		t.Fatalf("restart catch-up lost released work: %+v, %v", catchup, err)
	}
	var releaseID uuid.UUID
	if err := db.NewRaw(`SELECT release_id FROM release_track WHERE id=?`, guard.ExpectedPositionID).Scan(ctx, &releaseID); err != nil {
		t.Fatal(err)
	}
	if acknowledged, err := restarted.AcknowledgePublicationReconciliationUnpublished(ctx, releaseID, catchup[0]); err != nil || !acknowledged {
		t.Fatalf("acknowledge unpublished catch-up: %t, %v", acknowledged, err)
	}
	var publications, attempts, operations, jobs int
	if err := db.NewRaw(`SELECT (SELECT count(*) FROM track_publication),
		(SELECT count(*) FROM track_publication_attempt),
		(SELECT count(*) FROM operation), (SELECT count(*) FROM river_job)`).
		Scan(ctx, &publications, &attempts, &operations, &jobs); err != nil ||
		publications != 0 || attempts != 0 || operations != 1 || jobs != 1 {
		t.Fatalf("unpublished catch-up created publication work: publications=%d attempts=%d operations=%d jobs=%d err=%v",
			publications, attempts, operations, jobs, err)
	}
}

func TestScanPipelineAttributesReconciliationForCurrentAndFirstAttempt(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture := newPublicationExecutionFixture(t)
	repository := NewSetupManagerRepository(fixture.db)
	first := fixture.guard.ExpectedPositionID
	epoch := fixture.guard.Epoch
	published, stale, unpublished := uuid.New(), uuid.New(), uuid.New()
	variant, association := domain.MediaVariantID{1}, uuid.New()
	sourceParent, matchingParent := uuid.New(), uuid.New()
	if err := fixture.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		for _, stmt := range []struct {
			query string
			args  []any
		}{
			{`WITH fixture_position AS (
				INSERT INTO release_track(id,release_id,track_id,medium,position)
				SELECT ?::uuid,release_id,track_id,medium,position+1 FROM release_track WHERE id=?
				UNION ALL
				SELECT ?::uuid,release_id,track_id,medium,position+2 FROM release_track WHERE id=?
				UNION ALL
				SELECT ?::uuid,release_id,track_id,medium,position+3 FROM release_track WHERE id=? RETURNING release_id, medium
			), fixture_medium AS (
				INSERT INTO release_medium(release_id,medium)
				SELECT DISTINCT release_id, medium FROM fixture_position
				ON CONFLICT (release_id,medium) DO NOTHING
			) SELECT 1 FROM fixture_position`,
				[]any{published, first, stale, first, unpublished, first}},
			{testpostgres.PublicationSourceCTE + `INSERT INTO track_publication(source_sha256,source_probe_result_id,position_id,epoch,generation,relative_path,ownership,actual_audio,
				actual_metadata,actual_assets,quality_policy_version,validated_at)
				VALUES ((SELECT source_sha256 FROM fixture_probe),(SELECT id FROM fixture_probe),?,?,?,'published.flac','{}','{}','{}','{}',1,now()),
				((SELECT source_sha256 FROM fixture_probe),(SELECT id FROM fixture_probe),?,?,?,'stale.flac','{}','{}','{}','{}',1,now())`,
				[]any{published, epoch, uuid.New(), stale, uuid.New(), uuid.New()}},
			{`INSERT INTO media_variant(source_sha256,size_bytes,sha256_calculated_at,sha256_algorithm) VALUES(?,10,now(),'sha256')`, []any{variant}},
			{`INSERT INTO track_source(id,track_id,media_variant_id,selected,compatible,decision_method,metadata)
				SELECT ?,track_id,?,false,true,'manual','{}' FROM release_track WHERE id=?`,
				[]any{association, variant, unpublished}},
		} {
			if _, err := tx.NewRaw(stmt.query, stmt.args...).Exec(ctx); err != nil {
				return err
			}
		}
		var sources []PublicationSourceAssociation
		if err := tx.NewRaw(`SELECT id,track_id,media_variant_id,source_metadata_result_id,selected,compatible,decision_method,decision_origin,metadata,updated_at
			FROM track_source WHERE id=?`, association).Scan(ctx, &sources); err != nil {
			return err
		}
		if err := repository.applyFirstPublicationSourceSelection(ctx, tx, unpublished, epoch, sourceParent,
			PublicationSourceSelection{MediaVariantID: variant}, PublicationAudioInput{MediaVariantID: variant},
			FirstPublicationSourceSelection{AssociationID: association, Associations: sources}); err != nil {
			return err
		}
		return requestMatchingApplyPublicationReconciliation(ctx, tx, matchingParent,
			[]uuid.UUID{first, unpublished, published, stale})
	}); err != nil {
		t.Fatal(err)
	}
	var requests []struct {
		PositionID      uuid.UUID `bun:"position_id"`
		RequiresCurrent bool      `bun:"requires_current"`
	}
	if err := fixture.db.NewRaw(`SELECT position_id,requires_current FROM publication_reconciliation_request`).Scan(ctx, &requests); err != nil {
		t.Fatal(err)
	}
	expected := map[uuid.UUID]bool{first: false, published: false, stale: true, unpublished: true}
	if len(requests) != len(expected) {
		t.Fatalf("reconciliation requests = %+v, want exactly four positions", requests)
	}
	for _, request := range requests {
		want, ok := expected[request.PositionID]
		if !ok || request.RequiresCurrent != want {
			t.Fatalf("unexpected reconciliation request %+v, expected requires_current by position %v", request, expected)
		}
		delete(expected, request.PositionID)
	}
	hasExpectedPositions := func(ids []uuid.UUID) bool {
		return len(ids) == 2 && ((ids[0] == published && ids[1] == first) || (ids[0] == first && ids[1] == published))
	}
	for _, parent := range []uuid.UUID{sourceParent, matchingParent} {
		var attributed []uuid.UUID
		if err := fixture.db.NewRaw(`SELECT position_id FROM scan_pipeline_publication_request
			WHERE parent_operation_id=? AND settled_at IS NULL`, parent).Scan(ctx, &attributed); err != nil {
			t.Fatal(err)
		}
		if !hasExpectedPositions(attributed) {
			t.Fatalf("scan parent %s attributed to %v, want CURRENT %s and first attempt %s", parent, attributed, published, first)
		}
	}
	var legacyOperations int
	if err := fixture.db.NewRaw(`SELECT count(*) FROM operation WHERE kind='publication_reconcile_v1'`).
		Scan(ctx, &legacyOperations); err != nil || legacyOperations != 0 {
		t.Fatalf("new requests wrote %d legacy operations, err=%v", legacyOperations, err)
	}
	if err := fixture.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := settleScanPipelinePublicationReconciliation(ctx, tx, epoch, published, 1); err != nil {
			return err
		}
		return settleScanPipelinePublicationReconciliation(ctx, tx, epoch, first, 1)
	}); err != nil {
		t.Fatal(err)
	}
	var pendingParents []uuid.UUID
	if err := fixture.db.NewRaw(`SELECT DISTINCT parent_operation_id FROM scan_pipeline_publication_request
		WHERE settled_at IS NULL`).Scan(ctx, &pendingParents); err != nil {
		t.Fatal(err)
	}
	if len(pendingParents) != 1 || pendingParents[0] != matchingParent {
		t.Fatalf("settling generation 1 left pending parents %v, want only %s", pendingParents, matchingParent)
	}
}

func TestScanPipelineCountsDistinctPendingPublicationPositions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture := newPublicationExecutionFixture(t)
	db, guard := fixture.db, fixture.guard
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
			{`WITH fixture_position AS (
				INSERT INTO release_track(id,release_id,track_id,medium,position)
				SELECT ?,release_id,track_id,medium,position+1 FROM release_track WHERE id=? RETURNING release_id, medium
			), fixture_medium AS (
				INSERT INTO release_medium(release_id,medium)
				SELECT DISTINCT release_id, medium FROM fixture_position
				ON CONFLICT (release_id,medium) DO NOTHING
			) SELECT 1 FROM fixture_position`, []any{second, guard.ExpectedPositionID}},
			// A migrated request can predate first publication. New writers
			// only request reconciliation for current publications.
			{`WITH requested AS (
				INSERT INTO publication_reconciliation_request(output_epoch,position_id,requested_generation)
				VALUES (?,?,1),(?,?,1) RETURNING output_epoch,position_id
			) INSERT INTO publication_reconciliation_dirty_scope(output_epoch,position_id,scope,generation)
				SELECT output_epoch,position_id,'automatic_matching',1 FROM requested`,
				[]any{guard.Epoch, guard.ExpectedPositionID, guard.Epoch, second}},
		} {
			if _, err := tx.NewRaw(stmt.query, stmt.args...).Exec(ctx); err != nil {
				return err
			}
		}
		if err := recordScanPipelinePublicationEvents(ctx, tx, matching, guard.Epoch,
			[]uuid.UUID{guard.ExpectedPositionID, second}); err != nil {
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
	assertPending("overlapping reconciliation requests and album work", 2, false)

	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := linkScanPipelinePublicationReconciliation(ctx, tx, guard.Epoch, guard.ExpectedPositionID,
			1, guard.OperationID); err != nil {
			return err
		}
		if err := settleScanPipelinePublicationReconciliation(ctx, tx, guard.Epoch, guard.ExpectedPositionID, 1); err != nil {
			return err
		}
		return settleScanPipelinePublicationReconciliation(ctx, tx, guard.Epoch, second, 1)
	}); err != nil {
		t.Fatal(err)
	}
	assertPending("uninitialized album counts only live positions", 2, false)

	obsoleteEpoch := uuid.New()
	exec(`UPDATE publication_automatic_album SET output_epoch=? WHERE apply_operation_id=?`, obsoleteEpoch, matching)
	assertPending("track attempt only", 1, false)
	exec(`WITH obsolete AS (
		UPDATE track_publication_attempt SET epoch=? WHERE operation_id=? RETURNING operation_id,epoch
	) UPDATE operation SET input_snapshot=jsonb_set(input_snapshot,'{output_epoch}',to_jsonb(obsolete.epoch))
	FROM obsolete WHERE operation.id=obsolete.operation_id`, obsoleteEpoch, guard.OperationID)
	assertPending("obsolete album and track attempt epoch", 0, false)
	exec(`UPDATE publication_automatic_album SET output_epoch=? WHERE apply_operation_id=?`, guard.Epoch, matching)
	exec(`UPDATE river_job SET state='completed',finalized_at=clock_timestamp()
		WHERE id=(SELECT job_id FROM scan_pipeline_album WHERE apply_operation_id=?)`, matching)
	exec(`INSERT INTO publication_automatic_album_position(apply_operation_id,position_id,album_delivery,position_job_id)
		SELECT album.apply_operation_id,(album.scope->0->>'position_id')::uuid,album.album_delivery,pipeline.job_id
		FROM publication_automatic_album album JOIN scan_pipeline_album pipeline USING (apply_operation_id)
		WHERE album.apply_operation_id=?`, matching)
	assertPending("initialized album keeps only selected position after planner completion", 1, false)

	exec(`INSERT INTO publication_automatic_album_position(apply_operation_id,position_id,album_delivery,done)
		SELECT album.apply_operation_id,(slot->>'position_id')::uuid,album.album_delivery,true
		FROM publication_automatic_album album
		CROSS JOIN LATERAL jsonb_array_elements(album.scope) WITH ORDINALITY AS scope(slot,ordinal)
		WHERE album.apply_operation_id=? AND ordinal>1`, matching)
	assertPending("relational dispatch keeps only the registered position", 1, false)
	exec(`UPDATE publication_automatic_album_position SET done=true WHERE apply_operation_id=?`, matching)
	assertPending("relational completion no longer contributes before album settlement", 0, false)

	exec(`UPDATE scan_pipeline_album SET completed_at=clock_timestamp() WHERE apply_operation_id=?`, matching)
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
		positionID, delivery := uuid.New(), uuid.New()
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
				VALUES (?,?,?,jsonb_build_array(jsonb_build_object('position_id',?::uuid)),?)`,
				[]any{apply, uuid.New(), uuid.New(), positionID, delivery}},
			{`INSERT INTO publication_automatic_album_cover_demand(apply_operation_id,album_delivery,position_id,edition_id,job_id)
				VALUES (?,?,?,?,?)`, []any{apply, delivery, positionID, uuid.Nil, coverJobID}},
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
	db := openPublicationExecutionDB(t)
	for _, tc := range []struct {
		name    string
		discard bool
	}{
		{name: "successful result unblocks the pending update"},
		{name: "retained terminal attempt needs manual retry", discard: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			fixture := preparePublicationResultFixtureWithDatabase(t, db, uuid.NewString())
			repository := NewSetupManagerRepository(fixture.db)
			inventory := NewSourceInventoryRepository(fixture.db)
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
			if err := fixture.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				if _, err := tx.NewRaw(`WITH requested AS (
					INSERT INTO publication_reconciliation_request(output_epoch,position_id,requested_generation)
					VALUES (?,?,1) RETURNING output_epoch,position_id
				) INSERT INTO publication_reconciliation_dirty_scope(output_epoch,position_id,scope,generation)
					SELECT output_epoch,position_id,'automatic_matching',1 FROM requested`,
					fixture.guard.Epoch, fixture.guard.ExpectedPositionID).Exec(ctx); err != nil {
					return err
				}
				return recordScanPipelinePublicationEvents(ctx, tx, matching, fixture.guard.Epoch, []uuid.UUID{fixture.guard.ExpectedPositionID})
			}); err != nil {
				t.Fatal(err)
			}
			blocked, err := repository.ReadPendingPublicationUpdate(ctx, fixture.guard.Epoch, fixture.guard.ExpectedPositionID)
			if err != nil || blocked != nil {
				t.Fatalf("a retained attempt must block the update: %+v, %v", blocked, err)
			}

			if tc.discard {
				exec(`UPDATE river_job SET state='discarded',finalized_at=clock_timestamp(),queue=? WHERE id=?`,
					publication.PreparationQueue, fixture.guard.RiverJobID)
				candidate := TerminalPublicationCandidate{
					OperationID: fixture.guard.OperationID, ApplicationAttempt: fixture.guard.ApplicationAttempt,
					RiverJobID: fixture.guard.RiverJobID, RiverState: "discarded",
				}
				failed, err := repository.FailTerminalPublication(ctx, candidate)
				if err != nil || !failed {
					t.Fatalf("fail retained publication: %t, %v", failed, err)
				}

				newerScan, newerGroup, newerMatching := uuid.New(), uuid.New(), uuid.New()
				exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
					VALUES (?,'scan_source','succeeded','finished','{}',clock_timestamp()),
						(?,'matching_evaluation_v1','succeeded','finished','{}',clock_timestamp())`, newerScan, newerMatching)
				exec(`INSERT INTO scan_pipeline_run(scan_operation_id,scan_attempt,started_at,scan_finished_at)
					VALUES(?,1,clock_timestamp(),clock_timestamp())`, newerScan)
				exec(`INSERT INTO scan_pipeline_match_request VALUES(?,1,?,1,false)`, newerScan, newerGroup)
				exec(`INSERT INTO scan_pipeline_match_admission(group_id,generation,run_id,acknowledged_at)
					VALUES(?,1,?,clock_timestamp())`, newerGroup, newerMatching)
				if err := fixture.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
					positions := []uuid.UUID{fixture.guard.ExpectedPositionID}
					if err := repository.RequestPublicationReconciliationWith(ctx, tx, fixture.guard.Epoch, positions, []string{"automatic_matching"}); err != nil {
						return err
					}
					return recordScanPipelinePublicationEvents(ctx, tx, newerMatching, fixture.guard.Epoch, positions)
				}); err != nil {
					t.Fatal(err)
				}
				if changed, err := repository.FailTerminalPublication(ctx, candidate); changed || err != nil {
					t.Fatalf("duplicate terminal delivery widened disposition: %t, %v", changed, err)
				}
				status, err := inventory.ReadScanPipelineStatusReadOnly(ctx, scan, 1)
				if err != nil || status.FinishedAt == nil || status.Publication.Pending != 0 || status.Publication.ManualRequired != 1 {
					t.Fatalf("terminal retained attempt must not hold the scan open: %+v, %v", status, err)
				}
				if newer, err := inventory.ReadScanPipelineStatusReadOnly(ctx, newerScan, 1); err != nil ||
					newer.FinishedAt != nil || newer.Publication.Pending != 1 || newer.Publication.ManualRequired != 0 {
					t.Fatalf("new scan inherited old failure: %+v, %v", newer, err)
				}
				if err := repository.MarkPublicationDeliveryReturned(ctx, fixture.guard); err != nil {
					t.Fatal(err)
				}
				client := openPublicationRetryRiver(t, ctx, fixture.db)
				retried, err := repository.RetryPublicationOperationAndEnqueue(ctx, fixture.guard.OperationID, client)
				if err != nil || retried == nil || retried.RiverJobID == nil {
					t.Fatalf("retry retained publication: %+v, %v", retried, err)
				}
				if retried, err := repository.RetryPublicationOperationAndEnqueue(ctx, fixture.guard.OperationID, client); err == nil || retried != nil {
					t.Fatalf("duplicate explicit retry: %+v, %v", retried, err)
				}
				old, err := inventory.ReadScanPipelineStatus(ctx, scan, 1)
				if err != nil || old.FinishedAt == nil || !old.FinishedAt.Equal(*status.FinishedAt) ||
					old.Publication != status.Publication {
					t.Fatalf("explicit retry reopened old scan: %+v, %v", old, err)
				}
				if newer, err := inventory.ReadScanPipelineStatus(ctx, newerScan, 1); err != nil ||
					newer.FinishedAt != nil || newer.Publication.Pending != 1 || newer.Publication.ManualRequired != 0 {
					t.Fatalf("explicit retry settled unrelated generation: %+v, %v", newer, err)
				}
				exec(`UPDATE river_job SET state='discarded',finalized_at=clock_timestamp() WHERE id=?`, *retried.RiverJobID)
				if changed, err := repository.FailTerminalPublication(ctx, candidate); changed || err != nil {
					t.Fatalf("stale first-attempt terminal callback settled retried work: %t, %v", changed, err)
				}
				secondCandidate := TerminalPublicationCandidate{
					OperationID: retried.ID, ApplicationAttempt: retried.Attempt,
					RiverJobID: *retried.RiverJobID, RiverState: candidate.RiverState,
				}
				if changed, err := repository.FailTerminalPublication(ctx, secondCandidate); !changed || err != nil {
					t.Fatalf("fail retried publication: %t, %v", changed, err)
				}
				if newer, err := inventory.ReadScanPipelineStatus(ctx, newerScan, 1); err != nil ||
					newer.FinishedAt == nil || newer.Publication.Pending != 0 || newer.Publication.ManualRequired != 1 {
					t.Fatalf("current failure did not settle the newer scan: %+v, %v", newer, err)
				}
				if stillOld, err := inventory.ReadScanPipelineStatus(ctx, scan, 1); err != nil ||
					stillOld.FinishedAt == nil || !stillOld.FinishedAt.Equal(*old.FinishedAt) ||
					stillOld.Publication != old.Publication {
					t.Fatalf("current failure rewrote old scan history: %+v, %v", stillOld, err)
				}
				return
			}
			if err := fixture.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				return linkScanPipelinePublicationReconciliation(ctx, tx, fixture.guard.Epoch, fixture.guard.ExpectedPositionID,
					1, fixture.guard.OperationID)
			}); err != nil {
				t.Fatal(err)
			}
			committed, err := repository.CommitPublicationResult(ctx, fixture.guard, publicationResultForFixture(fixture))
			if err != nil || !committed {
				t.Fatalf("commit publication: %t, %v", committed, err)
			}
			pending, err := repository.ReadPendingPublicationUpdate(ctx, fixture.guard.Epoch, fixture.guard.ExpectedPositionID)
			if err != nil || pending == nil || pending.ObservedGeneration != 1 {
				t.Fatalf("publication result did not unblock its pending generation: %+v, %v", pending, err)
			}
			status, err := inventory.ReadScanPipelineStatus(ctx, scan, 1)
			if err != nil || status.FinishedAt != nil || status.Publication.Pending != 1 || status.Publication.ManualRequired != 0 {
				t.Fatalf("scan must remain open until the pending generation is settled: %+v, %v", status, err)
			}
			if err := fixture.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				acknowledged, err := repository.AcknowledgePendingPublicationUpdateWith(ctx, tx, *pending)
				if err == nil && !acknowledged {
					return errors.New("pending reconciliation was not acknowledged")
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			status, err = inventory.ReadScanPipelineStatus(ctx, scan, 1)
			if err != nil || status.FinishedAt == nil || status.Publication.Pending != 0 {
				t.Fatalf("acknowledging the generation must settle the scan: %+v, %v", status, err)
			}
		})
	}
}

func TestScanPublicationFailureOnlyDisposesObservedProviderGeneration(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newPublicationExecutionFixture(t)
	repo, guard := NewSetupManagerRepository(f.db), f.guard
	input := publicationProviderTagFixture(t)
	input.ProviderTags.Refresh = &PublicationProviderTagRefresh{
		ObservedGeneration: 1, TargetRelativePath: "refreshed.mka", PathTemplate: "{title}",
		DeltaDigest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}
	var requestedAt time.Time
	older, newer := uuid.New(), uuid.New()
	if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewRaw(`UPDATE track_publication_attempt SET frozen_inputs=?::jsonb WHERE operation_id=?`,
			string(mustPublicationJSON(input)), guard.OperationID).Exec(ctx); err != nil {
			return err
		}
		positions := []uuid.UUID{guard.ExpectedPositionID}
		for _, parent := range []uuid.UUID{older, newer} {
			if err := repo.RequestPublicationReconciliationWith(ctx, tx, guard.Epoch, positions, []string{musicbrainzMetadataReconciliationScope}); err != nil {
				return err
			}
			if err := recordScanPipelinePublicationEvents(ctx, tx, parent, guard.Epoch, positions); err != nil {
				return err
			}
		}
		if _, err := tx.NewRaw(`UPDATE river_job SET state='discarded',finalized_at=clock_timestamp() WHERE id=?`,
			guard.RiverJobID).Exec(ctx); err != nil {
			return err
		}
		return tx.NewRaw(`SELECT clock_timestamp()`).Scan(ctx, &requestedAt)
	}); err != nil {
		t.Fatal(err)
	}
	if changed, err := repo.FailTerminalPublication(ctx, TerminalPublicationCandidate{
		OperationID: guard.OperationID, ApplicationAttempt: guard.ApplicationAttempt,
		RiverJobID: guard.RiverJobID, RiverState: "discarded",
	}); err != nil || !changed {
		t.Fatalf("fail first generation: %t, %v", changed, err)
	}
	var manual bool
	var settled *time.Time
	if err := f.db.NewRaw(`SELECT manual,settled_at FROM scan_pipeline_publication_request
		WHERE parent_operation_id=? AND generation=1`, older).Scan(ctx, &manual, &settled); err != nil ||
		!manual || settled == nil || settled.Before(requestedAt) {
		t.Fatalf("first generation disposition = %t, %v, %v (requested by %v)", manual, settled, err, requestedAt)
	}
	var done bool
	if err := f.db.NewRaw(`SELECT manual,settled_at IS NOT NULL FROM scan_pipeline_publication_request
		WHERE parent_operation_id=? AND generation=2`, newer).Scan(ctx, &manual, &done); err != nil || manual || done {
		t.Fatalf("newer generation must remain pending: manual=%t settled=%t err=%v", manual, done, err)
	}
}
