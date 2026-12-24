//go:build integration

package persistence

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

func TestScanPipelinePublicationWorkload(t *testing.T) {
	t.Parallel()
	db := openPublicationExecutionDB(t)
	for _, scenario := range []struct {
		name  string
		check func(*testing.T, publicationWorkloadFixture)
	}{
		{"WorkloadCountsExactPositions", checkWorkloadCountsExactPositions},
		{"WorkloadRequiresAClaimOrAnExactGrant", checkWorkloadRequiresAClaimOrAnExactGrant},
		{"WorkloadReconciliationUsesScanGeneration", checkWorkloadReconciliationUsesScanGeneration},
		{"RetryCountsPositionsAndFindsScopedChild", checkRetryCountsPositionsAndFindsScopedChild},
		{"RetryCountsOnlyAlbumOwners", checkRetryCountsOnlyAlbumOwners},
		{"RetryUsesSelectedOwnerBeforeFiltering", checkRetryUsesSelectedOwnerBeforeFiltering},
		{"RetryPreservesScheduleAndRequiresPriorDelivery", checkRetryPreservesScheduleAndRequiresPriorDelivery},
		{"RetryIgnoresUnscopedAndManualDeliveries", checkRetryIgnoresUnscopedAndManualDeliveries},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			execution := newPublicationExecutionFixtureWithDatabase(t, db, uuid.NewString())
			scenario.check(t, seedPublicationWorkload(t, execution))
		})
	}
}

