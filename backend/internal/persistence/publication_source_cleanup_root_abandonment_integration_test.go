//go:build integration

package persistence

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestPublicationSourceCleanupRootAbandonmentPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	preservePublicationRemoveSourcesSetting(t, db)
	f := returnFailedRetryForReplacementWithDatabase(t, db, uuid.NewString())

	// Prove the normal writer persisted a real consumed retry with an unresolved
	// frontier before exercising root deletion.
	var incomplete int
	if err := f.fixture.db.NewRaw(`SELECT count(*) FROM source_cleanup_explicit_retry_resolution r
		JOIN source_cleanup_explicit_retry_item i ON i.retry_id=r.retry_id AND i.item_id=r.item_id
		WHERE i.original_operation_id=? AND r.completed_at IS NULL AND r.resolution_kind IS NULL`, f.originalID).Scan(ctx, &incomplete); err != nil || incomplete != 1 {
		t.Fatalf("persisted incomplete retry resolution=%d,%v; want one", incomplete, err)
	}

	// A returned delivery with incomplete evidence cannot retire its journal
	// through settlement. Root abandonment must explicitly account for it.
	beforeSettlement := snapshotRejectedFrontierRewrite(t, f, f.newGuard.OperationID)
	if settled, err := f.repository.SettlePublicationSourceCleanupExplicitRetry(ctx, f.newGuard); err != nil || settled {
		t.Fatalf("settle returned incomplete retry = %t, %v; want blocked", settled, err)
	}
	for key, after := range snapshotRejectedFrontierRewrite(t, f, f.newGuard.OperationID) {
		if after != beforeSettlement[key] {
			t.Errorf("rejected settlement changed %s", key)
		}
	}

	var rootID uuid.UUID
	if err := f.fixture.db.NewRaw(`SELECT source_root_id FROM source_cleanup_owner WHERE operation_id=? LIMIT 1`, f.originalID).Scan(ctx, &rootID); err != nil {
		t.Fatal(err)
	}
	var configuredPath string
	if err := f.fixture.db.NewRaw(`SELECT configured_path FROM source_root WHERE id=?`, rootID).Scan(ctx, &configuredPath); err != nil {
		t.Fatal(err)
	}
	repository := NewSourceInventoryRepository(f.fixture.db)
	rootLocations, err := repository.CountSourceLocations(ctx, rootID)
	if err != nil {
		t.Fatalf("count source locations before root deletion: %v", err)
	}
	if err := repository.DeleteSourceRootWithCleanup(ctx, rootID, configuredPath, rootLocations, func(context.Context, string, []SourceAnalysisArtifact) error {
		t.Error("root cleanup callback ran with a live River delivery")
		return nil
	}); err == nil {
		t.Fatal("abandoned cleanup while its River delivery was still running")
	}
	// The fixture owns active River workers. The production failure transitions
	// deliberately retain their durable jobs, so finalize those exact deliveries
	// before root deletion without rewriting their durable kind or arguments.
	var originalJobID int64
	if err := f.fixture.db.NewRaw(`SELECT river_job_id FROM operation WHERE id=?`, f.originalID).Scan(ctx, &originalJobID); err != nil {
		t.Fatalf("read original cleanup River job identity: %v", err)
	}
	for _, delivery := range []struct {
		operationID uuid.UUID
		jobID       int64
	}{{f.originalID, originalJobID}, {f.newGuard.OperationID, f.newGuard.RiverJobID}} {
		result, err := f.fixture.db.NewRaw(`UPDATE river_job
			SET state='cancelled',finalized_at=now()
			WHERE id=? AND args->>'operation_id'=? AND finalized_at IS NULL`, delivery.jobID, delivery.operationID.String()).Exec(ctx)
		if err != nil {
			t.Fatalf("finalize cleanup River delivery %d: %v", delivery.jobID, err)
		}
		if affected, err := result.RowsAffected(); err != nil || affected != 1 {
			t.Fatalf("finalized cleanup River delivery %d rows=%d,%v; want exactly one", delivery.jobID, affected, err)
		}
	}

	publicationBefore := rootAbandonmentPublicationEvidence(t, f)
	callbackErr := errors.New("injected cleanup failure")
	if err := repository.DeleteSourceRootWithCleanup(ctx, rootID, configuredPath, rootLocations, func(context.Context, string, []SourceAnalysisArtifact) error { return callbackErr }); !errors.Is(err, callbackErr) {
		t.Fatalf("failed cleanup callback error=%v; want injected error", err)
	}
	var receipts int
	if err := f.fixture.db.NewRaw(`SELECT count(*) FROM source_cleanup_root_abandonment WHERE original_operation_id=?`, f.originalID).Scan(ctx, &receipts); err != nil || receipts != 0 {
		t.Fatalf("abandonment receipts after callback rollback=%d,%v; want zero", receipts, err)
	}

	deleteAbandonedCleanupRootWhileStagedAnalysisIsAdmitted(t, f.fixture.db, func(ctx context.Context) error {
		return repository.DeleteSourceRootWithCleanup(ctx, rootID, configuredPath, rootLocations, nil)
	})
	var preserved int
	if err := f.fixture.db.NewRaw(`SELECT
		(SELECT count(*) FROM source_cleanup_root_abandonment WHERE original_operation_id=? AND root_id=? AND evidence IS NOT NULL)
		+ (SELECT count(*) FROM source_cleanup_owner WHERE operation_id=? AND source_root_id=?)
		+ (SELECT count(*) FROM source_cleanup_explicit_retry WHERE original_operation_id=?)
		+ (SELECT count(*) FROM source_root WHERE id=?)`, f.originalID, rootID, f.originalID, rootID, f.originalID, rootID).Scan(ctx, &preserved); err != nil || preserved != 1 {
		t.Fatalf("receipt plus removed graph/root count=%d,%v; want archived receipt only", preserved, err)
	}
	publicationAfter := rootAbandonmentPublicationEvidence(t, f)
	if publicationAfter != publicationBefore {
		t.Fatalf("root abandonment changed CURRENT/library/namespace evidence:\nbefore %s\nafter  %s", publicationBefore, publicationAfter)
	}
}

