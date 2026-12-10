//go:build integration

package persistence

import (
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/uptrace/bun"
)

func TestScanPipelineCurrentArtworkUsesExactLatestGrant(t *testing.T) {
	t.Parallel()
	f := newCurrentArtworkIssueFixture(t)
	ctx := t.Context()
	inventory := NewSourceInventoryRepository(f.db)
	old, oldMatching := seedScanPipelineErrorLineage(t, f.db)
	latest, latestMatching := seedScanPipelineErrorLineage(t, f.db)
	release, edition := f.release()
	f.exec(`INSERT INTO scan_pipeline_publication(parent_operation_id,operation_id) VALUES(?,?)`,
		oldMatching, f.failure(release, edition, f.now.Add(-time.Hour), false))
	wantDetail := []ScanPipelineArtworkFailure{{Reason: ScanPipelineAutomaticAlbumCoverUnavailable, ReleaseID: release}}
	freeze := func(ref PipelineScanRunRef, expected int) ScanPipelineStatus {
		t.Helper()
		status, err := inventory.ReadScanPipelineStatus(ctx, ref.ScanID, ref.Attempt)
		if err != nil || status.FinishedAt == nil || status.Publication.TerminalErrors != expected {
			t.Fatalf("freeze historical scan: %+v; err=%v; want %d errors", status, err, expected)
		}
		return status
	}
	assertCurrent := func(ref PipelineScanRunRef, publication *int, wantArtwork []ScanPipelineArtworkFailure) {
		t.Helper()
		// A repeated reference must not multiply the corresponding issue count.
		rows, err := inventory.ReadScanPipelineCurrentErrors(ctx, []PipelineScanRunRef{old, latest, latest})
		if err != nil || len(rows) != 2 {
			t.Fatalf("read live errors = %+v, err=%v; want two scoped rows", rows, err)
		}
		for _, row := range rows {
			if row.ScanID == ref.ScanID {
				if !reflect.DeepEqual(row.Publication, publication) || !reflect.DeepEqual(row.ArtworkFailures, wantArtwork) {
					t.Fatalf("live errors for %s = %+v; want count %v and artwork %+v",
						ref.ScanID, row, publication, wantArtwork)
				}
				return
			}
		}
		t.Fatalf("no live row for %s", ref.ScanID)
	}
	one, zero := 1, 0
	frozen := freeze(old, 1)
	assertCurrent(old, &one, wantDetail)
	newApply := f.failure(release, edition, f.now, false)
	f.exec(`INSERT INTO scan_pipeline_publication(parent_operation_id,operation_id) VALUES(?,?)`, latestMatching, newApply)
	freeze(latest, 1)
	assertCurrent(old, &zero, nil)
	assertCurrent(latest, &one, wantDetail)
	f.exec(`INSERT INTO cover_art_archive_release(release_mbid,front_status,front_checked_at,front_absence_verified)
		VALUES (?,'absent',clock_timestamp(),true)`, edition)
	assertCurrent(latest, &zero, nil)
	f.exec(`DELETE FROM scan_pipeline_album WHERE apply_operation_id=?`, newApply)
	assertCurrent(latest, nil, nil)
	status, err := inventory.ReadScanPipelineStatusReadOnly(ctx, old.ScanID, old.Attempt)
	if err != nil || !equalScanPipelineHistory(frozen, status) || !reflect.DeepEqual(status.ArtworkFailures, wantDetail) {
		t.Fatalf("historical artwork changed: before=%+v after=%+v err=%v", frozen, status, err)
	}
}