func checkWorkloadCountsExactPositions(t *testing.T, f publicationWorkloadFixture) {
	pos := f.positions
	f.exec(`INSERT INTO scan_pipeline_publication VALUES (?,?)`, f.parent, f.guard.OperationID)
	f.claim()

	// Ten jobs cover five distinct positions. The cover and track are both
	// running for position 0; position 1 depends on that cover.
	cover := f.album(pos[0], pos[1])
	edition := uuid.New()
	coverJob := f.job("automatic_album_first_cover_v1", LibraryFirstCoversQueue, "running", map[string]any{
		"apply_operation_id": cover.parent, "delivery": cover.delivery, "position_id": pos[0],
		"release_id": f.release, "edition_id": edition,
	})
	f.exec(`INSERT INTO publication_automatic_album_cover_demand
		(apply_operation_id,album_delivery,position_id,edition_id,job_id) VALUES (?,?,?,?,?)`,
		cover.parent, cover.delivery, pos[0], edition, coverJob)

	ready := f.album(pos[2])
	readyJob := f.job("automatic_album_position_v1", PublicationAutoAlbumQueue, "available", map[string]any{
		"apply_operation_id": ready.parent, "delivery": ready.delivery, "position_id": pos[2],
	})
	f.exec(`INSERT INTO publication_automatic_album_position
		(apply_operation_id,album_delivery,position_id,position_job_id) VALUES(?,?,?,?)`,
		ready.parent, ready.delivery, pos[2], readyJob)

	delayed := f.album(pos[3])
	key := strings.Repeat("a", 64)
	// A lyrics job can outlive a dispatcher rotation. Verify its saved job
	// delivery rather than requiring its payload to name the current planner.
	lookupDelivery := uuid.New()
	lyricsJob := f.job("automatic_album_first_lyrics_v1", "provider-lrclib", "scheduled", map[string]any{
		"apply_operation_id": delayed.parent, "delivery": lookupDelivery, "position_id": pos[3], "lookup_key": key,
	})
	f.exec(`INSERT INTO publication_automatic_album_lyrics_demand
		(apply_operation_id,album_delivery,position_id,lookup_key,job_id,job_delivery) VALUES(?,?,?,?,?,?)`,
		delayed.parent, delayed.delivery, pos[3], key, lyricsJob, lookupDelivery)

	blocked := f.album(pos[4])
	galleryJob := f.job((LibraryEditionArtworkArgs{}).Kind(), LibraryReleaseCoversQueue, "running", map[string]any{
		"release_mbid": edition, "gallery_retry_release_id": f.release,
	})
	f.exec(`INSERT INTO publication_automatic_album_position
		(apply_operation_id,album_delivery,position_id,position_job_id) VALUES(?,?,?,?)`,
		blocked.parent, blocked.delivery, pos[4], galleryJob)

	terminal := uuid.New()
	terminalJob := f.job("publish_track_v1", "publication", "discarded", map[string]any{"operation_id": terminal})
	f.exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,river_job_id,finished_at,safe_error)
		VALUES (?,'publish_track_v1','failed','failed',
		jsonb_build_object('version',1,'position_id',?::text,'output_epoch',?::text,'intent_kind','audio'),?,now(),'failed')`,
		terminal, pos[3], f.guard.Epoch, terminalJob)
	f.exec(`INSERT INTO scan_pipeline_publication VALUES (?,?)`, f.parent, terminal)

	want := ScanPipelineWorkload{Active: 1, Ready: 1, WaitingDependency: 1, Delayed: 1, Blocked: 1, Failed: 1}
	f.check(1, want, false)
	f.check(2, ScanPipelineWorkload{}, false)

	// A stale epoch or wrong job arguments can't provide evidence for work
	// in the current output namespace.
	f.exec(`UPDATE publication_automatic_album SET output_epoch=? WHERE apply_operation_id=?`, uuid.New(), ready.parent)
	f.exec(`UPDATE river_job SET args=jsonb_set(args,'{lookup_key}',to_jsonb(?::text)) WHERE id=?`,
		strings.Repeat("b", 64), lyricsJob)
	want.Ready, want.Delayed, want.Blocked = 0, 0, 2
	f.check(1, want, false)

	f.exec(`UPDATE publication_automatic_album_position SET done=true WHERE apply_operation_id=?`, blocked.parent)
	f.exec(`INSERT INTO automatic_publication_outcome(apply_operation_id,output_epoch,release_id,position_id,state,reason)
		VALUES (?,?,?,?,'blocked',?)`, blocked.parent, f.guard.Epoch, f.release, pos[4], ScanPipelineAutomaticAlbumManualSourceRequired)
	want.Blocked--
	f.check(1, want, false)
}

func checkWorkloadRequiresAClaimOrAnExactGrant(t *testing.T, f publicationWorkloadFixture) {
	f.exec(`INSERT INTO scan_pipeline_publication VALUES (?,?)`, f.parent, f.guard.OperationID)
	f.exec(`UPDATE operation SET state='running' WHERE id=?`, f.guard.OperationID)
	f.check(1, ScanPipelineWorkload{Blocked: 1}, false)
	f.claim()
	f.check(1, ScanPipelineWorkload{Active: 1}, false)
	f.exec(`UPDATE river_job SET attempt=2 WHERE id=?`, f.guard.RiverJobID)
	f.check(1, ScanPipelineWorkload{Blocked: 1}, false)
	f.exec(`UPDATE river_job SET attempt=1,args=jsonb_build_object('operation_id',?::text) WHERE id=?`,
		uuid.New(), f.guard.RiverJobID)
	f.check(1, ScanPipelineWorkload{Blocked: 1}, false)
	f.exec(`UPDATE river_job SET args=jsonb_build_object('operation_id',?::text) WHERE id=?`,
		f.guard.OperationID, f.guard.RiverJobID)
	f.exec(`UPDATE publication_execution_claim SET epoch=? WHERE operation_id=?`, uuid.New(), f.guard.OperationID)
	f.check(1, ScanPipelineWorkload{Blocked: 1}, false)

	// A planner's verified grant covers exactly its frozen positions, not
	// the release, matching parent, or any running job with this kind.
	album := f.album(f.positions[1], f.positions[2])
	job := f.job("publication_auto_album_v1", PublicationAutoAlbumQueue, "running", map[string]any{
		"apply_operation_id": album.parent, "delivery": uuid.New(),
	})
	f.check(1, ScanPipelineWorkload{Blocked: 3}, false)
	f.exec(`UPDATE river_job SET args=jsonb_set(args,'{delivery}',to_jsonb(?::text)) WHERE id=?`, album.delivery, job)
	f.check(1, ScanPipelineWorkload{Active: 2, Blocked: 1}, false)
	f.exec(`DELETE FROM publication_automatic_album WHERE apply_operation_id=?`, album.parent)
	f.check(1, ScanPipelineWorkload{Blocked: 1}, true)
	f.exec(`UPDATE scan_pipeline_album SET completed_at=now() WHERE apply_operation_id=?`, album.parent)
	f.check(1, ScanPipelineWorkload{Blocked: 1}, false)
	f.exec(`INSERT INTO scan_pipeline_publication VALUES (?,?)`, f.parent, uuid.New())
	f.check(1, ScanPipelineWorkload{Blocked: 1}, true)
}

func checkWorkloadReconciliationUsesScanGeneration(t *testing.T, f publicationWorkloadFixture) {
	for _, position := range f.positions[:2] {
		f.exec(`INSERT INTO scan_pipeline_publication_request(parent_operation_id,output_epoch,position_id,generation)
			VALUES (?,?,?,2),(?,?,?,3)`, f.parent, f.guard.Epoch, position, f.parent, f.guard.Epoch, position)
		f.exec(`INSERT INTO publication_reconciliation_request
			(output_epoch,position_id,requested_generation,reconciled_generation) VALUES (?,?,3,1)`, f.guard.Epoch, position)
		f.exec(`INSERT INTO publication_reconciliation_dirty_scope(output_epoch,position_id,scope,generation)
			VALUES (?,?,'automatic_matching',3)`, f.guard.Epoch, position)
	}
	// The track attempt is not a descendant and cannot be called active for
	// this scan, even though its retained position ownership delays a request.
	f.claim()
	f.check(1, ScanPipelineWorkload{Ready: 1, WaitingDependency: 1}, false)

	f.exec(`UPDATE publication_reconciliation_request SET requested_generation=2 WHERE position_id=?`, f.positions[1])
	f.check(1, ScanPipelineWorkload{Blocked: 1, WaitingDependency: 1}, false)
	f.exec(`UPDATE scan_pipeline_publication_request SET settled_at=now(),manual=true WHERE position_id=?`, f.positions[0])
	f.check(1, ScanPipelineWorkload{Blocked: 1}, false)

	f.exec(`UPDATE publication_reconciliation_dirty_scope SET generation=2 WHERE position_id=?`, f.positions[1])
	f.check(1, ScanPipelineWorkload{Ready: 1, Blocked: 1}, false)
	f.exec(`UPDATE scan_pipeline_publication_request SET settled_at=now() WHERE parent_operation_id=? AND generation=3`, f.parent)
	f.check(1, ScanPipelineWorkload{Ready: 1}, false)
}

func checkRetryCountsPositionsAndFindsScopedChild(t *testing.T, f publicationWorkloadFixture) {
	pos := f.positions
	f.exec(`INSERT INTO scan_pipeline_publication VALUES (?,?)`, f.parent, f.guard.OperationID)
	f.claim()
	f.retryJob(f.guard.RiverJobID, f.asOf.Add(2*time.Hour), "filesystem_error")
	f.checkRetry(1, f.guard.RiverJobID, "publish_track_v1", f.asOf.Add(2*time.Hour), "filesystem_error")

	// The cover and track are separate deliveries for the same position.
	// Positions waiting for that cover do not have retries of their own.
	album := f.album(pos[:3]...)
	cover := f.coverJob(album, pos[0])
	nearest := f.asOf.Add(time.Hour)
	f.retryJob(cover, nearest, "http_status")
	f.checkRetry(1, cover, "automatic_album_first_cover_v1", nearest, "http_status")

	// Ten concrete deliveries (one track, one shared cover, eight children)
	// now cover five distinct positions. Unrelated retries outrank the child in
	// the bounded global list; they must not affect the per-scan answer.
	for i := range 8 {
		position := pos[1+i%4]
		child := f.positionJob(f.album(position), position)
		f.retryJob(child, f.asOf.Add(3*time.Hour), "invalid_input")
	}
	f.exec(`INSERT INTO river_job(kind,queue,state,args,attempt,attempted_at,scheduled_at)
		SELECT 'unrelated','maintenance','retryable','{}',1,now(),?
		FROM generate_series(1,?)`, f.asOf.Add(time.Minute), pipelineDetachedDeliveryLimit)
	rows, err := listPipelineDetachedDeliveries(t.Context(), f.db)
	if err != nil || len(rows) != pipelineDetachedDeliveryLimit {
		t.Fatalf("global detached deliveries: got %d, err=%v", len(rows), err)
	}
	for _, row := range rows {
		if row.JobID == cover {
			t.Fatal("fixture's scoped child was not excluded by the global cap")
		}
	}
	f.checkRetry(5, cover, "automatic_album_first_cover_v1", nearest, "http_status")
	otherAttempt, err := f.readRetries(2)
	if _, ok := otherAttempt["publication"]; err != nil || ok {
		t.Fatalf("publication retry leaked to another scan attempt: %+v, err=%v", otherAttempt, err)
	}
}

func checkRetryCountsOnlyAlbumOwners(t *testing.T, f publicationWorkloadFixture) {
	pos := f.positions
	album := f.album(pos[:4]...)
	cover := f.coverJob(album, pos[0])
	f.retryJob(cover, f.asOf.Add(2*time.Hour), "http_status")
	f.check(1, ScanPipelineWorkload{Delayed: 1, WaitingDependency: 3}, false)
	f.checkRetry(1, cover, "automatic_album_first_cover_v1", f.asOf.Add(2*time.Hour), "http_status")

	// The lyrics lookup owns its own position in the same album. The two
	// remaining positions still wait for the cover without increasing the count.
	key := strings.Repeat("a", 64)
	delivery := uuid.New()
	lyrics := f.job("automatic_album_first_lyrics_v1", "provider-lrclib", "scheduled", map[string]any{
		"apply_operation_id": album.parent, "delivery": delivery, "position_id": pos[1], "lookup_key": key,
	})
	f.exec(`INSERT INTO publication_automatic_album_lyrics_demand
		(apply_operation_id,album_delivery,position_id,lookup_key,job_id,job_delivery) VALUES (?,?,?,?,?,?)`,
		album.parent, album.delivery, pos[1], key, lyrics, delivery)
	nearest := f.asOf.Add(time.Hour)
	f.retryJob(lyrics, nearest, "network_error")
	f.check(1, ScanPipelineWorkload{Delayed: 2, WaitingDependency: 2}, false)
	f.checkRetry(2, lyrics, "automatic_album_first_lyrics_v1", nearest, "network_error")
}

func checkRetryUsesSelectedOwnerBeforeFiltering(t *testing.T, f publicationWorkloadFixture) {
	position := f.positions[0]
	album := f.album(position)
	child := f.positionJob(album, position)
	cover := f.coverJob(album, position)
	key := strings.Repeat("a", 64)
	delivery := uuid.New()
	lyrics := f.job("automatic_album_first_lyrics_v1", "provider-lrclib", "scheduled", map[string]any{
		"apply_operation_id": album.parent, "delivery": delivery, "position_id": position, "lookup_key": key,
	})
	f.exec(`INSERT INTO publication_automatic_album_lyrics_demand
		(apply_operation_id,album_delivery,position_id,lookup_key,job_id,job_delivery) VALUES (?,?,?,?,?,?)`,
		album.parent, album.delivery, position, key, lyrics, delivery)
	planner := f.job("publication_auto_album_v1", PublicationAutoAlbumQueue, "scheduled", map[string]any{
		"apply_operation_id": album.parent, "delivery": album.delivery,
	})
	f.retryJob(planner, f.asOf.Add(time.Minute), "http_status")
	f.retryJob(cover, f.asOf.Add(2*time.Minute), "http_status")
	f.retryJob(lyrics, f.asOf.Add(3*time.Minute), "http_status")

	f.check(1, ScanPipelineWorkload{Ready: 1}, false)
	f.checkRetry(0, 0, "", time.Time{}, "")
	f.exec(`UPDATE river_job SET args=args||'{"delivery":"stale"}'::jsonb WHERE id=?`, child)
	f.check(1, ScanPipelineWorkload{Blocked: 1}, false)
	f.checkRetry(0, 0, "", time.Time{}, "")
	f.exec(`DELETE FROM river_job WHERE id=?`, child)
	snapshot, err := NewSourceInventoryRepository(f.db).ReadScanPipelineAttemptSnapshot(t.Context(), f.scan, 1)
	if err != nil || snapshot.Workload["publication"].Blocked != 1 {
		t.Fatalf("scan snapshot lost the missing publication blocker: %+v, err=%v", snapshot.Workload, err)
	}
	if _, ok := snapshot.Retries["publication"]; ok {
		t.Fatal("snapshot used a lower-priority retry in place of the missing blocker")
	}
	f.exec(`DELETE FROM publication_automatic_album_position WHERE apply_operation_id=?`, album.parent)
	f.checkRetry(1, lyrics, "automatic_album_first_lyrics_v1", f.asOf.Add(3*time.Minute), "http_status")
	f.exec(`UPDATE river_job SET args=args||'{"lookup_key":"stale"}'::jsonb WHERE id=?`, lyrics)
	f.check(1, ScanPipelineWorkload{Blocked: 1}, false)
	f.checkRetry(0, 0, "", time.Time{}, "")
	f.exec(`UPDATE publication_automatic_album_lyrics_demand SET exhausted=true WHERE apply_operation_id=?`, album.parent)
	f.checkRetry(1, cover, "automatic_album_first_cover_v1", f.asOf.Add(2*time.Minute), "http_status")
	f.exec(`UPDATE river_job SET args=args||'{"fallback":true}'::jsonb WHERE id=?`, cover)
	f.checkRetry(0, 0, "", time.Time{}, "")
	f.exec(`UPDATE publication_automatic_album_cover_demand SET exhausted=true WHERE apply_operation_id=?`, album.parent)
	f.checkRetry(1, planner, "publication_auto_album_v1", f.asOf.Add(time.Minute), "http_status")
}

func checkRetryPreservesScheduleAndRequiresPriorDelivery(t *testing.T, f publicationWorkloadFixture) {
	f.exec(`INSERT INTO scan_pipeline_publication VALUES (?,?)`, f.parent, f.guard.OperationID)
	f.claim()
	job := f.guard.RiverJobID
	next := f.asOf.Add(time.Hour)
	f.retryJob(job, next, "http_status")
	f.checkRetry(1, job, "publish_track_v1", next, "http_status")
	f.exec(`INSERT INTO operation_delivery_diagnostic
		(operation_id,operation_attempt,river_job_id,river_attempt,river_attempted_at,business_failed,terminal_failure,facts)
		SELECT ?,?,id,attempt,attempted_at,false,false,'{"delivery_reason":"database_contention"}'::jsonb
		FROM river_job WHERE id=?`, f.guard.OperationID, f.guard.ApplicationAttempt, job)
	f.checkRetry(1, job, "publish_track_v1", next, "database_contention")

	// A diagnostic from a confirmed attempt does not create a retry by itself.
	f.exec(`UPDATE river_job SET state='scheduled' WHERE id=?`, job)
	f.check(1, ScanPipelineWorkload{Delayed: 1}, false)
	f.checkRetry(0, 0, "", time.Time{}, "")
	f.exec(`UPDATE river_job SET state='available' WHERE id=?`, job)
	f.checkRetry(0, 0, "", time.Time{}, "")

	// Snooze restores the counter but the stored attempt stamp still identifies
	// the prior delivery. Use the actual River schedule, never a diagnostic time.
	f.exec(`UPDATE river_job SET state='available',attempt=attempt-1,metadata=metadata||'{"snoozes":1}'::jsonb WHERE id=?`, job)
	f.checkRetry(1, job, "publish_track_v1", next, "database_contention")
	f.exec(`UPDATE operation_delivery_diagnostic SET river_attempted_at=river_attempted_at-interval '1 second' WHERE operation_id=?`,
		f.guard.OperationID)
	f.checkRetry(1, job, "publish_track_v1", next, "http_status")
	f.exec(`UPDATE river_job SET metadata=jsonb_set(metadata,'{output,delivery_reason}','"secret URL"') WHERE id=?`, job)
	f.checkRetry(1, job, "publish_track_v1", next, "reason_unknown")
	f.exec(`UPDATE river_job SET scheduled_at=? WHERE id=?`, f.asOf, job)
	f.check(1, ScanPipelineWorkload{Ready: 1}, false)
	f.checkRetry(0, 0, "", time.Time{}, "")
}

func checkRetryIgnoresUnscopedAndManualDeliveries(t *testing.T, f publicationWorkloadFixture) {
	pos := f.positions
	next := f.asOf.Add(time.Hour)

	stale := f.album(pos[0])
	f.retryJob(f.positionJob(stale, pos[0]), next, "http_status")
	f.exec(`UPDATE publication_automatic_album SET output_epoch=? WHERE apply_operation_id=?`, uuid.New(), stale.parent)

	optional := f.album(pos[1])
	optionalJob := f.job((LibraryEditionArtworkArgs{}).Kind(), LibraryReleaseCoversQueue, "available", map[string]any{
		"release_mbid": uuid.New(), "gallery_retry_release_id": f.release,
	})
	f.exec(`INSERT INTO publication_automatic_album_position
		(apply_operation_id,album_delivery,position_id,position_job_id) VALUES (?,?,?,?)`,
		optional.parent, optional.delivery, pos[1], optionalJob)
	f.retryJob(optionalJob, next, "http_status")

	unscoped := f.album(pos[2])
	f.retryJob(f.coverJob(unscoped, pos[3]), next, "http_status")

	// A user can retry a historically linked operation without re-enlisting
	// that operation as a live descendant of the scan.
	f.exec(`INSERT INTO scan_pipeline_publication VALUES (?,?)`, f.parent, f.guard.OperationID)
	f.claim()
	f.exec(`INSERT INTO scan_pipeline_operation_end(operation_id,stage,settled_at,manual) VALUES (?,'publication',?,true)`,
		f.guard.OperationID, f.asOf)
	f.retryJob(f.guard.RiverJobID, next, "filesystem_error")

	f.check(1, ScanPipelineWorkload{Blocked: 2}, false)
	f.checkRetry(0, 0, "", time.Time{}, "")
}

type publicationWorkloadFixture struct {
	t         *testing.T
	db        *bun.DB
	guard     PublicationDeliveryGuard
	asOf      time.Time
	scan      uuid.UUID
	parent    uuid.UUID
	release   uuid.UUID
	positions []uuid.UUID
}

func newPublicationWorkloadFixture(t *testing.T) publicationWorkloadFixture {
	t.Helper()
	return seedPublicationWorkload(t, newPublicationExecutionFixture(t))
}

func seedPublicationWorkload(t *testing.T, execution publicationExecutionFixture) publicationWorkloadFixture {
	t.Helper()
	f := publicationWorkloadFixture{t: t, db: execution.db, guard: execution.guard, asOf: time.Now().UTC().Truncate(time.Microsecond),
		scan: uuid.New(), parent: uuid.New(), positions: []uuid.UUID{execution.guard.ExpectedPositionID}}
	group, otherGroup := uuid.New(), uuid.New()
	f.exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
		VALUES (?,'scan_source','succeeded','finished','{}',now()),
			(?,'matching_evaluation_v1','succeeded','finished','{}',now())`, f.scan, f.parent)
	f.exec(`INSERT INTO scan_pipeline_run(scan_operation_id,scan_attempt,started_at,scan_finished_at)
		VALUES (?,1,now(),now()),(?,2,now(),now())`, f.scan, f.scan)
	f.exec(`INSERT INTO scan_pipeline_match_request VALUES (?,1,?,1,false),(?,2,?,1,false)`, f.scan, group, f.scan, otherGroup)
	f.exec(`INSERT INTO scan_pipeline_match_admission(group_id,generation,run_id,acknowledged_at)
		VALUES (?,1,?,now())`, group, f.parent)
	if err := f.db.NewRaw(`SELECT release_id FROM release_track WHERE id=?`, f.positions[0]).Scan(t.Context(), &f.release); err != nil {
		t.Fatal(err)
	}
	for i := 1; i < 5; i++ {
		id := uuid.New()
		f.positions = append(f.positions, id)
		f.exec(`WITH fixture_position AS (
			INSERT INTO release_track(id,release_id,track_id,medium,position)
			SELECT ?,release_id,track_id,medium,? FROM release_track WHERE id=? RETURNING release_id, medium
		), fixture_medium AS (
			INSERT INTO release_medium(release_id,medium)
			SELECT DISTINCT release_id, medium FROM fixture_position
			ON CONFLICT (release_id,medium) DO NOTHING
		) SELECT 1 FROM fixture_position`, id, i, f.positions[0])
	}
	return f
}

