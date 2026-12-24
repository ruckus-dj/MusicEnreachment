//go:build integration

package persistence

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
)

func TestScanPipelineCompletionRequiresAutomaticSettlement(t *testing.T) {
	t.Parallel()
	f := newPublicationWorkloadFixture(t)
	ctx := t.Context()
	inventory := NewSourceInventoryRepository(f.db)
	publications := NewSetupManagerRepository(f.db)
	committed := preparePublicationResultFixtureFromExecution(t, publicationExecutionFixture{db: f.db, guard: f.guard}, "")
	f.exec(`INSERT INTO scan_pipeline_publication VALUES (?,?)`, f.parent, committed.guard.OperationID)
	blocked := f.album(f.positions[1])
	manual := f.album(f.positions[2])
	// All planner deliveries have stopped. The persisted blocked outcome is
	// still an unresolved automatic obligation, despite zero pending jobs.
	f.exec(`UPDATE scan_pipeline_album SET completed_at=clock_timestamp() WHERE apply_operation_id IN (?,?)`, blocked.parent, manual.parent)
	f.exec(`INSERT INTO automatic_publication_outcome(apply_operation_id,output_epoch,release_id,position_id,state,reason)
		VALUES (?,?,?,?,'blocked','automatic_publication_unresolved'), (?,?,?,?,'blocked',?)`,
		blocked.parent, f.guard.Epoch, f.release, f.positions[1],
		manual.parent, f.guard.Epoch, f.release, f.positions[2], ScanPipelineAutomaticAlbumManualSourceRequired)
	f.exec(`UPDATE scan_pipeline_album SET manual_failure_reason=?,manual_failure_release_id=?,manual_failure_position_id=?
		WHERE apply_operation_id=?`, ScanPipelineAutomaticAlbumManualSourceRequired, f.release, f.positions[2], manual.parent)
	manualGroup, otherGroup := uuid.New(), uuid.New()
	f.exec(`INSERT INTO incoming_group(id,manual,revision) VALUES (?,true,'manual'), (?,true,'other')`, manualGroup, otherGroup)
	f.exec(`INSERT INTO incoming_group_member(group_id,variant_id) VALUES (?,?), (?,?)`,
		manualGroup, domain.MediaVariantID{1}, otherGroup, domain.MediaVariantID{2})
	f.exec(`INSERT INTO scan_pipeline_match_request VALUES (?,1,?,0,true), (?,2,?,0,true)`,
		f.scan, manualGroup, f.scan, otherGroup)
	f.exec(`INSERT INTO automatic_publication_outcome(apply_operation_id,output_epoch,release_id,position_id,state,reason)
		VALUES (?,?,?,?,'blocked',?)`,
		uuid.New(), f.guard.Epoch, f.release, f.positions[3], ScanPipelineAutomaticAlbumManualLyricsRequired)
	// Optional gallery work may run on this release past automatic settlement.
	f.job((LibraryEditionArtworkArgs{}).Kind(), LibraryReleaseCoversQueue, "running", map[string]any{
		"release_mbid": uuid.New(), "gallery_retry_release_id": f.release,
	})
	if ok, err := publications.CommitPublicationResult(ctx, committed.guard, publicationResultForFixture(committed)); err != nil || !ok {
		t.Fatalf("commit generation = %t, %v", ok, err)
	}
	outputAt := requirePublicationResultReceipt(t, f.db, committed.guard)

	check := func(status ScanPipelineStatus, state ScanPipelineCompletionState, frozen bool) {
		t.Helper()
		if status.ScanFinishedAt == nil || status.CompletionState != state || status.Frozen != frozen ||
			(status.FinishedAt != nil) != (state == ScanPipelineCompletionComplete) ||
			status.LastNewPublicationAt == nil || !status.LastNewPublicationAt.Equal(outputAt) {
			t.Fatalf("status = %+v; want state %q, frozen %t and output %v", status, state, frozen, outputAt)
		}
	}
	ledger := func() sql.NullString {
		t.Helper()
		var raw sql.NullString
		if err := f.db.NewRaw(`SELECT result::text FROM scan_pipeline_run WHERE scan_operation_id=? AND scan_attempt=1`,
			f.scan).Scan(ctx, &raw); err != nil {
			t.Fatal(err)
		}
		return raw
	}
	read := func() ScanPipelineAttemptSnapshot {
		t.Helper()
		snapshot, err := inventory.ReadScanPipelineAttemptSnapshot(ctx, f.scan, 1)
		if err != nil {
			t.Fatal(err)
		}
		return snapshot
	}

	active := read()
	check(active.Status, ScanPipelineCompletionBlocked, false)
	if got := active.Workload["publication"]; got != (ScanPipelineWorkload{Blocked: 1}) || active.Status.Publication.Pending != 0 {
		t.Fatalf("active publication workload = %+v, status = %+v", got, active.Status.Publication)
	}
	if got := active.CurrentErrors; got.MatchingManual == nil || *got.MatchingManual != 1 ||
		got.PublicationManual == nil || *got.PublicationManual != 1 {
		t.Fatalf("current manual dispositions = %+v, want one exact matching group and publication position", got)
	}
	status, err := inventory.ReadScanPipelineStatus(ctx, f.scan, 1)
	if err != nil {
		t.Fatal(err)
	}
	check(status, ScanPipelineCompletionBlocked, false)
	if ledger().Valid {
		t.Fatal("blocked attempt froze")
	}

	// A business error with a committed terminal receipt and a manual Inbox
	// disposition are outcomes, not active automatic work.
	f.exec(`UPDATE automatic_publication_outcome SET reason='automatic_publication_admission_failed',recorded_at=clock_timestamp()
		WHERE apply_operation_id=?`, blocked.parent)
	f.exec(`UPDATE scan_pipeline_album SET failed=true,completed_at=clock_timestamp() WHERE apply_operation_id=?`, blocked.parent)
	settled := read()
	check(settled.Status, ScanPipelineCompletionComplete, false)
	if settled.Status.Publication.TerminalErrors != 1 || settled.Status.Publication.ManualRequired != 1 ||
		settled.Workload["publication"].Blocked != 0 || !settled.Status.FinishedAt.After(outputAt) || ledger().Valid {
		t.Fatalf("settled read-only attempt = %+v", settled)
	}
	frozen, err := inventory.ReadScanPipelineStatus(ctx, f.scan, 1)
	if err != nil {
		t.Fatal(err)
	}
	check(frozen, ScanPipelineCompletionComplete, true)
	raw := ledger()
	if !raw.Valid {
		t.Fatal("settled attempt did not freeze")
	}
	f.exec(`UPDATE operation SET attempt=attempt+1 WHERE id=?`, committed.guard.OperationID)
	f.exec(`INSERT INTO publication_result_receipt
		(operation_id,application_attempt,position_id,output_epoch,generation,recorded_at)
		VALUES (?,?,?,?,?,?::timestamptz+interval '1 hour')`,
		committed.guard.OperationID, committed.guard.ApplicationAttempt+1, f.positions[0], f.guard.Epoch, uuid.New(), outputAt)
	// A later generation in the same group and a resolved publication issue
	// are not live obligations of this attempt, but its ledger is unchanged.
	f.exec(`INSERT INTO incoming_matching_generation(group_id,requested_generation) VALUES (?,1)`, manualGroup)
	f.exec(`UPDATE automatic_publication_outcome SET state='superseded',reason='' WHERE apply_operation_id=?`, manual.parent)
	later := read()
	if got := later.CurrentErrors; got.MatchingManual == nil || *got.MatchingManual != 0 ||
		got.PublicationManual == nil || *got.PublicationManual != 0 {
		t.Fatalf("current manual dispositions = %+v, want measured zero", got)
	}
	history := later.Status
	check(history, ScanPipelineCompletionComplete, true)
	// check compares the output instants above; the history helper normalizes
	// the older timestamp fields to account for JSON and PostgreSQL zone names.
	history.LastNewPublicationAt = frozen.LastNewPublicationAt
	if !equalScanPipelineHistory(frozen, history) || ledger() != raw {
		t.Fatalf("later retry changed frozen history: %+v; want %+v", history, frozen)
	}
}

