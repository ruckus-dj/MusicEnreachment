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

func TestScanPipelinePublicationWorkloadCountsExactPositions(t *testing.T) {
	t.Parallel()
	f := newPublicationWorkloadFixture(t)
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

func TestScanPipelinePublicationWorkloadRequiresAClaimOrAnExactGrant(t *testing.T) {
	t.Parallel()
	f := newPublicationWorkloadFixture(t)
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

func TestScanPipelinePublicationWorkloadReconciliationUsesScanGeneration(t *testing.T) {
	t.Parallel()
	f := newPublicationWorkloadFixture(t)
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
	f.exec(`UPDATE scan_pipeline_publication_request SET settled_at=now() WHERE generation=3`)
	f.check(1, ScanPipelineWorkload{Ready: 1}, false)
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
	execution := newPublicationExecutionFixture(t)
	f := publicationWorkloadFixture{t: t, db: execution.db, guard: execution.guard, asOf: time.Now().UTC(),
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
		f.exec(`INSERT INTO release_track(id,release_id,track_id,medium,position)
			SELECT ?,release_id,track_id,medium,? FROM release_track WHERE id=?`, id, i, f.positions[0])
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
