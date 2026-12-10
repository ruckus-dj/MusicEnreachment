//go:build integration

package persistence

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

func TestPendingPublicationUpdateGenerationAndRetainedAttemptPostgreSQL(t *testing.T) {
	t.Parallel()
	repo, ctx, epoch, position := reconciliationDeliveryFixture(t)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := repo.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	request := func(ctx context.Context, tx bun.Tx) error {
		return repo.RequestPublicationReconciliationWith(ctx, tx, epoch, []uuid.UUID{position, position}, []string{"source_selection"})
	}
	read := func() *PublicationReconciliationDeliveryGuard {
		t.Helper()
		guard, err := repo.ReadPendingPublicationUpdate(ctx, epoch, position)
		if err != nil {
			t.Fatal(err)
		}
		return guard
	}
	if err := repo.db.RunInTx(ctx, nil, request); err != nil || read() != nil {
		t.Fatalf("unpublished position must not be queued: %v", err)
	}
	currentGeneration := uuid.New()
	exec(`INSERT INTO track_publication(position_id,epoch,generation,relative_path,
		ownership,actual_audio,actual_metadata,actual_assets,quality_policy_version,validated_at)
		VALUES (?,?,?,'track.flac','{}','{}','{}','{}',1,now())`, position, epoch, currentGeneration)
	rollback := errors.New("roll back fixture request")
	if err := repo.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := request(ctx, tx); err != nil {
			return err
		}
		return rollback
	}); !errors.Is(err, rollback) || read() != nil {
		t.Fatalf("rolled-back request became actionable: %v", err)
	}
	if err := repo.db.RunInTx(ctx, nil, request); err != nil {
		t.Fatal(err)
	}
	first := read()
	if first == nil || !first.validPendingUpdate() || first.ObservedGeneration != 1 {
		t.Fatalf("invalid first guard: %+v", first)
	}
	if err := repo.db.RunInTx(ctx, nil, request); err != nil {
		t.Fatal(err)
	}
	latest := read()
	if latest == nil || latest.ObservedGeneration != 2 {
		t.Fatalf("invalid coalesced guard: %+v", latest)
	}
	list, err := repo.ListPendingPublicationUpdates(ctx)
	if err != nil || len(list) != 1 || list[0] != *latest {
		t.Fatalf("startup catch-up did not read the latest generation: %+v, %v", list, err)
	}
	var rows int
	if err := repo.db.NewRaw(`SELECT (SELECT count(*) FROM operation) +
		(SELECT count(*) FROM river_job) + (SELECT count(*) FROM publication_reconciliation_event)`).Scan(ctx, &rows); err != nil || rows != 0 {
		t.Fatalf("pending work created execution rows: %d, %v", rows, err)
	}
	parent := uuid.New()
	exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
		VALUES (?,'scan_source','succeeded','succeeded','{}',now())`, parent)
	if err := repo.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return recordScanPipelinePublicationEvents(ctx, tx, parent, epoch, []uuid.UUID{position})
	}); err != nil {
		t.Fatal(err)
	}
	ack := func(guard PublicationReconciliationDeliveryGuard) bool {
		t.Helper()
		var ok bool
		if err := repo.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			var err error
			ok, err = repo.AcknowledgePublicationReconciliationDeliveryWith(ctx, tx, guard)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if ack(*first) {
		t.Fatal("stale generation could settle the newer request")
	}
	operation := uuid.New()
	exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,safe_error,finished_at)
		VALUES (?,'publish_track_v1','failed','failed',
		jsonb_build_object('version',1,'position_id',?::uuid,'output_epoch',?::uuid,'intent_kind','audio'),
		'fixture',now())`, operation, position, epoch)
	exec(`INSERT INTO track_publication_attempt(operation_id,position_id,epoch,expected_generation,
		candidate_generation,intent_kind,phase,frozen_inputs,namespace_manifest)
		VALUES (?,?,?,?,?,'audio','queued','{}','{}')`, operation, position, epoch, currentGeneration, uuid.New())
	if read() != nil || ack(*latest) {
		t.Fatal("a retained failed attempt must block planning and acknowledgement")
	}
	var dirtyGeneration int64
	if err := repo.db.NewRaw(`SELECT generation FROM publication_reconciliation_dirty_scope
		WHERE output_epoch=? AND position_id=? AND scope='source_selection'`,
		epoch, position).Scan(ctx, &dirtyGeneration); err != nil || dirtyGeneration != latest.ObservedGeneration {
		t.Fatalf("the retained attempt changed dirty work: generation=%d, %v", dirtyGeneration, err)
	}
	exec(`DELETE FROM track_publication_attempt WHERE operation_id=?`, operation)
	if resumed := read(); resumed == nil || *resumed != *latest {
		t.Fatalf("removing the attempt changed the pending generation: %+v", resumed)
	}
	if !ack(*latest) || ack(*latest) || read() != nil {
		t.Fatal("the current generation must settle exactly once")
	}
	var settled bool
	if err := repo.db.NewRaw(`SELECT settled_at IS NOT NULL AND NOT manual
		FROM scan_pipeline_publication_request
		WHERE parent_operation_id=? AND output_epoch=? AND position_id=? AND generation=?`,
		parent, epoch, position, latest.ObservedGeneration).Scan(ctx, &settled); err != nil || !settled {
		t.Fatalf("no-op did not settle the scan generation: %v, %v", settled, err)
	}
}