func (f publicationWorkloadFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.db.NewRaw(query, args...).Exec(f.t.Context()); err != nil {
		f.t.Fatal(err)
	}
}

func (f publicationWorkloadFixture) check(attempt int, want ScanPipelineWorkload, unknown bool) {
	f.t.Helper()
	got, gotUnknown, err := readScanPipelinePublicationWorkload(f.t.Context(), f.db, f.scan, attempt, f.asOf)
	if err != nil || got != want || gotUnknown != unknown {
		f.t.Fatalf("attempt %d workload = %+v, unknown=%v, err=%v; want %+v, unknown=%v", attempt, got, gotUnknown, err, want, unknown)
	}
}

func (f publicationWorkloadFixture) checkRetry(count int, job int64, kind string, at time.Time, reason string) {
	f.t.Helper()
	rows, err := f.readRetries(1)
	if err != nil {
		f.t.Fatal(err)
	}
	got, ok := rows["publication"]
	if count == 0 {
		if ok {
			f.t.Fatalf("unexpected publication retry: %+v", got)
		}
		return
	}
	if !ok || got.Positions == nil || *got.Positions != count || got.JobID != job || got.Kind != kind ||
		!got.ScheduledAt.Equal(at) || got.Reason != reason {
		f.t.Fatalf("publication retry = %+v; want %d positions and %s job %d scheduled at %v (%s)", got, count, kind, job, at, reason)
	}
	if kind == "publish_track_v1" {
		if got.OperationID != f.guard.OperationID {
			f.t.Fatalf("operation retry lost exact owner: %+v", got)
		}
	} else if got.OperationID != uuid.Nil {
		f.t.Fatalf("detached retry claims an operation owner: %+v", got)
	}
}

