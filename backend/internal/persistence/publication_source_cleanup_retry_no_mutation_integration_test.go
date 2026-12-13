//go:build integration

package persistence

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/migrations"
	"github.com/uptrace/bun"
)

func TestExplicitRetryNoMutationPostgreSQL(t *testing.T) {
	t.Parallel()
	runRetryResolutionScenarios(t, []retryResolutionScenario{
		{"never started survives multiple absent observations", retryNeverStartedRepeatedAbsence},
		{"unavailable root preserves original uncertainty", retryUnavailableRootPreservesUncertainty},
		{"matching file resolves original uncertainty", retryMatchingFileResolvesOriginalUncertainty},
		{"canceled native no-op preserves never started", retryCanceledNoMutation},
		{"canceled after start but before native callback", retryCanceledBeforeCallback},
		{"revalidation denies callback", retryRevalidationDeniesCallback},
		{"revalidation errors before callback", retryRevalidationErrorsBeforeCallback},
		{"failed authorized absence preserves prior uncertainty", retryFailedAuthorizedAbsence},
		{"transient no-op journal failure retries before owner return", func(t *testing.T, db *bun.DB, scope string) {
			retryNoMutationJournalCommitFailure(t, db, scope, true)
		}},
		{"persistent no-op journal failure does not authorize replacement", func(t *testing.T, db *bun.DB, scope string) {
			retryNoMutationJournalCommitFailure(t, db, scope, false)
		}},
		{"ambiguous commit reuses the exact no-op evidence", retryNoMutationJournalAmbiguousCommit},
	})
}

