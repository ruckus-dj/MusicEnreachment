//go:build integration

package persistence

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

func TestPendingPublicationUpdateGenerationAndRetainedAttemptPostgreSQL(t *testing.T) {
	t.Parallel()
	repo, ctx, epoch, position := pendingPublicationFixture(t)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := repo.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	request := func(ctx context.Context, tx bun.Tx) error {
		return repo.RequestPublicationReconciliationWith(ctx, tx, epoch, []uuid.UUID{position, position}, []string{"source_selection"})
	}
	read := func() *PendingPublicationUpdate {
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
	var latentGeneration int64
	var requiresCurrent bool
	if err := repo.db.NewRaw(`SELECT requested_generation,requires_current FROM publication_reconciliation_request
		WHERE output_epoch=? AND position_id=?`, epoch, position).Scan(ctx, &latentGeneration, &requiresCurrent); err != nil || latentGeneration != 1 || !requiresCurrent {
		t.Fatalf("unpublished input must persist latent demand: generation=%d requires_current=%v err=%v", latentGeneration, requiresCurrent, err)
	}
	currentGeneration := uuid.New()
	exec(testpostgres.PublicationSourceCTE+`INSERT INTO track_publication(source_sha256,source_probe_result_id,position_id,epoch,generation,relative_path,
		ownership,actual_audio,actual_metadata,actual_assets,quality_policy_version,validated_at) VALUES ((SELECT source_sha256 FROM fixture_probe),(SELECT id FROM fixture_probe),?,?,?,'track.flac','{}','{}','{}','{}',1,now())`, position, epoch, currentGeneration)
	rollback := errors.New("roll back fixture request")
	if err := repo.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := request(ctx, tx); err != nil {
			return err
		}
		return rollback
	}); !errors.Is(err, rollback) {
		t.Fatalf("request did not roll back: %v", err)
	}
	if pending := read(); pending == nil || pending.ObservedGeneration != 1 {
		t.Fatalf("rollback changed the prior latent generation after CURRENT: %+v", pending)
	}
	if err := repo.db.RunInTx(ctx, nil, request); err != nil {
		t.Fatal(err)
	}
	first := read()
	if first == nil || !first.validPendingUpdate() || first.ObservedGeneration != 2 {
		t.Fatalf("invalid first guard: %+v", first)
	}
	if err := repo.db.RunInTx(ctx, nil, request); err != nil {
		t.Fatal(err)
	}
	latest := read()
	if latest == nil || latest.ObservedGeneration != 3 {
		t.Fatalf("invalid coalesced guard: %+v", latest)
	}
	if err := repo.db.NewRaw(`SELECT requires_current FROM publication_reconciliation_request WHERE output_epoch=? AND position_id=?`, epoch, position).Scan(ctx, &requiresCurrent); err != nil || requiresCurrent {
		t.Fatalf("visible target did not clear latent fence: requires_current=%v err=%v", requiresCurrent, err)
	}
	list, err := repo.ListPendingPublicationUpdates(ctx)
	if err != nil || len(list) != 1 || list[0] != *latest {
		t.Fatalf("startup catch-up did not read the latest generation: %+v, %v", list, err)
	}
	var rows int
	if err := repo.db.NewRaw(`SELECT (SELECT count(*) FROM operation) +
		(SELECT count(*) FROM river_job)`).Scan(ctx, &rows); err != nil || rows != 0 {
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
	ack := func(guard PendingPublicationUpdate) bool {
		t.Helper()
		var ok bool
		if err := repo.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			var err error
			ok, err = repo.AcknowledgePendingPublicationUpdateWith(ctx, tx, guard)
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
	requireNoPublicationResultReceipt(t, repo.db)
}

// A producer holds the request row while a late acknowledgement runs. The
// blocked statement must be the conditional write, not a preliminary locking
// read; once the producer commits, the old fence must lose without side effects.
func TestPendingPublicationAcknowledgementConflictingWriterPostgreSQL(t *testing.T) {
	t.Parallel()
	repo, _, epoch, position := pendingPublicationFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := repo.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(testpostgres.PublicationSourceCTE+`INSERT INTO track_publication(source_sha256,source_probe_result_id,position_id,epoch,generation,relative_path,
		ownership,actual_audio,actual_metadata,actual_assets,quality_policy_version,validated_at) VALUES ((SELECT source_sha256 FROM fixture_probe),(SELECT id FROM fixture_probe),?,?,?,'track.flac','{}','{}','{}','{}',1,now())`, position, epoch, uuid.New())
	parent := uuid.New()
	exec(`INSERT INTO operation(id,kind,state,stage,input_snapshot,finished_at)
		VALUES (?,'scan_source','succeeded','succeeded','{}',now())`, parent)
	request := func(ctx context.Context, tx bun.Tx, scope string) error {
		return repo.RequestPublicationReconciliationWith(ctx, tx, epoch, []uuid.UUID{position}, []string{scope})
	}
	if err := repo.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := request(ctx, tx, "source_selection"); err != nil {
			return err
		}
		return recordScanPipelinePublicationEvents(ctx, tx, parent, epoch, []uuid.UUID{position})
	}); err != nil {
		t.Fatal(err)
	}
	guard := PendingPublicationUpdate{OutputEpoch: epoch, PositionID: position, ObservedGeneration: 1}
	writer, err := repo.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	var writerPID int
	if err := writer.NewRaw(`SELECT pg_backend_pid()`).Scan(ctx, &writerPID); err != nil {
		t.Fatal(err)
	}
	if err := request(ctx, writer, "metadata"); err != nil {
		t.Fatal(err)
	}
	if err := recordScanPipelinePublicationEvents(ctx, writer, parent, epoch, []uuid.UUID{position}); err != nil {
		t.Fatal(err)
	}
	type result struct {
		ok  bool
		err error
	}
	done := make(chan result, 1)
	go func(observed PendingPublicationUpdate) {
		defer close(done)
		var ok bool
		err := repo.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			var err error
			ok, err = repo.AcknowledgePendingPublicationUpdateWith(ctx, tx, observed)
			return err
		})
		done <- result{ok, err}
	}(guard)
	defer func() {
		cancel()
		_ = writer.Rollback()
		<-done
	}()
	var query string
	for query == "" {
		if err := repo.db.NewRaw(`SELECT COALESCE((SELECT query FROM pg_stat_activity
			WHERE ? = ANY(pg_blocking_pids(pid)) LIMIT 1),'')`, writerPID).Scan(ctx, &query); err != nil {
			t.Fatal(err)
		}
		if query == "" {
			select {
			case outcome := <-done:
				t.Fatalf("acknowledgement returned before blocking on the producer: %+v", outcome)
			case <-ctx.Done():
				t.Fatal("acknowledgement never blocked on the producer")
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	if !strings.HasPrefix(strings.ToUpper(strings.TrimSpace(query)), "UPDATE") {
		t.Fatalf("acknowledgement blocked on %q; want conditional UPDATE, not locking SELECT", query)
	}
	if err := writer.Commit(); err != nil {
		t.Fatal(err)
	}
	outcome := <-done
	if outcome.err != nil || outcome.ok {
		t.Fatalf("late acknowledgement = %v, %v; want false, nil", outcome.ok, outcome.err)
	}
	assertState := func(wantReconciled, wantScopes, wantUnsettled int) {
		t.Helper()
		var requested, reconciled, scopes, unsettled int
		if err := repo.db.NewRaw(`SELECT requested_generation,reconciled_generation,
			(SELECT count(*) FROM publication_reconciliation_dirty_scope WHERE output_epoch=? AND position_id=?),
			(SELECT count(*) FROM scan_pipeline_publication_request WHERE output_epoch=? AND position_id=? AND settled_at IS NULL)
			FROM publication_reconciliation_request WHERE output_epoch=? AND position_id=?`,
			epoch, position, epoch, position, epoch, position).Scan(ctx, &requested, &reconciled, &scopes, &unsettled); err != nil {
			t.Fatal(err)
		}
		if requested != 2 || reconciled != wantReconciled || scopes != wantScopes || unsettled != wantUnsettled {
			t.Fatalf("obligations: requested=%d reconciled=%d scopes=%d unsettled=%d; want 2, %d, %d, %d",
				requested, reconciled, scopes, unsettled, wantReconciled, wantScopes, wantUnsettled)
		}
	}
	assertState(0, 2, 2)
	guard.ObservedGeneration = 2
	if err := repo.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		ok, err := repo.AcknowledgePendingPublicationUpdateWith(ctx, tx, guard)
		if err == nil && !ok {
			return errors.New("winning generation was not acknowledged")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	assertState(2, 0, 0)
}

func TestReconciliationDemandSurvivesFirstPublicationSettlementPostgreSQL(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{"installed", "abandoned"} {
		t.Run(outcome, func(t *testing.T) {
			ctx := t.Context()
			f := newPublicationExecutionFixture(t)
			repo := NewSetupManagerRepository(f.db)
			epoch, position := f.guard.Epoch, f.guard.ExpectedPositionID
			request := func(ctx context.Context, tx bun.Tx) error {
				return repo.RequestPublicationReconciliationWith(ctx, tx, epoch, []uuid.UUID{position}, []string{"source_selection"})
			}
			rollback := errors.New("roll back input mutation")
			if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				if err := request(ctx, tx); err != nil {
					return err
				}
				return rollback
			}); !errors.Is(err, rollback) {
				t.Fatal(err)
			}
			var rows int
			if err := f.db.NewRaw(`SELECT count(*) FROM publication_reconciliation_request`).Scan(ctx, &rows); err != nil || rows != 0 {
				t.Fatalf("rolled-back request persisted: rows=%d, error=%v", rows, err)
			}
			if err := f.db.RunInTx(ctx, nil, request); err != nil {
				t.Fatal(err)
			}

			// Leave settlement uncommitted on a separate connection. A producer
			// must still see the retained first attempt, not a gap with no owner.
			settlement, err := f.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = settlement.Rollback() }()
			if outcome == "installed" {
				if _, err := settlement.ExecContext(ctx, testpostgres.PublicationSourceCTE+`INSERT INTO track_publication(source_sha256,source_probe_result_id,position_id,epoch,generation,relative_path,
					ownership,actual_audio,actual_metadata,actual_assets,quality_policy_version,validated_at) VALUES ((SELECT source_sha256 FROM fixture_probe),(SELECT id FROM fixture_probe),?,?,?,'track.flac','{}','{}','{}','{}',1,now())`, position, epoch, f.guard.CandidateGeneration); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := settlement.ExecContext(ctx, `DELETE FROM track_publication_attempt WHERE operation_id=?`, f.guard.OperationID); err != nil {
				t.Fatal(err)
			}
			if _, err := settlement.ExecContext(ctx, `UPDATE operation SET state='succeeded',stage='succeeded',finished_at=now() WHERE id=?`, f.guard.OperationID); err != nil {
				t.Fatal(err)
			}
			if err := f.db.RunInTx(ctx, nil, request); err != nil {
				t.Fatal(err)
			}
			if pending, err := repo.ReadPendingPublicationUpdate(ctx, epoch, position); err != nil || pending != nil {
				t.Fatalf("work became actionable before first settlement: %+v, %v", pending, err)
			}
			var releaseID uuid.UUID
			if err := f.db.NewRaw(`SELECT release_id FROM release_track WHERE id=?`, position).Scan(ctx, &releaseID); err != nil {
				t.Fatal(err)
			}
			guard := PendingPublicationUpdate{OutputEpoch: epoch, PositionID: position, ObservedGeneration: 2}
			if acknowledged, err := repo.AcknowledgePublicationReconciliationUnpublished(ctx, releaseID, guard); err != nil || acknowledged {
				t.Fatalf("retained first attempt acknowledged as unpublished: %v, %v", acknowledged, err)
			}
			if err := settlement.Commit(); err != nil {
				t.Fatal(err)
			}
			var requiresCurrent bool
			if err := f.db.NewRaw(`SELECT requires_current FROM publication_reconciliation_request
				WHERE output_epoch=? AND position_id=?`, epoch, position).Scan(ctx, &requiresCurrent); err != nil || requiresCurrent {
				t.Fatalf("ordinary FIRST demand must not require CURRENT after %s: requires_current=%v err=%v", outcome, requiresCurrent, err)
			}
			pending, err := repo.ReadPendingPublicationUpdate(ctx, epoch, position)
			if err != nil || pending == nil || *pending != guard {
				t.Fatalf("latest generation lost across first settlement: %+v, %v", pending, err)
			}
			if outcome == "installed" {
				seedLocalNoopAuthority(t, ctx, f.db, epoch, position, f.guard.CandidateGeneration)
			}
			facts, err := repo.ReadPublicationReconciliationSnapshot(ctx, guard)
			if err != nil || facts == nil || facts.HasCurrentPublication != (outcome == "installed") ||
				len(facts.DirtyScopes) != 1 || facts.DirtyScopes[0].Generation != 2 {
				t.Fatalf("wrong reconciliation facts after first settlement: %+v, %v", facts, err)
			}
			if acknowledged, err := repo.AcknowledgePublicationReconciliationUnpublished(ctx, releaseID, guard); err != nil || acknowledged != (outcome == "abandoned") {
				t.Fatalf("acknowledge unpublished after %s settlement: %v, %v", outcome, acknowledged, err)
			}
			if err := f.db.NewRaw(`SELECT (SELECT count(*) FROM operation) + (SELECT count(*) FROM river_job)`).Scan(ctx, &rows); err != nil || rows != 2 {
				t.Fatalf("pending reconciliation created work outside first admission: rows=%d, error=%v", rows, err)
			}
		})
	}
}

func TestLatentEventDoesNotHideOrdinaryAbandonedFirstDemandPostgreSQL(t *testing.T) {
	ctx := t.Context()
	f := newPublicationExecutionFixture(t)
	repo := NewSetupManagerRepository(f.db)
	epoch, position := f.guard.Epoch, f.guard.ExpectedPositionID
	request := func(scope string) {
		t.Helper()
		if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return repo.RequestPublicationReconciliationWith(ctx, tx, epoch, []uuid.UUID{position}, []string{scope})
		}); err != nil {
			t.Fatal(err)
		}
	}
	request("source_selection")
	if err := f.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM track_publication_attempt WHERE operation_id=?`, f.guard.OperationID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE operation SET state='succeeded',stage='succeeded',finished_at=now() WHERE id=?`, f.guard.OperationID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	request("metadata")
	var requiresCurrent bool
	var generation int64
	if err := f.db.NewRaw(`SELECT requested_generation,requires_current FROM publication_reconciliation_request
		WHERE output_epoch=? AND position_id=?`, epoch, position).Scan(ctx, &generation, &requiresCurrent); err != nil || generation != 2 || requiresCurrent {
		t.Fatalf("latent event hid ordinary demand: generation=%d requires_current=%v err=%v", generation, requiresCurrent, err)
	}
	pending, err := repo.ReadPendingPublicationUpdate(ctx, epoch, position)
	if err != nil || pending == nil || pending.ObservedGeneration != 2 {
		t.Fatalf("ordinary demand disappeared after latent event: %+v, %v", pending, err)
	}
	var releaseID uuid.UUID
	if err := f.db.NewRaw(`SELECT release_id FROM release_track WHERE id=?`, position).Scan(ctx, &releaseID); err != nil {
		t.Fatal(err)
	}
	if ok, err := repo.AcknowledgePublicationReconciliationUnpublished(ctx, releaseID, *pending); err != nil || !ok {
		t.Fatalf("abandoned FIRST demand was not acknowledged: %v, %v", ok, err)
	}
	if pending, err := repo.ReadPendingPublicationUpdate(ctx, epoch, position); err != nil || pending != nil {
		t.Fatalf("acknowledged demand remained pending: %+v, %v", pending, err)
	}
}

