//go:build integration

package persistence_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

func TestMatchingParentCoalesceOptimisticSettlementPostgreSQL(t *testing.T) {
	for _, name := range []string{"running", "starting", "rollback"} {
		t.Run(name, func(t *testing.T) {
			f := newAutomaticMatchingTargetFenceFixture(t)
			ctx, cancel := context.WithTimeout(f.ctx, 15*time.Second)
			defer cancel()
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := f.db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			var childID uuid.UUID
			if err := f.db.NewRaw(`SELECT request_id FROM matching_provider_dependency
				WHERE parent_run_id=? AND terminal_outcome IS NULL`, f.runID).Scan(ctx, &childID); err != nil {
				t.Fatal(err)
			}
			exec(`UPDATE operation SET mandatory_artist_search=false WHERE id=?`, childID)
			child, err := f.repository.GetOperation(ctx, childID)
			if err != nil || child == nil || child.RiverJobID == nil || child.MandatoryArtistSearch {
				t.Fatalf("expected generic provider operation: %+v, %v", child, err)
			}
			epoch, claimed, err := f.repository.ClaimProviderOperationDelivery(ctx, childID, child.Attempt, *child.RiverJobID)
			if err != nil || !claimed {
				t.Fatalf("claim provider: claimed=%v err=%v", claimed, err)
			}
			exec(`UPDATE matching_run SET state='waiting_provider' WHERE id=?`, f.runID)
			exec(`UPDATE matching_acquisition SET current_phase='artist_current_calculation' WHERE run_id=?`, f.runID)
			// Use the already registered actual delivery, ensuring the exact
			// queue, args and initial state required by coalescing.
			exec(`UPDATE river_job SET state='available', queue=?, kind='matching_evaluation_v1',
				args=jsonb_build_object('operation_id',?::text), metadata='{}'::jsonb,
				attempt=0, attempted_at=NULL WHERE id=?`, persistence.MatchingLocalQueue, f.runID.String(), f.jobID)
			var before int
			if err := f.db.NewRaw(`SELECT count(*) FROM matching_delivery WHERE run_id=?`, f.runID).Scan(ctx, &before); err != nil {
				t.Fatal(err)
			}
			client := openScanEnqueueRiver(t, f.db)
			writer, err := f.db.DB.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer writer.Rollback()
			result, err := writer.ExecContext(ctx, `UPDATE river_job SET state='running', attempted_at=now(), attempt=1 WHERE id=$1`, f.jobID)
			if err != nil {
				t.Fatal(err)
			}
			if n, err := result.RowsAffected(); err != nil || n != 1 {
				t.Fatalf("dispatch update: rows=%d err=%v", n, err)
			}
			if name == "running" {
				if err := writer.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			// A starting dispatcher owns the River row and can itself need
			// the run. Settlement must not wait on its uncommitted claim.
			settleCtx, stop := context.WithTimeout(ctx, 3*time.Second)
			defer stop()
			changed, err := f.repository.TransitionProviderOperationForDeliveryWithMatchingWake(
				settleCtx, childID, child.Attempt, *child.RiverJobID, epoch, client,
				func(op *persistence.Operation) error {
					now := time.Now().UTC()
					op.State, op.Stage, op.FinishedAt = "succeeded", "provider_response_saved", &now
					return nil
				})
			if err != nil || !changed {
				t.Fatalf("settlement changed=%t err=%v", changed, err)
			}
			switch name {
			case "starting":
				err = writer.Commit()
			case "rollback":
				err = writer.Rollback()
			}
			if err != nil {
				t.Fatal(err)
			}
			var state, outcome string
			var marked, settled bool
			var deliveries int
			err = f.db.NewRaw(`SELECT j.state, r.provider_wake_generation=1,
				d.terminal_outcome, d.settled_at IS NOT NULL,
				(SELECT count(*) FROM matching_delivery WHERE run_id=?)
				FROM river_job j JOIN matching_provider_dependency d ON d.parent_run_id=? AND d.request_id=?
				JOIN matching_run r ON r.id=d.parent_run_id
				WHERE j.id=?`, f.runID, f.runID, childID, f.jobID).
				Scan(ctx, &state, &marked, &outcome, &settled, &deliveries)
			wantState, wantDeliveries := "available", before
			if name != "rollback" {
				wantState = "running"
			}
			if name == "running" {
				wantDeliveries++
			}
			if err != nil || state != wantState || !marked || outcome != "succeeded" || !settled || deliveries != wantDeliveries {
				t.Fatalf("state=%q marked=%v outcome=%q settled=%v deliveries=%d want=%d err=%v",
					state, marked, outcome, settled, deliveries, wantDeliveries, err)
			}
			var valid int
			err = f.db.NewRaw(`SELECT count(*) FROM matching_delivery d
				JOIN operation o ON o.id=?
				JOIN river_job j ON j.id=d.river_job_id
				WHERE d.run_id=? AND d.river_job_id<>? AND d.operation_attempt=o.attempt
				AND d.consumed_at IS NULL AND j.kind='matching_evaluation_v1'
				AND j.queue=? AND j.state IN ('available','pending')
				AND j.args=jsonb_build_object('operation_id',o.id::text)`,
				f.runID, f.runID, f.jobID, persistence.MatchingLocalQueue).Scan(ctx, &valid)
			wantValid := 0
			if name == "running" {
				wantValid = 1
			}
			if err != nil || valid != wantValid {
				t.Fatalf("registered successor count=%d want=%d err=%v", valid, wantValid, err)
			}
		})
	}
}

func TestMatchingReleaseHeaderWakesCoalescePostgreSQL(t *testing.T) {
	f := newAutomaticMatchingTargetFenceFixture(t)
	ctx, cancel := context.WithTimeout(f.ctx, 15*time.Second)
	defer cancel()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := f.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	client := openScanEnqueueRiver(t, f.db)
	var sourceID uuid.UUID
	var identity string
	if err := f.db.NewRaw(`SELECT provider_source_id, provider_configuration_identity FROM matching_run WHERE id=?`,
		f.runID).Scan(ctx, &sourceID, &identity); err != nil {
		t.Fatal(err)
	}
	// Start at a parked header wave, after the admission dependency settled.
	const attempt = 2
	exec(`UPDATE matching_provider_dependency SET terminal_outcome='succeeded', settled_at=now() WHERE parent_run_id=?`, f.runID)
	exec(`UPDATE operation SET attempt=? WHERE id=?`, attempt, f.runID)
	exec(`UPDATE matching_delivery SET operation_attempt=? WHERE river_job_id=?`, attempt, f.jobID)
	exec(`UPDATE matching_run SET state='waiting_provider' WHERE id=?`, f.runID)
	exec(`INSERT INTO matching_acquisition_phase(run_id,revision,phase,input,output,response_provenance)
		SELECT run_id, revision+1, 'artist_release_headers', '{}', '{}', '[]' FROM matching_acquisition WHERE run_id=?`, f.runID)
	exec(`UPDATE matching_acquisition SET current_phase='artist_release_headers', revision=revision+1 WHERE run_id=?`, f.runID)
	exec(`UPDATE river_job SET state='available', attempt=0, attempted_at=NULL WHERE id=?`, f.jobID)
	var children [4]*persistence.Operation
	for i := range children {
		mbid := uuid.NewString()
		key := "release-lookup:" + mbid
		child := &persistence.Operation{
			ID: uuid.New(), Kind: "provider_release_lookup", State: "queued", Stage: "queued", Attempt: 1,
			InputSnapshot:    fmt.Appendf(nil, `{"schema_version":1,"mbid":%q}`, mbid),
			ProviderSourceID: &sourceID, ProviderConfigurationIdentity: &identity, ProviderCacheKey: &key,
		}
		if err := f.repository.CreateOperationAndEnqueue(ctx, child, client, service.ProviderFetchOperationArgs{OperationID: child.ID}, nil); err != nil {
			t.Fatal(err)
		}
		exec(`INSERT INTO matching_provider_dependency(parent_run_id,request_id,cache_key) VALUES (?,?,?)`, f.runID, child.ID, key)
		children[i] = child
	}
	settle := func(index, wantDeliveries int) {
		t.Helper()
		child := children[index]
		epoch, claimed, err := f.repository.ClaimProviderOperationDelivery(ctx, child.ID, child.Attempt, *child.RiverJobID)
		if err != nil || !claimed {
			t.Fatalf("claim header %d: claimed=%t err=%v", index, claimed, err)
		}
		changed, err := f.repository.TransitionProviderOperationForDeliveryWithMatchingWake(
			ctx, child.ID, child.Attempt, *child.RiverJobID, epoch, client, func(op *persistence.Operation) error {
				now := time.Now().UTC()
				op.State, op.Stage, op.FinishedAt = "succeeded", "provider_response_saved", &now
				return nil
			})
		if err != nil || !changed {
			t.Fatalf("settle header %d: changed=%t err=%v", index, changed, err)
		}
		var generation, deliveries int
		var outcome string
		err = f.db.NewRaw(`SELECT run.provider_wake_generation, dep.terminal_outcome,
			(SELECT count(*) FROM matching_delivery WHERE run_id=run.id)
			FROM matching_run run JOIN matching_provider_dependency dep ON dep.parent_run_id=run.id
			WHERE run.id=? AND dep.request_id=?`, f.runID, child.ID).Scan(ctx, &generation, &outcome, &deliveries)
		if err != nil || generation != index+1 || outcome != "succeeded" || deliveries != wantDeliveries {
			t.Fatalf("header %d: generation=%d outcome=%q deliveries=%d want=%d err=%v", index, generation, outcome, deliveries, wantDeliveries, err)
		}
	}
	claim := func(jobID int64) persistence.MatchingDeliveryClaim {
		t.Helper()
		claim, outcome, err := f.repository.ClaimMatchingDelivery(ctx, f.runID, attempt, jobID, 1)
		if err != nil || outcome != persistence.MatchingDeliveryClaimed {
			t.Fatalf("claim matching job %d: outcome=%v err=%v", jobID, outcome, err)
		}
		return claim
	}
	consume := func(jobID int64, claim persistence.MatchingDeliveryClaim, want bool) {
		t.Helper()
		consumed, err := f.repository.ConsumePendingMatchingDelivery(ctx, f.runID, attempt, jobID, claim)
		if err != nil || consumed != want {
			t.Fatalf("consume matching job %d: consumed=%t want=%t err=%v", jobID, consumed, want, err)
		}
	}

	// Hold the dispatcher's River row without committing its transition to
	// running. Settlement must not wait on it or insert another delivery.
	dispatch, err := f.db.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dispatch.Rollback() }()
	if _, err := dispatch.ExecContext(ctx, `UPDATE river_job SET state='running', attempt=1, attempted_at=now() WHERE id=$1`, f.jobID); err != nil {
		t.Fatal(err)
	}
	settle(0, 1)
	if err := dispatch.Commit(); err != nil {
		t.Fatal(err)
	}
	active := claim(f.jobID)

	// A scheduled deadline with the same args and an available job from a
	// superseded operation attempt are not eligible to cover a provider wake.
	for _, stale := range []bool{false, true} {
		opts, jobAttempt := &river.InsertOpts{ScheduledAt: time.Now().Add(time.Hour)}, attempt
		if stale {
			opts, jobAttempt = nil, attempt-1
		}
		job, err := client.Insert(ctx, persistence.MatchingEvaluationWakeArgs{OperationID: f.runID}, opts)
		if err != nil {
			t.Fatal(err)
		}
		exec(`INSERT INTO matching_delivery(run_id,river_job_id,operation_attempt) VALUES (?,?,?)`, f.runID, job.Job.ID, jobAttempt)
	}
	settle(1, 4) // The running delivery needs a queued successor.
	settle(2, 4) // Another settlement can reuse that successor while the owner runs.
	consume(f.jobID, active, true)
	settle(3, 4) // The last header can reuse the same successor after the owner parks.

	var successor int64
	if err := f.db.NewRaw(`SELECT job.id FROM matching_delivery delivery JOIN river_job job ON job.id=delivery.river_job_id
		WHERE delivery.run_id=? AND delivery.operation_attempt=? AND delivery.consumed_at IS NULL
			AND job.state='available' AND job.kind='matching_evaluation_v1' AND job.queue=?
			AND job.args=jsonb_build_object('operation_id',?::text)`,
		f.runID, attempt, persistence.MatchingLocalQueue, f.runID.String()).Scan(ctx, &successor); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE river_job SET state='running', attempt=1, attempted_at=now() WHERE id=?`, successor)
	consume(successor, claim(successor), false) // The final settlement is visible; do not park again.
}