func deleteAbandonedCleanupRootWhileStagedAnalysisIsAdmitted(t *testing.T, db *bun.DB, deleteRoot func(context.Context) error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	staged, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		cancel()
		_ = staged.Rollback()
	}()
	var stagedPID int
	if err := staged.NewRaw(`SELECT pg_backend_pid()`).Scan(ctx, &stagedPID); err != nil {
		t.Fatal(err)
	}
	if err := advisoryXactLock(ctx, staged, true, toolsCoordinationNamespace, workDirectoryCoordinationLock); err != nil {
		t.Fatal(err)
	}

	finished := make(chan error, 1)
	go func() { finished <- deleteRoot(ctx) }()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		// Wait for the wide retry (the scoped pass can share this gate).
		// Both a correctly ordered request and the old trigger upgrade
		// wait on this exact key, so next prove output is still available.
		var waiting bool
		if err := db.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM pg_locks l WHERE l.locktype='advisory' AND NOT l.granted
			AND l.classid=? AND l.objid=? AND ?=ANY(pg_blocking_pids(l.pid)))`,
			toolsCoordinationNamespace, workDirectoryCoordinationLock, stagedPID).Scan(ctx, &waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case err := <-finished:
			t.Fatalf("root deletion finished before reaching the work-directory gate: %v", err)
		case <-ctx.Done():
			t.Fatalf("wide retry did not wait for the work-directory gate: %v", ctx.Err())
		case <-ticker.C:
		}
	}
	var outputAvailable bool
	if err := staged.NewRaw(`SELECT pg_try_advisory_xact_lock_shared(?,?)`,
		toolsCoordinationNamespace, outputAdmissionGateKey).Scan(ctx, &outputAvailable); err != nil || !outputAvailable {
		t.Fatalf("staged analysis could not acquire output while wide retry waited for work directory: available=%t, err=%v",
			outputAvailable, err)
	}
	if err := staged.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-finished:
		if err != nil {
			t.Fatalf("delete abandoned failed-cleanup root: %v", err)
		}
	case <-ctx.Done():
		t.Fatalf("wide retry did not finish after staged analysis released its gates: %v", ctx.Err())
	}
}

func rootAbandonmentPublicationEvidence(t *testing.T, f retryResolutionFixture) string {
	t.Helper()
	var evidence string
	err := f.fixture.db.NewRaw(`SELECT jsonb_build_object(
		'current', COALESCE((SELECT to_jsonb(p) FROM track_publication p WHERE p.position_id=?), 'null'::jsonb),
		'library', COALESCE((SELECT to_jsonb(rt) FROM release_track rt WHERE rt.id=?), 'null'::jsonb),
		'namespace_claims', COALESCE((SELECT jsonb_agg(to_jsonb(c) ORDER BY c.id)
			FROM publication_namespace_claim c
			WHERE c.epoch=? AND (c.owner_position_id=? OR EXISTS (
				SELECT 1 FROM publication_namespace_reservation r
				WHERE r.namespace_claim_id=c.id AND r.position_id=?
			))), '[]'::jsonb),
		'namespace_reservations', COALESCE((SELECT jsonb_agg(to_jsonb(r) ORDER BY r.namespace_claim_id,r.generation)
			FROM publication_namespace_reservation r WHERE r.position_id=?), '[]'::jsonb)
	)::text`, f.newGuard.PositionID, f.newGuard.PositionID, f.newGuard.Epoch,
		f.newGuard.PositionID, f.newGuard.PositionID, f.newGuard.PositionID).Scan(f.ctx, &evidence)
	if err != nil {
		t.Fatalf("capture CURRENT/library/namespace evidence: %v", err)
	}
	return evidence
}