func retryNeverStartedRepeatedAbsence(t *testing.T, db *bun.DB, scope string) {
	f := newRetryResolutionFixtureWithDatabase(t, db, scope)
	guard := f.newGuard
	neverStarted := f.itemIDs[2]
	source := f.retrySource(t, neverStarted)
	removal := f.nativeSourceRemoval(t, neverStarted)
	assertExplicitRetryCompleted(t, f, guard, f.itemIDs[0], nil)
	assertExplicitRetryCompleted(t, f, guard, f.itemIDs[1], f.nativeSourceRemoval(t, f.itemIDs[1]))
	before := cleanupRetryRetainedEvidence(t, f.ctx, f.fixture, f.originalID)

	for i := range 3 {
		outcome, err := f.repository.ResolvePublicationSourceCleanupRetryItem(f.ctx, guard, neverStarted, removal)
		if outcome != PublicationSourceCleanupRetryResolutionBlocked || !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("delivery %d for still absent unstarted source: %s, %v", i, outcome, err)
		}
		var row SourceCleanupExplicitRetryResolution
		if err := db.NewSelect().Model(&row).Where("recovery_operation_id=? AND item_id=?", guard.OperationID, neverStarted).Scan(f.ctx); err != nil {
			t.Fatal(err)
		}
		if row.NoMutationAt == nil || row.NoMutationAt.Before(row.StartedAt) || row.CompletedAt != nil || row.ResolutionKind != nil {
			t.Fatalf("delivery %d did not journal a terminal no-op: %+v", i, row)
		}
		if outcome, err := f.repository.ResolvePublicationSourceCleanupRetryItem(f.ctx, guard, neverStarted,
			func(context.Context, PublicationSourceCleanupRemovalRequest) (PublicationSourceCleanupNativeOutcome, error) {
				t.Fatal("terminal no-op replay invoked native removal")
				return PublicationSourceCleanupNativeRemoved, nil
			}); outcome != PublicationSourceCleanupRetryResolutionBlocked || err != nil {
			t.Fatalf("terminal no-op replay=%s,%v", outcome, err)
		}
		if settled, err := f.repository.SettlePublicationSourceCleanupExplicitRetry(f.ctx, guard); err != nil || settled {
			t.Fatalf("terminal no-op settled retry=%t,%v", settled, err)
		}
		var completionExists bool
		if err := db.NewRaw(`SELECT EXISTS (SELECT 1 FROM source_cleanup_completion WHERE work_id=?)`, source.WorkID).
			Scan(f.ctx, &completionExists); err != nil || completionExists {
			t.Fatalf("terminal no-op recorded a cleanup completion marker: %t,%v", completionExists, err)
		}
		if i == 0 {
			if _, err := db.NewRaw(`UPDATE source_cleanup_explicit_retry_resolution SET no_mutation_at=NULL,
				completed_at=clock_timestamp(),resolution_kind='native_removed' WHERE retry_id=? AND item_id=?`, row.RetryID, row.ItemID).Exec(f.ctx); err == nil {
				t.Fatal("terminal no-op could be rewritten to completion")
			}
			assertRetryNoMutationRollbackBlocked(t, f)
		}
		guard = replaceReturnedRetryForTest(t, f, guard)
		assertIncomingRetryFrontierKinds(t, f, guard.OperationID, map[uuid.UUID]string{
			f.itemIDs[0]: "original_native_completed", f.itemIDs[1]: "absent_after_explicit_retry", neverStarted: "never_started",
		})
		var proofHasExactMarker bool
		if err := db.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM source_cleanup_recovery_state s, jsonb_array_elements(s.proof->'latest_resolutions') r
			WHERE s.original_operation_id=? AND r->>'item_id'=? AND (r->>'no_mutation_at')::timestamptz=?)
			AND NOT EXISTS (
			SELECT 1 FROM source_cleanup_recovery_state s, jsonb_array_elements(s.proof->'latest_resolutions') r
			WHERE s.original_operation_id=? AND r->>'item_id'<>? AND jsonb_exists(r, 'no_mutation_at'))`,
			f.originalID, neverStarted.String(), *row.NoMutationAt, f.originalID, neverStarted.String()).
			Scan(f.ctx, &proofHasExactMarker); err != nil || !proofHasExactMarker {
			t.Fatalf("retained frontier proof lost exact no-op timestamp: %t,%v", proofHasExactMarker, err)
		}
		if i == 0 {
			assertRetryNoMutationRollbackPreservesTransferredProof(t, f)
		}
	}
	if after := cleanupRetryRetainedEvidence(t, f.ctx, f.fixture, f.originalID); after != before {
		t.Fatalf("no-op retries changed retained source evidence:\nbefore %s\nafter  %s", before, after)
	}

	path := f.restoreRetrySource(t, neverStarted)
	assertExplicitRetryCompleted(t, f, guard, f.itemIDs[0], nil)
	assertExplicitRetryCompleted(t, f, guard, f.itemIDs[1], nil)
	assertExplicitRetryCompleted(t, f, guard, neverStarted, removal)
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("restored matching source was not removed: %v", err)
	}
	if settled, err := f.repository.SettlePublicationSourceCleanupExplicitRetry(f.ctx, guard); err != nil || !settled {
		t.Fatalf("settle after matching file reappears=%t,%v", settled, err)
	}
}

func retryUnavailableRootPreservesUncertainty(t *testing.T, db *bun.DB, scope string) {
	f := newRetryResolutionFixtureWithDatabase(t, db, scope)
	uncertain := f.itemIDs[1]
	snapshot := f.retrySource(t, uncertain)
	unavailable := snapshot.ConfiguredPath + "-unavailable"
	if err := os.Rename(snapshot.ConfiguredPath, unavailable); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Rename(unavailable, snapshot.ConfiguredPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("restore test root: %v", err)
		}
	})
	var originalStart time.Time
	if err := db.NewRaw(`SELECT mutation_started_at FROM source_cleanup_item WHERE id=?`, uncertain).Scan(f.ctx, &originalStart); err != nil {
		t.Fatal(err)
	}
	removal := f.nativeSourceRemoval(t, uncertain)
	outcome, err := f.repository.ResolvePublicationSourceCleanupRetryItem(f.ctx, f.newGuard, uncertain, removal)
	if outcome != PublicationSourceCleanupRetryResolutionBlocked || !errors.Is(err, sourcefs.ErrSourcePathUnavailable) {
		t.Fatalf("unavailable root resolved as terminal absence: %s,%v", outcome, err)
	}
	guard := replaceReturnedRetryForTest(t, f, f.newGuard)
	var frontier SourceCleanupRecoveryItem
	if err := db.NewSelect().Model(&frontier).Where("original_operation_id=? AND item_id=?", f.originalID, uncertain).Scan(f.ctx); err != nil {
		t.Fatal(err)
	}
	if frontier.Kind != "uncertain" || frontier.StartedAt == nil || !frontier.StartedAt.Equal(originalStart) || frontier.CompletedAt != nil {
		t.Fatalf("unavailable path changed retained original uncertainty: %+v", frontier)
	}
	if err := os.Rename(unavailable, snapshot.ConfiguredPath); err != nil {
		t.Fatal(err)
	}
	assertExplicitRetryCompleted(t, f, guard, uncertain, removal)
}

func retryMatchingFileResolvesOriginalUncertainty(t *testing.T, db *bun.DB, scope string) {
	f := newRetryResolutionFixtureWithDatabase(t, db, scope)
	for _, id := range f.itemIDs[1:] {
		path := f.restoreRetrySource(t, id)
		assertExplicitRetryCompleted(t, f, f.newGuard, id, f.nativeSourceRemoval(t, id))
		if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("matching source was not removed: %v", err)
		}
	}
	assertExplicitRetryCompleted(t, f, f.newGuard, f.itemIDs[0], nil)
	if settled, err := f.repository.SettlePublicationSourceCleanupExplicitRetry(f.ctx, f.newGuard); err != nil || !settled {
		t.Fatalf("initial retry could not settle native removal of originally uncertain source: %t,%v", settled, err)
	}
}

func retryCanceledNoMutation(t *testing.T, db *bun.DB, scope string) {
	f := newRetryResolutionFixtureWithDatabase(t, db, scope)
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	id := f.itemIDs[2]
	outcome, err := f.repository.ResolvePublicationSourceCleanupRetryItem(ctx, f.newGuard, id,
		func(ctx context.Context, _ PublicationSourceCleanupRemovalRequest) (PublicationSourceCleanupNativeOutcome, error) {
			cancel()
			return PublicationSourceCleanupNativeNotRemoved, ctx.Err()
		})
	if outcome != PublicationSourceCleanupRetryResolutionBlocked || !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-delete cancellation=%s,%v", outcome, err)
	}
	guard := replaceReturnedRetryForTest(t, f, f.newGuard)
	assertIncomingRetryFrontierKinds(t, f, guard.OperationID, map[uuid.UUID]string{id: "never_started"})
}

func retryCanceledBeforeCallback(t *testing.T, db *bun.DB, scope string) {
	f := newRetryResolutionFixtureWithDatabase(t, db, scope)
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	assertRetrySkippedCallback(t, f, ctx, &retryAfterStartHook{afterStart: cancel}, context.Canceled)
}

func retryRevalidationDeniesCallback(t *testing.T, db *bun.DB, scope string) {
	f := newRetryResolutionFixtureWithDatabase(t, db, scope)
	hook := &retryAfterStartHook{afterStart: func() {
		if _, err := db.ExecContext(f.ctx, `UPDATE app_setting SET setting_value='false' WHERE setting_name='publication_remove_sources'`); err != nil {
			t.Fatal(err)
		}
	}}
	assertRetrySkippedCallback(t, f, f.ctx, hook, nil)
}

func retryRevalidationErrorsBeforeCallback(t *testing.T, db *bun.DB, scope string) {
	f := newRetryResolutionFixtureWithDatabase(t, db, scope)
	assertRetrySkippedCallback(t, f, f.ctx, &retryAfterStartHook{failReacquire: true}, context.Canceled)
}

type retryAfterStartHook struct {
	afterStart    func()
	started       bool
	failReacquire bool
}

func (hook *retryAfterStartHook) BeforeQuery(ctx context.Context, event *bun.QueryEvent) context.Context {
	if hook.started && hook.failReacquire && strings.HasPrefix(event.Query, "SELECT") {
		hook.failReacquire = false
		failed, cancel := context.WithCancel(ctx)
		cancel()
		return failed
	}
	return ctx
}

func (hook *retryAfterStartHook) AfterQuery(_ context.Context, event *bun.QueryEvent) {
	if !hook.started && event.Query == "COMMIT" && event.Err == nil {
		hook.started = true
		if hook.afterStart != nil {
			hook.afterStart()
		}
	}
}

func assertRetrySkippedCallback(t *testing.T, f retryResolutionFixture, ctx context.Context, hook *retryAfterStartHook, wantErr error) {
	t.Helper()
	id := f.itemIDs[2]
	repo := NewSetupManagerRepository(f.fixture.db.WithQueryHook(hook))
	outcome, err := repo.ResolvePublicationSourceCleanupRetryItem(ctx, f.newGuard, id,
		func(context.Context, PublicationSourceCleanupRemovalRequest) (PublicationSourceCleanupNativeOutcome, error) {
			t.Fatal("callback ran after committed start despite failed revalidation")
			return PublicationSourceCleanupNativeUnresolved, nil
		})
	if !hook.started || outcome != PublicationSourceCleanupRetryResolutionBlocked || !errors.Is(err, wantErr) ||
		errors.Is(err, ErrPublicationSourceCleanupRetryNoMutationUnrecorded) {
		t.Fatalf("skipped native removal: committed=%t outcome=%s err=%v (want %v)", hook.started, outcome, err, wantErr)
	}
	returnBlockedRetryForTest(t, f, f.newGuard)
	if _, err := f.fixture.db.ExecContext(f.ctx, `UPDATE app_setting SET setting_value='true' WHERE setting_name='publication_remove_sources'`); err != nil {
		t.Fatal(err)
	}
	guard := replaceFailedRetryForTest(t, f, f.newGuard)
	assertIncomingRetryFrontierKinds(t, f, guard.OperationID, map[uuid.UUID]string{id: "never_started"})
}

func retryNoMutationJournalCommitFailure(t *testing.T, db *bun.DB, scope string, transient bool) {
	f := newRetryResolutionFixtureWithDatabase(t, db, scope)
	mode := "always"
	if transient {
		mode = "once"
	}
	if _, err := db.NewRaw(`
		CREATE SEQUENCE reject_retry_no_mutation_attempt;
		CREATE FUNCTION reject_retry_no_mutation_commit() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF NEW.no_mutation_at IS NOT NULL
			   AND (TG_ARGV[0] = 'always' OR nextval('reject_retry_no_mutation_attempt') = 1) THEN
				RAISE EXCEPTION 'injected no-mutation commit failure';
			END IF;
			RETURN NEW;
		END $$;
		CREATE CONSTRAINT TRIGGER reject_retry_no_mutation_commit AFTER UPDATE ON source_cleanup_explicit_retry_resolution
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION reject_retry_no_mutation_commit(?)`, mode).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.ExecContext(f.ctx, `DROP FUNCTION reject_retry_no_mutation_commit() CASCADE; DROP SEQUENCE reject_retry_no_mutation_attempt`); err != nil {
			t.Errorf("drop no-mutation commit test trigger: %v", err)
		}
	})
	id := f.itemIDs[2]
	outcome, err := f.repository.ResolvePublicationSourceCleanupRetryItem(f.ctx, f.newGuard, id, f.nativeSourceRemoval(t, id))
	wantUnrecorded := !transient
	if outcome != PublicationSourceCleanupRetryResolutionBlocked || errors.Is(err, ErrPublicationSourceCleanupRetryNoMutationUnrecorded) != wantUnrecorded ||
		!errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("no-op with transient=%t commit failure: %s,%v", transient, outcome, err)
	}
	if transient {
		guard := replaceReturnedRetryForTest(t, f, f.newGuard)
		assertIncomingRetryFrontierKinds(t, f, guard.OperationID, map[uuid.UUID]string{id: "never_started"})
		return
	}
	result, err := f.repository.ReplacePublicationSourceCleanupExplicitRetry(f.ctx, f.originalID, f.newGuard.OperationID, new(publicationSourceCleanupTestInserter))
	if err != nil || result.OperationID != uuid.Nil || len(result.Blockers) == 0 {
		t.Fatalf("replace owner without durable return=%+v,%v", result, err)
	}
}

func retryNoMutationJournalAmbiguousCommit(t *testing.T, db *bun.DB, scope string) {
	f := newRetryResolutionFixtureWithDatabase(t, db, scope)
	id, guard := f.itemIDs[2], f.newGuard
	var proof publicationSourceCleanupRetryNoMutationProof
	proof.guard, proof.itemID = guard, id
	// Simulate the synchronous owner having durably started but not yet
	// recorded the fact that its callback never ran.
	if err := db.NewRaw(`INSERT INTO source_cleanup_explicit_retry_resolution
		(retry_id,item_id,recovery_operation_id,application_attempt,river_job_id,claim_uuid,started_at)
		SELECT id,?,recovery_operation_id,consumed_application_attempt,consumed_river_job_id,consumed_claim_uuid,clock_timestamp()
		FROM source_cleanup_explicit_retry WHERE recovery_operation_id=? RETURNING retry_id,started_at`, id, guard.OperationID).
		Scan(f.ctx, &proof.retryID, &proof.startedAt); err != nil {
		t.Fatal(err)
	}
	writes := 0
	err := recordPublicationSourceCleanupRetryNoMutation(f.ctx, func(ctx context.Context) error {
		writes++
		if err := proof.mark(ctx, db); err != nil {
			return err
		}
		return errors.New("injected client error after committed marker")
	}, func(ctx context.Context) (bool, error) { return proof.recorded(ctx, db) })
	if err != nil || writes != 1 {
		t.Fatalf("committed evidence should be confirmed without another write: err=%v writes=%d", err, writes)
	}
	replacement := replaceReturnedRetryForTest(t, f, guard)
	assertIncomingRetryFrontierKinds(t, f, replacement.OperationID, map[uuid.UUID]string{id: "never_started"})
}

func retryFailedAuthorizedAbsence(t *testing.T, db *bun.DB, scope string) {
	f := newRetryResolutionFixtureWithDatabase(t, db, scope)
	id := f.itemIDs[1]
	var originalStart time.Time
	if err := db.NewRaw(`SELECT mutation_started_at FROM source_cleanup_item WHERE id=?`, id).Scan(f.ctx, &originalStart); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(f.ctx, `
		CREATE FUNCTION reject_retry_absence_commit() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF NEW.resolution_kind = 'absent_after_explicit_retry' THEN RAISE EXCEPTION 'injected authorized absence failure'; END IF;
			RETURN NEW;
		END $$;
		CREATE CONSTRAINT TRIGGER reject_retry_absence_commit AFTER UPDATE ON source_cleanup_explicit_retry_resolution
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION reject_retry_absence_commit()`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.ExecContext(f.ctx, `DROP FUNCTION reject_retry_absence_commit() CASCADE`); err != nil {
			t.Errorf("drop authorized absence test trigger: %v", err)
		}
	})
	outcome, err := f.repository.ResolvePublicationSourceCleanupRetryItem(f.ctx, f.newGuard, id, f.nativeSourceRemoval(t, id))
	if outcome != PublicationSourceCleanupRetryResolutionBlocked || err == nil || !strings.Contains(err.Error(), "injected authorized absence failure") ||
		errors.Is(err, ErrPublicationSourceCleanupRetryNoMutationUnrecorded) {
		t.Fatalf("failed positive absence should retain only no-mutation evidence: %s,%v", outcome, err)
	}
	guard := replaceReturnedRetryForTest(t, f, f.newGuard)
	assertIncomingRetryFrontierKinds(t, f, guard.OperationID, map[uuid.UUID]string{id: "uncertain"})
	var inheritedStart time.Time
	if err := db.NewRaw(`SELECT started_at FROM source_cleanup_recovery_item WHERE original_operation_id=? AND item_id=?`, f.originalID, id).
		Scan(f.ctx, &inheritedStart); err != nil || !inheritedStart.Equal(originalStart) {
		t.Fatalf("failed authorized absence changed prior uncertainty time: %v,%v", inheritedStart, err)
	}
}

func (f retryResolutionFixture) retrySource(t *testing.T, id uuid.UUID) publicationSourceCleanupSnapshot {
	t.Helper()
	var item SourceCleanupItem
	if err := f.fixture.db.NewSelect().Model(&item).Where("id=?", id).Scan(f.ctx); err != nil {
		t.Fatal(err)
	}
	var source publicationSourceCleanupSnapshot
	if err := decodeStrictJSON(item.SourceSnapshot, &source); err != nil {
		t.Fatal(err)
	}
	return source
}

func (f retryResolutionFixture) restoreRetrySource(t *testing.T, id uuid.UUID) string {
	t.Helper()
	source := f.retrySource(t, id)
	path := filepath.Join(source.ConfiguredPath, source.RelativePath)
	mtime, err := time.Parse(time.RFC3339Nano, source.Mtime)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, source.SizeBytes), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	return path
}

func (f retryResolutionFixture) nativeSourceRemoval(t *testing.T, id uuid.UUID) func(context.Context, PublicationSourceCleanupRemovalRequest) (PublicationSourceCleanupNativeOutcome, error) {
	t.Helper()
	source := f.retrySource(t, id)
	return func(ctx context.Context, request PublicationSourceCleanupRemovalRequest) (PublicationSourceCleanupNativeOutcome, error) {
		t.Helper()
		if request.ConfiguredRootPath != source.ConfiguredPath || request.RelativePath != source.RelativePath {
			t.Fatalf("native callback did not receive frozen source: %+v", request)
		}
		result, err := (sourcefs.SourceRemover{}).RemoveWithOutcome(ctx, request.ConfiguredRootPath, request.RelativePath, request.SizeBytes, request.MTime)
		switch result {
		case sourcefs.SourceRemovalRemoved:
			return PublicationSourceCleanupNativeRemoved, err
		case sourcefs.SourceRemovalMissingLeaf:
			return PublicationSourceCleanupNativeMissingLeaf, err
		case sourcefs.SourceRemovalNotRemoved:
			return PublicationSourceCleanupNativeNotRemoved, err
		default:
			return PublicationSourceCleanupNativeUnresolved, err
		}
	}
}

func assertExplicitRetryCompleted(t *testing.T, f retryResolutionFixture, guard PublicationSourceCleanupDeliveryGuard, id uuid.UUID, removal func(context.Context, PublicationSourceCleanupRemovalRequest) (PublicationSourceCleanupNativeOutcome, error)) {
	t.Helper()
	if outcome, err := f.repository.ResolvePublicationSourceCleanupRetryItem(f.ctx, guard, id, removal); err != nil || outcome != PublicationSourceCleanupRetryResolutionCompleted {
		t.Fatalf("resolve item %s=%s,%v", id, outcome, err)
	}
}

func replaceReturnedRetryForTest(t *testing.T, f retryResolutionFixture, guard PublicationSourceCleanupDeliveryGuard) PublicationSourceCleanupDeliveryGuard {
	t.Helper()
	returnBlockedRetryForTest(t, f, guard)
	return replaceFailedRetryForTest(t, f, guard)
}

func returnBlockedRetryForTest(t *testing.T, f retryResolutionFixture, guard PublicationSourceCleanupDeliveryGuard) {
	t.Helper()
	if failed, err := f.repository.FailPublicationSourceCleanupExplicitRetryDelivery(f.ctx, guard, "explicit retry could not remove source"); err != nil || !failed {
		t.Fatalf("return blocked retry=%t,%v", failed, err)
	}
}

func replaceFailedRetryForTest(t *testing.T, f retryResolutionFixture, guard PublicationSourceCleanupDeliveryGuard) PublicationSourceCleanupDeliveryGuard {
	t.Helper()
	result, err := f.repository.ReplacePublicationSourceCleanupExplicitRetry(f.ctx, f.originalID, guard.OperationID, new(publicationSourceCleanupTestInserter))
	if err != nil || result.OperationID == uuid.Nil || len(result.Blockers) != 0 {
		t.Fatalf("replace returned retry=%+v,%v", result, err)
	}
	next, _ := claimReplacementRetryForTest(t, f, result)
	return next
}

func assertRetryNoMutationRollbackBlocked(t *testing.T, f retryResolutionFixture) {
	t.Helper()
	// Scope the normal rollback command to this migration, as it would be on
	// a database upgraded from the preceding release.
	if _, err := f.fixture.db.ExecContext(f.ctx, `UPDATE bun_migrations SET group_id=(SELECT max(group_id)+1 FROM bun_migrations) WHERE name='20261213000600'`); err != nil {
		t.Fatal(err)
	}
	before := replacementRollbackSnapshot(t, f)
	if _, err := migrations.RollbackLastGroup(f.ctx, f.fixture.db); err == nil || !strings.Contains(err.Error(), "cannot discard live source cleanup retry no-mutation evidence") {
		t.Fatalf("rollback with live terminal no-op did not refuse: %v", err)
	}
	after := replacementRollbackSnapshot(t, f)
	for key, value := range before {
		if after[key] != value {
			t.Errorf("rejected migration rollback changed %s", key)
		}
	}
}

func assertRetryNoMutationRollbackPreservesTransferredProof(t *testing.T, f retryResolutionFixture) {
	t.Helper()
	var before, after string
	const query = `SELECT proof::text FROM source_cleanup_recovery_state WHERE original_operation_id=?`
	if err := f.fixture.db.NewRaw(query, f.originalID).Scan(f.ctx, &before); err != nil {
		t.Fatal(err)
	}
	group, err := migrations.RollbackLastGroup(f.ctx, f.fixture.db)
	if err != nil || len(group.Migrations) != 1 || group.Migrations[0].Name != "20261213000600" {
		t.Fatalf("rollback after folding live no-op evidence=%+v,%v", group, err)
	}
	if err := f.fixture.db.NewRaw(query, f.originalID).Scan(f.ctx, &after); err != nil || before != after {
		t.Fatalf("rollback changed retained frontier proof: %v", err)
	}
	if err := migrations.Apply(f.ctx, f.fixture.db); err != nil {
		t.Fatalf("reapply no-mutation migration: %v", err)
	}
}