func TestScanPipelineCompletionRejectsPartialScopeAndInvalidResult(t *testing.T) {
	t.Parallel()
	f := newPublicationWorkloadFixture(t)
	ctx := t.Context()
	inventory := NewSourceInventoryRepository(f.db)
	missing := uuid.New()
	f.exec(`INSERT INTO scan_pipeline_publication VALUES (?,?)`, f.parent, missing)
	checkUnproven := func(got ScanPipelineStatus) {
		t.Helper()
		if got.FinishedAt != nil || got.CompletionState != ScanPipelineCompletionUnproven || got.Frozen || got.LastNewPublicationAt != nil {
			t.Fatalf("unexpected proof of completion: %+v", got)
		}
	}
	partial, err := inventory.ReadScanPipelineAttemptSnapshot(ctx, f.scan, 1)
	if err != nil {
		t.Fatal(err)
	}
	if stage, ok := partial.Workload["publication"]; ok {
		t.Fatalf("unknown scope exposed a complete zero bucket: %+v", stage)
	}
	if partial.CurrentErrors.PublicationManual != nil {
		t.Fatalf("unknown publication scope exposed a measured manual count: %+v", partial.CurrentErrors)
	}
	checkUnproven(partial.Status)
	status, err := inventory.ReadScanPipelineStatus(ctx, f.scan, 1)
	if err != nil {
		t.Fatal(err)
	}
	checkUnproven(status)

	var original string
	if err := f.db.NewRaw(`UPDATE scan_pipeline_run
		SET result=jsonb_build_object('StartedAt',started_at,'ScanFinishedAt',scan_finished_at,'FinishedAt',scan_finished_at)
		WHERE scan_operation_id=? AND scan_attempt=1 RETURNING result::text`, f.scan).Scan(ctx, &original); err != nil {
		t.Fatal(err)
	}
	checkRejected := func() {
		t.Helper()
		if _, err := inventory.ReadScanPipelineAttemptSnapshot(ctx, f.scan, 1); !errors.Is(err, errInvalidScanPipelineResult) {
			t.Fatalf("snapshot with invalid result: %v", err)
		}
		if _, err := inventory.ReadScanPipelineStatus(ctx, f.scan, 1); !errors.Is(err, errInvalidScanPipelineResult) {
			t.Fatalf("writer with invalid result: %v", err)
		}
		var stored string
		if err := f.db.NewRaw(`SELECT result::text FROM scan_pipeline_run WHERE scan_operation_id=? AND scan_attempt=1`,
			f.scan).Scan(ctx, &stored); err != nil || stored != original {
			t.Fatalf("stored result = %s, %v; want %s", stored, err, original)
		}
	}
	checkRejected()
	// Even after the missing operation settles, the original proof is invalid.
	f.exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
		SELECT ?,kind,'succeeded','succeeded',input_snapshot,clock_timestamp() FROM operation WHERE id=?`,
		missing, f.guard.OperationID)
	checkRejected()
}

func TestScanPipelineCompletionPreservesFrozenFinishAndManualCounts(t *testing.T) {
	t.Parallel()
	f := newPublicationWorkloadFixture(t)
	ctx := t.Context()
	inventory := NewSourceInventoryRepository(f.db)
	frozen, err := inventory.ReadScanPipelineStatus(ctx, f.scan, 1)
	if err != nil || !frozen.Frozen || frozen.FinishedAt == nil {
		t.Fatalf("freeze complete attempt: %+v, %v", frozen, err)
	}
	f.exec(`UPDATE scan_pipeline_run SET result=jsonb_set(jsonb_set(result,
		'{Matching,ManualRequired}','1'),'{Publication,ManualRequired}','1')
		WHERE scan_operation_id=? AND scan_attempt=1`, f.scan)
	status, err := inventory.ReadScanPipelineStatusReadOnly(ctx, f.scan, 1)
	if err != nil || !status.Frozen || status.CompletionState != ScanPipelineCompletionComplete ||
		status.FinishedAt == nil || !status.FinishedAt.Equal(*frozen.FinishedAt) || status.LastNewPublicationAt != nil ||
		status.Matching.ManualRequired != 1 || status.Publication.ManualRequired != 1 {
		t.Fatalf("frozen history = %+v, %v; want finish %v and manual counts", status, err, frozen.FinishedAt)
	}
	snapshot, err := inventory.ReadScanPipelineAttemptSnapshot(ctx, f.scan, 1)
	if err != nil || snapshot.CurrentErrors.MatchingManual != nil || snapshot.CurrentErrors.PublicationManual != nil {
		t.Fatalf("historical-only manual counts must not appear as current counts: %+v, %v", snapshot.CurrentErrors, err)
	}
	// The live chain is complete, but cannot supply a missing frozen finish.
	f.exec(`UPDATE scan_pipeline_run SET result=result-'FinishedAt' WHERE scan_operation_id=? AND scan_attempt=1`, f.scan)
	if _, err := inventory.ReadScanPipelineStatusReadOnly(ctx, f.scan, 1); !errors.Is(err, errInvalidScanPipelineResult) {
		t.Fatalf("read without frozen finish: %v", err)
	}
}