func TestLatentDemandRemainsHiddenAfterAbandonedFirstPostgreSQL(t *testing.T) {
	repo, ctx, epoch, position := pendingPublicationFixture(t)
	request := func() {
		t.Helper()
		if err := repo.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return repo.RequestPublicationReconciliationWith(ctx, tx, epoch, []uuid.UUID{position}, []string{"metadata"})
		}); err != nil {
			t.Fatal(err)
		}
	}
	request()
	operation := uuid.New()
	if err := repo.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO operation(id,kind,state,stage,input_snapshot,safe_error,finished_at)
			VALUES (?,'publish_track_v1','failed','failed',
			jsonb_build_object('version',1,'position_id',?::uuid,'output_epoch',?::uuid,'intent_kind','audio'),'fixture',now())`, operation, position, epoch); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO track_publication_attempt(operation_id,position_id,epoch,expected_generation,
			candidate_generation,intent_kind,phase,frozen_inputs,namespace_manifest)
			VALUES (?,?,?,NULL,?,'audio','queued','{}','{}')`, operation, position, epoch, uuid.New())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.db.ExecContext(ctx, `DELETE FROM track_publication_attempt WHERE operation_id=?`, operation); err != nil {
		t.Fatal(err)
	}
	if pending, err := repo.ReadPendingPublicationUpdate(ctx, epoch, position); err != nil || pending != nil {
		t.Fatalf("abandoned FIRST exposed latent demand: %+v, %v", pending, err)
	}
	if pending, err := repo.ListPendingPublicationUpdates(ctx); err != nil || len(pending) != 0 {
		t.Fatalf("startup exposed latent demand: %+v, %v", pending, err)
	}
	var releaseID uuid.UUID
	if err := repo.db.NewRaw(`SELECT release_id FROM release_track WHERE id=?`, position).Scan(ctx, &releaseID); err != nil {
		t.Fatal(err)
	}
	guard := PendingPublicationUpdate{OutputEpoch: epoch, PositionID: position, ObservedGeneration: 1}
	if ok, err := repo.AcknowledgePublicationReconciliationUnpublished(ctx, releaseID, guard); err != nil || ok {
		t.Fatalf("latent demand acknowledged without CURRENT: %v, %v", ok, err)
	}
}