func (f publicationWorkloadFixture) readRetries(attempt int) (map[string]ScanPipelineRetrySummary, error) {
	var rows map[string]ScanPipelineRetrySummary
	err := f.db.RunInTx(f.t.Context(), nil, func(ctx context.Context, tx bun.Tx) error {
		var err error
		rows, err = readScanPipelineRetries(ctx, tx, f.scan, attempt, f.asOf)
		return err
	})
	return rows, err
}

func (f publicationWorkloadFixture) claim() {
	f.t.Helper()
	f.exec(`UPDATE operation SET state='running' WHERE id=?`, f.guard.OperationID)
	f.exec(`INSERT INTO publication_execution_claim
		(operation_id,application_attempt,river_job_id,river_attempt,claim_uuid,boot_uuid,delivery_token,epoch,state)
		VALUES (?,?,?,?,?,?,?,?,'executing')`, f.guard.OperationID, f.guard.ApplicationAttempt,
		f.guard.RiverJobID, f.guard.RiverAttempt, f.guard.ClaimUUID, f.guard.BootUUID, f.guard.DeliveryToken, f.guard.Epoch)
}

func (f publicationWorkloadFixture) job(kind, queue, state string, args map[string]any) int64 {
	f.t.Helper()
	payload, err := json.Marshal(args)
	if err != nil {
		f.t.Fatal(err)
	}
	var id int64
	err = f.db.NewRaw(`INSERT INTO river_job(kind,queue,state,args,attempt,attempted_at,scheduled_at,finalized_at)
		VALUES (?,?,?::river_job_state,?::jsonb,1,now(),
			CASE WHEN ?='scheduled' THEN ?::timestamptz ELSE ?::timestamptz END,
			CASE WHEN ? IN ('completed','discarded','cancelled') THEN now() END)
		RETURNING id`, kind, queue, state, string(payload), state, f.asOf.Add(time.Hour), f.asOf, state).Scan(f.t.Context(), &id)
	if err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f publicationWorkloadFixture) retryJob(id int64, at time.Time, reason string) {
	f.t.Helper()
	started := f.asOf.Add(-time.Minute)
	f.exec(`UPDATE river_job SET state='retryable',scheduled_at=?,attempted_at=?,
		metadata=jsonb_build_object('output',jsonb_build_object(
			'delivery_attempt',attempt,'delivery_attempted_at',?::timestamptz,
			'delivery_reason',?::text,'retry_scheduled_at',?::timestamptz))
		WHERE id=?`, at, started, started, reason, at.Add(-time.Minute), id)
}

