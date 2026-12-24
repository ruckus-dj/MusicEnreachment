//go:build integration

package persistence

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestPublicationSourceCleanupRequiresExactStampedDeliveryPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f, _, _ := publicationSourceCleanupReadyFixture(t)
	repo := NewSetupManagerRepository(testpostgres.CheckOptimisticSQL(t, f.db))
	if _, err := f.db.NewRaw(`UPDATE source_root SET status=?`, SourceRootStatusAvailable).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	inserter := new(publicationSourceCleanupTestInserter)
	request := PublicationSourceCleanupAdmission{PositionID: f.guard.ExpectedPositionID, ExpectedEpoch: f.guard.Epoch, ExpectedGeneration: f.guard.CandidateGeneration}
	admitted, err := repo.AdmitPublicationSourceCleanup(ctx, request, inserter)
	if err != nil || admitted.OperationID == uuid.Nil {
		t.Fatalf("admit cleanup = %+v, %v", admitted, err)
	}
	args, err := json.Marshal(inserter.args)
	if err != nil {
		t.Fatal(err)
	}
	stamp := deliverydiagnostic.ExecutionStamp{Attempt: 1, AttemptedAt: time.Now().UTC().Truncate(time.Microsecond)}
	if err := f.db.NewRaw(`SELECT river_job_id FROM operation WHERE id=?`, admitted.OperationID).Scan(ctx, &stamp.JobID); err != nil {
		t.Fatal(err)
	}
	guard := PublicationSourceCleanupDeliveryGuard{OperationID: admitted.OperationID, ApplicationAttempt: 1, RiverJobID: stamp.JobID,
		RiverAttempt: stamp.Attempt, ClaimUUID: uuid.New(), BootUUID: uuid.New(), DeliveryToken: "stamped-cleanup",
		Epoch: f.guard.Epoch, PositionID: request.PositionID}
	setJob := func(queue string, attemptedAt time.Time) {
		t.Helper()
		if _, err := f.db.NewRaw(`UPDATE river_job SET state='running',attempt=1,queue=?,attempted_at=?,args=?::jsonb WHERE id=?`,
			queue, attemptedAt, string(args), stamp.JobID).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	live := deliverydiagnostic.WithExecutionStamp(ctx, stamp)
	reused := stamp
	reused.AttemptedAt = stamp.AttemptedAt.Add(time.Second)
	reusedCtx := deliverydiagnostic.WithExecutionStamp(ctx, reused)
	setJob("default", stamp.AttemptedAt)
	if outcome, err := repo.ClaimPublicationSourceCleanupDelivery(live, guard); outcome != PublicationDeliveryBlocked || err != nil {
		t.Fatalf("claim on wrong queue = %v, %v", outcome, err)
	}
	setJob(MaintenanceQueue, stamp.AttemptedAt)
	if outcome, err := repo.ClaimPublicationSourceCleanupDelivery(reusedCtx, guard); outcome != PublicationDeliveryBlocked || err != nil {
		t.Fatalf("claim with wrong timestamp = %v, %v", outcome, err)
	}
	if outcome, err := repo.ClaimPublicationSourceCleanupDelivery(live, guard); outcome != PublicationDeliveryAcquired || err != nil {
		t.Fatalf("claim for exact execution = %v, %v", outcome, err)
	}
	setJob(MaintenanceQueue, reused.AttemptedAt)
	if started, err := repo.StartPublicationSourceCleanupExecution(reusedCtx, guard); started || err != nil {
		t.Fatalf("start under a reused River attempt and old claim = %v, %v", started, err)
	}
	setJob(MaintenanceQueue, stamp.AttemptedAt)
	if started, err := repo.StartPublicationSourceCleanupExecution(live, guard); !started || err != nil {
		t.Fatalf("start for exact execution = %v, %v", started, err)
	}
	itemID := mustCleanupItemID(t, ctx, f, admitted.OperationID)
	setJob("default", stamp.AttemptedAt)
	refuse := func(context.Context, PublicationSourceCleanupRemovalRequest) (PublicationSourceCleanupNativeOutcome, error) {
		t.Error("native callback ran without the exact stamped authority")
		return PublicationSourceCleanupNativeUnresolved, nil
	}
	if outcome, proof, err := repo.RemovePublicationSourceCleanupItem(live, guard, itemID, refuse); outcome != PublicationSourceCleanupRemovalBlocked || proof != nil || err != nil {
		t.Fatalf("remove with a wrong queue = %v, %v, %v", outcome, proof, err)
	}
	setJob(MaintenanceQueue, reused.AttemptedAt)
	if outcome, proof, err := repo.RemovePublicationSourceCleanupItem(live, guard, itemID, refuse); outcome != PublicationSourceCleanupRemovalBlocked || proof != nil || err != nil {
		t.Fatalf("remove after River reused the attempt = %v, %v, %v", outcome, proof, err)
	}
	setJob(MaintenanceQueue, stamp.AttemptedAt)
	outcome, proof, err := repo.RemovePublicationSourceCleanupItem(live, guard, itemID, func(context.Context, PublicationSourceCleanupRemovalRequest) (PublicationSourceCleanupNativeOutcome, error) {
		setJob(MaintenanceQueue, reused.AttemptedAt)
		return PublicationSourceCleanupNativeRemoved, nil
	})
	if outcome != PublicationSourceCleanupRemovalCompleted || proof != nil || err != nil {
		t.Fatalf("successful native completion after River changed = %v, %v, %v", outcome, proof, err)
	}
}