func TestLatentDemandCrossesFirstPublicationCommitPostgreSQL(t *testing.T) {
	for _, scenario := range []string{"writer-first", "current-first", "writer-rollback"} {
		t.Run(scenario, func(t *testing.T) {
			repo, ctx, epoch, position := pendingPublicationFixture(t)
			writer, err := repo.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = writer.Rollback() }()
			request := func() {
				t.Helper()
				if err := repo.RequestPublicationReconciliationWith(ctx, writer, epoch, []uuid.UUID{position}, []string{"source_selection"}); err != nil {
					t.Fatal(err)
				}
			}
			if scenario != "current-first" {
				request()
			}
			// The producer's request statement has completed before FIRST is
			// inserted; its transaction remains uncommitted across settlement.
			operation, generation := uuid.New(), uuid.New()
			if err := repo.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
				if _, err := tx.ExecContext(ctx, `INSERT INTO operation(id,kind,state,stage,input_snapshot)
					VALUES (?,'publish_track_v1','running','running',
					jsonb_build_object('version',1,'position_id',?::uuid,'output_epoch',?::uuid,'intent_kind','audio'))`, operation, position, epoch); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO track_publication_attempt(operation_id,position_id,epoch,expected_generation,
					candidate_generation,intent_kind,phase,frozen_inputs,namespace_manifest)
					VALUES (?,?,?,NULL,?,'audio','queued','{}','{}')`, operation, position, epoch, generation); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, testpostgres.PublicationSourceCTE+`INSERT INTO track_publication(source_sha256,source_probe_result_id,position_id,epoch,generation,relative_path,
					ownership,actual_audio,actual_metadata,actual_assets,quality_policy_version,validated_at) VALUES ((SELECT source_sha256 FROM fixture_probe),(SELECT id FROM fixture_probe),?,?,?,'track.flac','{}','{}','{}','{}',1,now())`, position, epoch, generation); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `DELETE FROM track_publication_attempt WHERE operation_id=?`, operation); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `UPDATE operation SET state='succeeded',stage='succeeded',finished_at=now() WHERE id=?`, operation)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if scenario == "current-first" {
				request()
			}
			if scenario == "writer-rollback" {
				err = writer.Rollback()
			} else {
				err = writer.Commit()
			}
			if err != nil {
				t.Fatal(err)
			}
			pending, err := repo.ReadPendingPublicationUpdate(ctx, epoch, position)
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "writer-rollback" {
				if pending != nil {
					t.Fatalf("rolled-back demand became visible: %+v", pending)
				}
			} else if pending == nil || pending.ObservedGeneration != 1 {
				t.Fatalf("committed demand lost across FIRST: %+v", pending)
			}
		})
	}
}