func (f publicationWorkloadFixture) positionJob(album publicationWorkloadTestAlbum, position uuid.UUID) int64 {
	f.t.Helper()
	job := f.job("automatic_album_position_v1", PublicationAutoAlbumQueue, "available", map[string]any{
		"apply_operation_id": album.parent, "delivery": album.delivery, "position_id": position,
	})
	f.exec(`INSERT INTO publication_automatic_album_position
		(apply_operation_id,album_delivery,position_id,position_job_id) VALUES (?,?,?,?)`, album.parent, album.delivery, position, job)
	return job
}

func (f publicationWorkloadFixture) coverJob(album publicationWorkloadTestAlbum, position uuid.UUID) int64 {
	f.t.Helper()
	edition := uuid.New()
	job := f.job("automatic_album_first_cover_v1", LibraryFirstCoversQueue, "available", map[string]any{
		"apply_operation_id": album.parent, "delivery": album.delivery, "position_id": position,
		"release_id": f.release, "edition_id": edition,
	})
	f.exec(`INSERT INTO publication_automatic_album_cover_demand
		(apply_operation_id,album_delivery,position_id,edition_id,job_id) VALUES (?,?,?,?,?)`,
		album.parent, album.delivery, position, edition, job)
	return job
}

type publicationWorkloadTestAlbum struct{ parent, delivery uuid.UUID }

