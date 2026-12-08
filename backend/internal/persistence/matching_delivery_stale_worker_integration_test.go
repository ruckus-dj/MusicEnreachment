//go:build integration

package persistence_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/jobs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

func TestMatchingWorkerRetiresStaleRevisionBeforeClaimPostgreSQL(t *testing.T) {
	t.Parallel()
	f := newAutomaticMatchingTargetFenceFixture(t)
	var groupID uuid.UUID
	if err := f.db.NewRaw(`SELECT group_id FROM matching_run_target WHERE run_id=?`, f.runID).Scan(f.ctx, &groupID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(f.ctx, `UPDATE incoming_group SET revision=revision || '-new' WHERE id=?`, groupID); err != nil {
		t.Fatal(err)
	}
	// A newer reconciliation request already exists; retiring the old delivery
	// must preserve it rather than enqueue another generation.
	var requested, reconciled int64
	if err := f.db.NewRaw(`UPDATE incoming_matching_generation
		SET requested_generation=GREATEST(requested_generation,reconciled_generation)+1
		WHERE group_id=? RETURNING requested_generation,reconciled_generation`, groupID).Scan(f.ctx, &requested, &reconciled); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(f.ctx, `UPDATE river_job SET state='running',attempt=1 WHERE id=?`, f.jobID); err != nil {
		t.Fatal(err)
	}
	// A stale invocation of the wrong River attempt must not retire the actual
	// registered delivery, even though its frozen target is already obsolete.
	if _, outcome, err := f.repository.ClaimMatchingDelivery(f.ctx, f.runID, 1, f.jobID, 2); err != nil || outcome != persistence.MatchingDeliveryNotClaimed {
		t.Fatalf("wrong attempt: outcome=%v err=%v", outcome, err)
	}
	before, err := f.repository.GetOperation(f.ctx, f.runID)
	if err != nil || before.State != "queued" {
		t.Fatalf("wrong attempt changed operation: %+v err=%v", before, err)
	}
	if err := f.workEvaluationDelivery(); err != nil {
		t.Fatalf("stale worker delivery: %v", err)
	}
	op, err := f.repository.GetOperation(f.ctx, f.runID)
	if err != nil || op.State != "succeeded" || op.Stage == "failed" {
		t.Fatalf("stale operation should settle without failure: %+v err=%v", op, err)
	}
	var consumed bool
	if err := f.db.NewRaw(`SELECT consumed_at IS NOT NULL FROM matching_delivery WHERE run_id=? AND river_job_id=?`, f.runID, f.jobID).Scan(f.ctx, &consumed); err != nil || !consumed {
		t.Fatalf("old delivery not consumed: consumed=%v err=%v", consumed, err)
	}
	var afterRequested, afterReconciled int64
	if err := f.db.NewRaw(`SELECT requested_generation,reconciled_generation FROM incoming_matching_generation WHERE group_id=?`, groupID).Scan(f.ctx, &afterRequested, &afterReconciled); err != nil {
		t.Fatal(err)
	}
	if requested <= reconciled || afterRequested != requested || afterReconciled != reconciled {
		t.Fatalf("newer request changed: before=%d/%d after=%d/%d", requested, reconciled, afterRequested, afterReconciled)
	}
	if err := f.workEvaluationDelivery(); err != nil {
		t.Fatalf("replayed stale delivery: %v", err)
	}
	var replayRequested int64
	if err := f.db.NewRaw(`SELECT requested_generation FROM incoming_matching_generation WHERE group_id=?`, groupID).Scan(f.ctx, &replayRequested); err != nil || replayRequested != requested {
		t.Fatalf("replay changed requested generation: before=%d after=%d err=%v", requested, replayRequested, err)
	}

	// A provider request can finish after the parent has been retired. Keep its
	// real outcome but don't register another wake for the stale snapshot.
	var providerID uuid.UUID
	if err := f.db.NewRaw(`SELECT request_id FROM matching_provider_dependency
		WHERE parent_run_id=? AND terminal_outcome IS NULL`, f.runID).Scan(f.ctx, &providerID); err != nil {
		t.Fatal(err)
	}
	provider, err := f.repository.GetOperation(f.ctx, providerID)
	if err != nil || provider.RiverJobID == nil {
		t.Fatalf("read pending provider delivery: %+v, %v", provider, err)
	}
	jobID := *provider.RiverJobID
	epoch, claimed, err := f.repository.ClaimProviderOperationDelivery(f.ctx, providerID, provider.Attempt, jobID)
	if err != nil || !claimed {
		t.Fatalf("claim provider: %v, %v", claimed, err)
	}
	changed, err := f.repository.TransitionProviderOperationForDeliveryWithMatchingWake(
		f.ctx, providerID, provider.Attempt, jobID, epoch, openScanEnqueueRiver(t, f.db),
		func(operation *persistence.Operation) error {
			now := time.Now().UTC()
			operation.State, operation.Stage = "succeeded", "provider_response_saved"
			operation.FinishedAt = &now
			return nil
		})
	if err != nil || !changed {
		t.Fatalf("settle provider: %v, %v", changed, err)
	}
	var dependency string
	var pendingDeliveries int
	if err := f.db.NewRaw(`SELECT terminal_outcome,(SELECT count(*) FROM matching_delivery WHERE run_id=? AND consumed_at IS NULL)
		FROM matching_provider_dependency WHERE parent_run_id=? AND request_id=?`, f.runID, f.runID, providerID).Scan(f.ctx, &dependency, &pendingDeliveries); err != nil || dependency != "succeeded" || pendingDeliveries != 0 {
		t.Fatalf("late provider result = %q with %d new deliveries, %v", dependency, pendingDeliveries, err)
	}
}

func TestMatchingWorkerRequestsFreshMatchingOnlyForAutomaticGroupPostgreSQL(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"automatic", "manual"} {
		t.Run(mode, func(t *testing.T) {
			f := newAutomaticMatchingTargetFenceFixture(t)
			var groupID uuid.UUID
			if err := f.db.NewRaw(`SELECT group_id FROM matching_run_target WHERE run_id=?`, f.runID).Scan(f.ctx, &groupID); err != nil {
				t.Fatal(err)
			}
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := f.db.ExecContext(f.ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec(`UPDATE river_job SET state='running',attempt=1 WHERE id=?`, f.jobID)
			exec(`UPDATE incoming_group SET revision=revision || '-new' WHERE id=?`, groupID)
			if mode == "manual" {
				exec(`INSERT INTO incoming_group_matching_authority(group_id,mode,revision) VALUES (?,'manual',1)`, groupID)
			}
			var before int64
			if err := f.db.NewRaw(`UPDATE incoming_matching_generation SET reconciled_generation=requested_generation
				WHERE group_id=? RETURNING requested_generation`, groupID).Scan(f.ctx, &before); err != nil {
				t.Fatal(err)
			}
			if err := f.workEvaluationDelivery(); err != nil {
				t.Fatal(err)
			}
			op, err := f.repository.GetOperation(f.ctx, f.runID)
			if err != nil || op.State != "succeeded" || op.Stage != "stale" {
				t.Fatalf("stale operation = %+v, %v; want non-failed terminal stale", op, err)
			}
			want := before
			if mode == "automatic" {
				want++
			}
			var requested int64
			if err := f.db.NewRaw(`SELECT requested_generation FROM incoming_matching_generation WHERE group_id=?`, groupID).Scan(f.ctx, &requested); err != nil || requested != want {
				t.Fatalf("requested generation = %d, %v; want %d", requested, err, want)
			}
			var followup bool
			if err := f.db.NewRaw(`SELECT EXISTS (SELECT 1 FROM scan_pipeline_match_followup
				WHERE parent_run_id=? AND group_id=? AND generation=?)`, f.runID, groupID, want).Scan(f.ctx, &followup); err != nil || followup != (mode == "automatic") {
				t.Fatalf("scan follow-up = %v, %v", followup, err)
			}
		})
	}
}

func (f automaticTargetFenceFixture) workEvaluationDelivery() error {
	worker := jobs.NewMatchingEvaluationWorker(f.repository, &service.MatchingEvaluationService{}, service.NewOperations(f.repository))
	return worker.Work(f.ctx, &river.Job[service.MatchingEvaluationOperationArgs]{
		JobRow: &rivertype.JobRow{ID: f.jobID, Attempt: 1},
		Args:   service.MatchingEvaluationOperationArgs{OperationID: f.runID},
	})
}

func TestMatchingDeliveryV2DirtyGroupingDefersPostgreSQL(t *testing.T) {
	t.Parallel()
	f := newAutomaticMatchingTargetFenceFixture(t)
	if _, err := f.db.ExecContext(f.ctx, `UPDATE river_job SET state='running',attempt=1 WHERE id=?`, f.jobID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(f.ctx, `UPDATE incoming_grouping_state SET needs_refresh=true WHERE singleton`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, outcome, err := f.repository.ClaimMatchingDelivery(f.ctx, f.runID, 1, f.jobID, 1); err != nil || outcome != persistence.MatchingDeliveryGroupingDirty {
			t.Fatalf("V2 dirty grouping should defer: outcome=%v err=%v", outcome, err)
		}
	}
	op, err := f.repository.GetOperation(f.ctx, f.runID)
	if err != nil || op.State != "queued" {
		t.Fatalf("dirty grouping settled the operation: %+v err=%v", op, err)
	}
	if _, err := f.db.ExecContext(f.ctx, `UPDATE incoming_grouping_state SET needs_refresh=false WHERE singleton`); err != nil {
		t.Fatal(err)
	}
	if _, outcome, err := f.repository.ClaimMatchingDelivery(f.ctx, f.runID, 1, f.jobID, 1); err != nil || outcome != persistence.MatchingDeliveryClaimed {
		t.Fatalf("delivery could not claim after grouping refresh: outcome=%v err=%v", outcome, err)
	}
}