func TestPublicationSourceCleanupConcurrentUnrelatedAndSameSourcePostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigratedWithRiver(t)
	ctx, f, repo, guard, operationID, itemID, _ := setupStartedCleanupRemovalWithDatabase(t, db, uuid.NewString())
	other, _, variant := publicationSourceCleanupReadyFixtureWithDatabase(t, db, uuid.NewString())
	// Use different locations, works, and variants on the same root. An
	// unlink must not reserve its root or the output epoch exclusively.
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		location, work := uuid.New(), uuid.New()
		if _, err := tx.NewRaw(`INSERT INTO source_location
			(id,source_root_id,relative_path,size_bytes,mtime,last_seen_scan_generation,probe_status,media_variant_id)
			SELECT ?,o.source_root_id,'other.flac',l.size_bytes,l.mtime,1,'audio',l.media_variant_id
			FROM source_cleanup_owner o CROSS JOIN source_location l
			WHERE o.operation_id=? AND l.media_variant_id=?`, location, operationID, variant).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`INSERT INTO source_analysis_work
			(id,location_id,source_root_id,configured_path,inventory_path,relative_path,size_bytes,mtime,origin_scan_operation_id,current_location_id)
			SELECT ?,l.id,r.id,r.configured_path,r.inventory_path,l.relative_path,l.size_bytes,l.mtime,?,l.id
			FROM source_location l JOIN source_root r ON r.id=l.source_root_id WHERE l.id=?`, work, other.guard.OperationID, location).Exec(ctx); err != nil {
			return err
		}
		if _, err := tx.NewRaw(`DELETE FROM source_work_variant_identity WHERE media_variant_id=?`, variant).Exec(ctx); err != nil {
			return err
		}
		_, err := tx.NewRaw(`INSERT INTO source_work_variant_identity(work_id,media_variant_id) VALUES (?,?)`, work, variant).Exec(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	type result struct {
		outcome PublicationSourceCleanupRemovalOutcome
		err     error
	}
	entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan result, 1)
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	go func() {
		outcome, _, err := repo.RemovePublicationSourceCleanupItem(runCtx, guard, itemID, func(ctx context.Context, _ PublicationSourceCleanupRemovalRequest) (PublicationSourceCleanupNativeOutcome, error) {
			close(entered)
			select {
			case <-release:
				return PublicationSourceCleanupNativeRemoved, nil
			case <-ctx.Done():
				return PublicationSourceCleanupNativeUnresolved, ctx.Err()
			}
		})
		finished <- result{outcome, err}
	}()
	defer unblock()
	select {
	case <-entered:
	case got := <-finished:
		t.Fatalf("first unlink never entered: %v, %v", got.outcome, got.err)
	case <-runCtx.Done():
		t.Fatal(runCtx.Err())
	}

	// A second invocation against the same source cannot run while the first
	// callback still has authority.
	blockedCtx, stopBlocked := context.WithTimeout(runCtx, time.Second)
	outcome, proof, err := repo.RemovePublicationSourceCleanupItem(blockedCtx, guard, itemID, func(context.Context, PublicationSourceCleanupRemovalRequest) (PublicationSourceCleanupNativeOutcome, error) {
		t.Error("overlapping same-source callback entered")
		return PublicationSourceCleanupNativeUnresolved, nil
	})
	stopBlocked()
	if outcome != PublicationSourceCleanupRemovalBlocked || proof != nil || err != nil {
		t.Fatalf("overlapping same-source removal = %v, %v", outcome, err)
	}
	// A new borrower can commit during the already-authorized callback. It is
	// not evidence for a new unlink, which would have to revalidate its inputs.
	borrowerCtx, stopBorrower := context.WithTimeout(runCtx, time.Second)
	_, err = db.NewRaw(`WITH fixture_position AS (
		INSERT INTO release_track(release_id,position,track_id,medium)
		SELECT release_id,position+1000,track_id,medium FROM release_track WHERE id=? RETURNING release_id, medium
	), fixture_medium AS (
		INSERT INTO release_medium(release_id,medium)
		SELECT DISTINCT release_id, medium FROM fixture_position
		ON CONFLICT (release_id,medium) DO NOTHING
	) SELECT 1 FROM fixture_position`,
		guard.PositionID).Exec(borrowerCtx)
	stopBorrower()
	if err != nil {
		t.Fatalf("late borrower insert was blocked by the cleanup callback: %v", err)
	}

	otherGuard, otherOperation := admitAndClaimReadySourceCleanup(t, runCtx, other, repo)
	if started, err := repo.StartPublicationSourceCleanupExecution(runCtx, otherGuard); !started || err != nil {
		t.Fatalf("unrelated cleanup start = %v, %v", started, err)
	}
	otherItem := mustCleanupItemID(t, runCtx, other, otherOperation)
	outcome, _, err = repo.RemovePublicationSourceCleanupItem(runCtx, otherGuard, otherItem, successfulPublicationSourceCleanupRemoval)
	if outcome != PublicationSourceCleanupRemovalCompleted || err != nil {
		t.Fatalf("unrelated unlink = %v, %v", outcome, err)
	}
	if settled, err := repo.SettlePublicationSourceCleanup(runCtx, otherGuard); !settled || err != nil {
		t.Fatalf("unrelated settlement = %v, %v", settled, err)
	}
	// A terminal River event can change the visible status but cannot release
	// the retained owner, infer writer exit, or allow an explicit retry.
	if _, err := f.db.NewRaw(`UPDATE river_job SET state='discarded',queue=?,finalized_at=now() WHERE id=?`,
		MaintenanceQueue, guard.RiverJobID).Exec(runCtx); err != nil {
		t.Fatal(err)
	}
	if err := repo.RecoverTerminalPublicationSourceCleanupExecutions(runCtx, guard.RiverJobID); err != nil {
		t.Fatal(err)
	}
	assertCleanupOperationState(t, runCtx, repo, operationID, "failed", "cleanup_recovery_required")
	assertCleanupRemovalRetained(t, runCtx, f, operationID)
	var executingWithUnresolvedStart bool
	if err := f.db.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM publication_execution_claim c JOIN source_cleanup_item i ON i.operation_id=c.operation_id
		WHERE c.operation_id=? AND c.claim_uuid=? AND c.state='executing'
		AND i.id=? AND i.mutation_started_at IS NOT NULL AND i.mutation_completed_at IS NULL)`,
		operationID, guard.ClaimUUID, itemID).Scan(runCtx, &executingWithUnresolvedStart); err != nil || !executingWithUnresolvedStart {
		t.Fatalf("executing claim and unresolved start while callback is live = %v, %v", executingWithUnresolvedStart, err)
	}
	if retry, err := repo.AdmitPublicationSourceCleanupExplicitRetry(runCtx, operationID, new(publicationSourceCleanupTestInserter)); err != nil || retry.OperationID != uuid.Nil || len(retry.Blockers) == 0 {
		t.Fatalf("explicit retry while callback is live = %+v, %v; want blocked", retry, err)
	}
	unblock()
	select {
	case got := <-finished:
		if got.outcome != PublicationSourceCleanupRemovalCompleted || got.err != nil {
			t.Fatalf("first unlink = %v, %v", got.outcome, got.err)
		}
	case <-runCtx.Done():
		t.Fatal(runCtx.Err())
	}
	assertCleanupRemovalRetained(t, runCtx, f, operationID)
}

func setupStartedCleanupRemoval(t *testing.T) (context.Context, publicationExecutionFixture, *SetupManagerRepository, PublicationSourceCleanupDeliveryGuard, uuid.UUID, uuid.UUID, PublicationSourceCleanupRemovalRequest) {
	t.Helper()
	return setupStartedCleanupRemovalWithDatabase(t, nil, "")
}

func setupStartedCleanupRemovalWithDatabase(t *testing.T, db *bun.DB, scope string) (context.Context, publicationExecutionFixture, *SetupManagerRepository, PublicationSourceCleanupDeliveryGuard, uuid.UUID, uuid.UUID, PublicationSourceCleanupRemovalRequest) {
	t.Helper()
	ctx := context.Background()
	var f publicationExecutionFixture
	var repo *SetupManagerRepository
	var variantID domain.MediaVariantID
	if db == nil {
		f, repo, variantID = publicationSourceCleanupReadyFixture(t)
	} else {
		f, repo, variantID = publicationSourceCleanupReadyFixtureWithDatabase(t, db, scope)
	}
	if _, err := f.db.NewRaw(`UPDATE track_source SET decision_method='automatic',decision_origin='matching' WHERE media_variant_id=?`, variantID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	workRoot := t.TempDir()
	var sourceRootID uuid.UUID
	if err := f.db.NewRaw(`SELECT source_root_id FROM source_analysis_work WHERE id IN (SELECT work_id FROM source_work_variant_identity WHERE media_variant_id=?)`, variantID).Scan(ctx, &sourceRootID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.NewRaw(`UPDATE source_root SET configured_path=?,inventory_path=? WHERE id=?`, workRoot, workRoot, sourceRootID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.NewRaw(`UPDATE source_analysis_work SET configured_path=?,inventory_path=? WHERE source_root_id=?`, workRoot, workRoot, sourceRootID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	guard, operationID := admitAndClaimSourceCleanup(t, ctx, f, repo)
	started, err := repo.StartPublicationSourceCleanupExecution(ctx, guard)
	if err != nil || !started {
		t.Fatalf("start cleanup = %v, %v", started, err)
	}
	var itemID uuid.UUID
	if err := f.db.NewRaw(`SELECT id FROM source_cleanup_item WHERE operation_id=?`, operationID).Scan(ctx, &itemID); err != nil {
		t.Fatal(err)
	}
	var snapshot []byte
	if err := f.db.NewRaw(`SELECT source_snapshot FROM source_cleanup_item WHERE id=?`, itemID).Scan(ctx, &snapshot); err != nil {
		t.Fatal(err)
	}
	var frozen publicationSourceCleanupSnapshot
	if err := decodeStrictJSON(snapshot, &frozen); err != nil {
		t.Fatal(err)
	}
	mtime, err := time.Parse(time.RFC3339Nano, frozen.Mtime)
	if err != nil {
		t.Fatal(err)
	}
	request := PublicationSourceCleanupRemovalRequest{ConfiguredRootPath: frozen.ConfiguredPath, RelativePath: frozen.RelativePath, SizeBytes: frozen.SizeBytes, MTime: mtime}
	return ctx, f, repo, guard, operationID, itemID, request
}

func successfulPublicationSourceCleanupRemoval(context.Context, PublicationSourceCleanupRemovalRequest) (PublicationSourceCleanupNativeOutcome, error) {
	return PublicationSourceCleanupNativeRemoved, nil
}

func testRemovePublicationSourceCleanupItemConcurrentSingleCallbackPostgreSQL(t *testing.T, db *bun.DB) {
	scope := uuid.NewString()
	preservePublicationRemoveSourcesSetting(t, db)
	ctx, _, repo, guard, _, itemID, _ := setupStartedCleanupRemovalWithDatabase(t, db, scope)
	var calls atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	remove := func(context.Context, PublicationSourceCleanupRemovalRequest) (PublicationSourceCleanupNativeOutcome, error) {
		if calls.Add(1) == 1 {
			close(entered)
		}
		<-release
		return PublicationSourceCleanupNativeRemoved, nil
	}
	results := make(chan PublicationSourceCleanupRemovalOutcome, 2)
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			result, _, err := repo.RemovePublicationSourceCleanupItem(ctx, guard, itemID, remove)
			results <- result
			errs <- err
		}()
	}
	<-entered
	close(release)
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	completed, blocked := 0, 0
	for result := range results {
		switch result {
		case PublicationSourceCleanupRemovalCompleted:
			completed++
		case PublicationSourceCleanupRemovalBlocked, PublicationSourceCleanupRemovalAlreadyCompleted:
			blocked++
		default:
			t.Fatalf("unexpected outcome %v", result)
		}
	}
	if calls.Load() != 1 || completed != 1 || blocked != 1 {
		t.Fatalf("calls=%d completed=%d blocked=%d", calls.Load(), completed, blocked)
	}
}

func testRemovePublicationSourceCleanupItemDeferredCommitFailureDoesNotRetryPostgreSQL(t *testing.T, db *bun.DB) {
	scope := uuid.NewString()
	preservePublicationRemoveSourcesSetting(t, db)
	ctx, f, repo, guard, _, itemID, _ := setupStartedCleanupRemovalWithDatabase(t, db, scope)
	t.Cleanup(func() {
		_, _ = f.db.ExecContext(ctx, `DROP TRIGGER IF EXISTS fail_cleanup_completion_commit ON source_cleanup_item; DROP FUNCTION IF EXISTS fail_cleanup_completion_commit()`)
	})
	if _, err := f.db.ExecContext(ctx, `CREATE FUNCTION fail_cleanup_completion_commit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.mutation_completed_at IS NOT NULL THEN RAISE EXCEPTION 'injected completion commit failure'; END IF; RETURN NEW; END $$; CREATE CONSTRAINT TRIGGER fail_cleanup_completion_commit AFTER UPDATE ON source_cleanup_item DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION fail_cleanup_completion_commit()`); err != nil {
		t.Fatal(err)
	}
	calls := 0
	remove := func(context.Context, PublicationSourceCleanupRemovalRequest) (PublicationSourceCleanupNativeOutcome, error) {
		calls++
		return PublicationSourceCleanupNativeRemoved, nil
	}
	outcome, proof, err := repo.RemovePublicationSourceCleanupItem(ctx, guard, itemID, remove)
	if outcome != PublicationSourceCleanupRemovalBlocked || proof != nil || err == nil || !strings.Contains(err.Error(), "injected completion commit failure") || calls != 1 {
		t.Fatalf("commit failure=%v,%v calls=%d", outcome, err, calls)
	}
	var started, completed any
	if err := f.db.NewRaw(`SELECT mutation_started_at,mutation_completed_at FROM source_cleanup_item WHERE id=?`, itemID).Scan(ctx, &started, &completed); err != nil {
		t.Fatal(err)
	}
	if started == nil || completed != nil {
		t.Fatalf("commit rollback frontier started=%v completed=%v", started, completed)
	}
	var markers int
	if err := f.db.NewRaw(`SELECT count(*) FROM source_cleanup_completion WHERE work_id=(SELECT work_id FROM source_cleanup_owner WHERE item_id=?)`, itemID).Scan(ctx, &markers); err != nil || markers != 0 {
		t.Fatalf("rolled-back completion markers=%d, %v", markers, err)
	}
	if _, err := f.db.ExecContext(ctx, `DROP TRIGGER fail_cleanup_completion_commit ON source_cleanup_item; DROP FUNCTION fail_cleanup_completion_commit()`); err != nil {
		t.Fatal(err)
	}
	outcome, proof, err = repo.RemovePublicationSourceCleanupItem(ctx, guard, itemID, remove)
	if outcome != PublicationSourceCleanupRemovalBlocked || proof != nil || err != nil || calls != 1 {
		t.Fatalf("retry after uncertain mutation=%v,%v calls=%d", outcome, err, calls)
	}
	if returned, err := repo.ReturnPublicationSourceCleanupDelivery(ctx, guard, nil); err != nil || returned {
		t.Fatalf("return after uncertain completion commit = %t, %v", returned, err)
	}
	if outcome, err := repo.FailPublicationSourceCleanupDelivery(ctx, guard, "source removal commit failed", proof); err != nil || outcome != PublicationSourceCleanupFailureRecoveryRequired {
		t.Fatalf("native success with failed commit must retain recovery authority: %s,%v", outcome, err)
	}
}

func testRemovePublicationSourceCleanupItemRechecksPermissionAfterFrontierPostgreSQL(t *testing.T, db *bun.DB) {
	scope := uuid.NewString()
	preservePublicationRemoveSourcesSetting(t, db)
	ctx, f, repo, guard, _, itemID, _ := setupStartedCleanupRemovalWithDatabase(t, db, scope)
	t.Cleanup(func() {
		_, _ = f.db.ExecContext(ctx, `DROP TRIGGER IF EXISTS disable_cleanup_after_frontier ON source_cleanup_item; DROP FUNCTION IF EXISTS disable_cleanup_after_frontier()`)
	})
	if _, err := f.db.ExecContext(ctx, `CREATE FUNCTION disable_cleanup_after_frontier() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF OLD.mutation_started_at IS NULL AND NEW.mutation_started_at IS NOT NULL AND NEW.mutation_completed_at IS NULL THEN UPDATE app_setting SET setting_value='false' WHERE setting_name='publication_remove_sources'; END IF; RETURN NEW; END $$; CREATE CONSTRAINT TRIGGER disable_cleanup_after_frontier AFTER UPDATE ON source_cleanup_item DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION disable_cleanup_after_frontier()`); err != nil {
		t.Fatal(err)
	}
	calls := 0
	outcome, proof, err := repo.RemovePublicationSourceCleanupItem(ctx, guard, itemID, func(context.Context, PublicationSourceCleanupRemovalRequest) (PublicationSourceCleanupNativeOutcome, error) {
		calls++
		return PublicationSourceCleanupNativeRemoved, nil
	})
	if err != nil || outcome != PublicationSourceCleanupRemovalBlocked || proof == nil || calls != 0 {
		t.Fatalf("permission recheck=%v,%v calls=%d", outcome, err, calls)
	}
	var started, completed any
	if err := f.db.NewRaw(`SELECT mutation_started_at,mutation_completed_at FROM source_cleanup_item WHERE id=?`, itemID).Scan(ctx, &started, &completed); err != nil {
		t.Fatal(err)
	}
	if started == nil || completed != nil {
		t.Fatalf("blocked frontier started=%v completed=%v", started, completed)
	}
	if outcome, err := repo.FailPublicationSourceCleanupDelivery(ctx, guard, "source removal permission changed", proof); err != nil || outcome != PublicationSourceCleanupFailureKnown {
		t.Fatalf("retire unused start=%s,%v", outcome, err)
	}
}

func assertCleanupRemovalRetained(t *testing.T, ctx context.Context, f publicationExecutionFixture, operationID uuid.UUID) {
	t.Helper()
	var owners, claims int
	if err := f.db.NewRaw(`SELECT count(*) FROM source_cleanup_owner WHERE operation_id=?`, operationID).Scan(ctx, &owners); err != nil {
		t.Fatal(err)
	}
	if err := f.db.NewRaw(`SELECT count(*) FROM publication_execution_claim WHERE operation_id=?`, operationID).Scan(ctx, &claims); err != nil {
		t.Fatal(err)
	}
	if owners == 0 || claims == 0 {
		t.Fatalf("retained cleanup owners=%d claims=%d", owners, claims)
	}
}