func (f publicationWorkloadFixture) album(positions ...uuid.UUID) publicationWorkloadTestAlbum {
	f.t.Helper()
	album := publicationWorkloadTestAlbum{parent: uuid.New(), delivery: uuid.New()}
	job := f.job("publication_auto_album_v1", PublicationAutoAlbumQueue, "completed", map[string]any{
		"apply_operation_id": album.parent, "delivery": album.delivery,
	})
	scope := make([]PublicationAutoAlbumPosition, 0, len(positions))
	for _, position := range positions {
		scope = append(scope, PublicationAutoAlbumPosition{PositionID: position})
	}
	payload, err := json.Marshal(scope)
	if err != nil {
		f.t.Fatal(err)
	}
	f.exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
		VALUES (?,'matching_apply_v1','succeeded','finished','{}',now())`, album.parent)
	f.exec(`INSERT INTO scan_pipeline_publication VALUES (?,?)`, f.parent, album.parent)
	f.exec(`INSERT INTO scan_pipeline_album(apply_operation_id,job_id) VALUES (?,?)`, album.parent, job)
	// Only the durable grant is read. Skip the matching confirmation foreign
	// keys for this insert rather than constructing unrelated provider data.
	err = f.db.RunInTx(f.t.Context(), nil, func(_ context.Context, tx bun.Tx) error {
		if _, err := tx.NewRaw(`SET LOCAL session_replication_role=replica`).Exec(f.t.Context()); err != nil {
			return err
		}
		_, err := tx.NewRaw(`INSERT INTO publication_automatic_album(apply_operation_id,album_delivery,output_epoch,release_id,scope)
			VALUES (?,?,?,?,?::jsonb)`, album.parent, album.delivery, f.guard.Epoch, f.release, string(payload)).Exec(f.t.Context())
		return err
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return album
}