func TestScanPipelineCurrentArtworkDeduplicatesBeforeDetailLimit(t *testing.T) {
	t.Parallel()
	f := newCurrentArtworkIssueFixture(t)
	inventory := NewSourceInventoryRepository(f.db)
	scan, matching := seedScanPipelineErrorLineage(t, f.db)
	link := func(apply uuid.UUID) {
		t.Helper()
		f.exec(`INSERT INTO scan_pipeline_publication(parent_operation_id,operation_id) VALUES(?,?)`, matching, apply)
	}
	for range maxScanPipelineArtworkFailures {
		release, edition := f.release()
		link(f.failure(release, edition, f.now, false))
		link(f.failure(release, edition, f.now.Add(-time.Hour), false))
	}
	// A completed lyrics receipt is retained for history even though it has no
	// proof of an unresolved live issue; it must not inflate the cover count.
	nonCover, lyricsRelease := uuid.New(), uuid.New()
	f.exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
		VALUES (?,'matching_apply_v1','succeeded','applied','{}',clock_timestamp())`, nonCover)
	f.exec(`INSERT INTO scan_pipeline_album(apply_operation_id,job_id,completed_at,failed,lyrics_failure_release_id)
		VALUES (?,0,clock_timestamp(),true,?)`, nonCover, lyricsRelease)
	link(nonCover)
	check := func(wantCount int, wantTruncated bool) {
		t.Helper()
		rows, err := inventory.ReadScanPipelineCurrentErrors(t.Context(), []PipelineScanRunRef{scan})
		if err != nil || len(rows) != 1 {
			t.Fatalf("read live errors = %+v, err=%v; want one row", rows, err)
		}
		row := rows[0]
		if row.Publication == nil || *row.Publication != wantCount ||
			len(row.ArtworkFailures) != maxScanPipelineArtworkFailures || row.ArtworkFailuresTruncated != wantTruncated {
			t.Fatalf("publication = %+v, want %d current errors and truncation=%t", row, wantCount, wantTruncated)
		}
	}
	check(maxScanPipelineArtworkFailures, false)
	release, edition := f.release()
	link(f.failure(release, edition, f.now, false))
	check(maxScanPipelineArtworkFailures+1, true)
	historical, err := inventory.ReadScanPipelineStatus(t.Context(), scan.ScanID, scan.Attempt)
	wantLyrics := []ScanPipelineLyricsFailure{{Reason: ScanPipelineAutomaticAlbumLyricsUnavailable, ReleaseID: lyricsRelease}}
	if err != nil || !reflect.DeepEqual(historical.LyricsFailures, wantLyrics) {
		t.Fatalf("historical lyrics failure = %+v, err=%v; want %+v", historical.LyricsFailures, err, wantLyrics)
	}
	f.exec(`DELETE FROM scan_pipeline_album WHERE lyrics_failure_release_id IS NULL`)
	rows, err := inventory.ReadScanPipelineCurrentErrors(t.Context(), []PipelineScanRunRef{scan})
	if err != nil || len(rows) != 1 || rows[0].Publication != nil || len(rows[0].ArtworkFailures) != 0 {
		t.Fatalf("remaining historical-only errors = %+v, err=%v; want unknown live count", rows, err)
	}
}

func TestScanPipelineCurrentErrorsFollowAcceptedSameIDPublicationRetry(t *testing.T) {
	t.Parallel()
	repo, ctx, epoch, position := reconciliationDeliveryFixture(t)
	client, err := river.NewClient(riverdatabasesql.New(repo.db.DB), &river.Config{})
	if err != nil {
		t.Fatal(err)
	}
	inventory := NewSourceInventoryRepository(repo.db)
	scan, matching := seedScanPipelineErrorLineage(t, repo.db)
	reconciliationDeliveryRequest(t, repo, ctx, epoch, position, []string{"scope"})
	inserter := new(reconciliationDeliveryInserter)
	if changed, err := repo.DispatchPublicationReconciliationPosition(ctx, epoch, position, inserter); err != nil || !changed {
		t.Fatalf("dispatch changed=%v err=%v", changed, err)
	}
	id, job := inserter.args[0].OperationID, inserter.ids[0]
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := repo.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO scan_pipeline_publication(parent_operation_id,operation_id) VALUES(?,?)`, matching, id)
	exhaust := func() {
		t.Helper()
		exec(`UPDATE river_job SET state='discarded',finalized_at=now() WHERE id=?`, job)
		if changed, err := repo.RecoverTerminalPublicationReconciliationJob(ctx, job, inserter); err != nil || !changed {
			t.Fatalf("terminal changed=%v err=%v", changed, err)
		}
	}
	assertCurrent := func(want int) {
		t.Helper()
		rows, err := inventory.ReadScanPipelineCurrentErrors(ctx, []PipelineScanRunRef{scan})
		if err != nil || len(rows) != 1 || rows[0].Publication == nil || *rows[0].Publication != want {
			t.Fatalf("current publication errors = %+v, err=%v; want %d", rows, err, want)
		}
	}
	retry := func() {
		t.Helper()
		op, err := repo.RetryPublicationReconciliationOperation(ctx, id, client)
		if err != nil || op == nil || op.ID != id || op.State != "queued" {
			t.Fatalf("retry op=%+v err=%v", op, err)
		}
	}
	exhaust()
	frozen, err := inventory.ReadScanPipelineStatus(ctx, scan.ScanID, scan.Attempt)
	if err != nil || frozen.FinishedAt == nil || frozen.Publication.TerminalErrors != 1 {
		t.Fatalf("initial historical status = %+v; err=%v", frozen, err)
	}
	assertCurrent(1)
	exec(`INSERT INTO scan_pipeline_operation_end(operation_id,stage,settled_at)
		SELECT id,stage,finished_at FROM operation WHERE id=? ON CONFLICT DO NOTHING`, id)
	retry()
	assertCurrent(0)
	exhaust()
	assertCurrent(1)
	retry()
	exec(`UPDATE operation SET state='succeeded',stage='finished',finished_at=clock_timestamp() WHERE id=?`, id)
	assertCurrent(0)
	exec(`UPDATE publication_reconciliation_request SET reconciled_generation=requested_generation
		WHERE output_epoch=? AND position_id=?`, epoch, position)
	exec(`UPDATE operation SET state='failed',stage='waiting',safe_error='waiting for source decisions',
		finished_at=clock_timestamp() WHERE id=?`, id)
	assertCurrent(1)
	exec(`UPDATE operation SET safe_error=? WHERE id=?`, PublicationReconciliationBusyAttemptReason, id)
	assertCurrent(0)
	after, err := inventory.ReadScanPipelineStatusReadOnly(ctx, scan.ScanID, scan.Attempt)
	if err != nil || !equalScanPipelineHistory(frozen, after) {
		t.Fatalf("retry changed history: before=%+v after=%+v err=%v", frozen, after, err)
	}
}

func equalScanPipelineHistory(before, after ScanPipelineStatus) bool {
	// PostgreSQL and the frozen JSON can decode the same instant with
	// different time.Location values. Compare instants and all other fields.
	normalize := func(status ScanPipelineStatus) ScanPipelineStatus {
		status.StartedAt = status.StartedAt.UTC()
		if status.ScanFinishedAt != nil {
			at := status.ScanFinishedAt.UTC()
			status.ScanFinishedAt = &at
		}
		if status.FinishedAt != nil {
			at := status.FinishedAt.UTC()
			status.FinishedAt = &at
		}
		return status
	}
	return reflect.DeepEqual(normalize(before), normalize(after))
}

func seedScanPipelineErrorLineage(t *testing.T, db *bun.DB) (PipelineScanRunRef, uuid.UUID) {
	t.Helper()
	scan, group, matching := uuid.New(), uuid.New(), uuid.New()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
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
	return PipelineScanRunRef{ScanID: scan, Attempt: 1}, matching
}
