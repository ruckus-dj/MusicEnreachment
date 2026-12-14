//go:build integration

package persistence_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/uptrace/bun"
)

type transitionOptimisticHook struct {
	db       *bun.DB
	fence    persistence.ProviderDeliveryFence
	updates  int
	locking  []string
	released bool
	err      error
}

func (h *transitionOptimisticHook) BeforeQuery(ctx context.Context, event *bun.QueryEvent) context.Context {
	q := strings.ToUpper(strings.Join(strings.Fields(event.Query), " "))
	if strings.Contains(q, "SELECT ") && strings.Contains(q, "OPERATION") &&
		(strings.Contains(q, "FOR UPDATE") || strings.Contains(q, "FOR SHARE") ||
			strings.Contains(q, "FOR NO KEY UPDATE") || strings.Contains(q, "FOR KEY SHARE")) {
		h.locking = append(h.locking, event.Query)
	}
	if h.updates == 0 && (strings.Contains(q, `UPDATE "OPERATION"`) || strings.Contains(q, "UPDATE OPERATION ")) {
		h.updates++
		writer, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		h.released, h.err = persistence.NewProviderCacheRepository(h.db).ReleaseMusicBrainzLookupDeliveryForRetry(writer, h.fence)
	}
	return ctx
}

func (*transitionOptimisticHook) AfterQuery(context.Context, *bun.QueryEvent) {}

func transitionDependencyFixture(t *testing.T, f m014Fixture, ticket persistence.ProviderRefreshTicket, fence persistence.ProviderDeliveryFence) uuid.UUID {
	t.Helper()
	parent := uuid.New()
	for _, query := range []struct {
		sql  string
		args []any
	}{
		{`UPDATE operation SET input_snapshot='{"schema_version":1,"ttl_refresh":true}' WHERE id=?`, []any{fence.OperationID}},
		{`INSERT INTO operation(id,kind,state,stage,input_snapshot) VALUES(?,'matching_evaluation_v1','running','waiting_provider','{}')`, []any{parent}},
		{`INSERT INTO matching_run(id,operation_id,plan_admission_key,plan_digest,immutable_plan,
			grouping_revision,grouping_epoch,provider_source_id,provider_configuration_identity,policy_version,state)
			VALUES(?,?,?,?,'{}',1,1,?,'m014','test','waiting_provider')`, []any{parent, parent, parent.String(), make([]byte, 32), f.source.ID}},
		{`INSERT INTO matching_provider_dependency(parent_run_id,request_id,cache_key) VALUES(?,?,?)`, []any{parent, fence.OperationID, ticket.CacheKey}},
	} {
		if _, err := f.db.ExecContext(t.Context(), query.sql, query.args...); err != nil {
			t.Fatal(err)
		}
	}
	return parent
}

func assertTransitionUnsettled(t *testing.T, f m014Fixture, fence persistence.ProviderDeliveryFence, parent uuid.UUID, epoch int64) {
	t.Helper()
	var intact bool
	err := f.db.NewRaw(`SELECT o.state='running' AND o.provider_execution_epoch=? AND o.finished_at IS NULL
		AND d.terminal_outcome IS NULL AND d.settled_at IS NULL AND r.provider_wake_generation=0
		AND NOT EXISTS (SELECT 1 FROM provider_musicbrainz_ttl_cooldown WHERE provider_source_id=?)
		FROM operation o JOIN matching_provider_dependency d ON d.request_id=o.id
		JOIN matching_run r ON r.id=d.parent_run_id WHERE o.id=? AND r.id=?`,
		epoch, f.source.ID, fence.OperationID, parent).Scan(t.Context(), &intact)
	if err != nil || !intact {
		t.Fatalf("operation, dependency, wake and cooldown unchanged=%t err=%v", intact, err)
	}
}

func TestProviderTransitionOptimisticConcurrentRelease(t *testing.T) {
	for _, state := range []string{"succeeded", "failed"} {
		t.Run(state, func(t *testing.T) {
			f, ticket, fence := failureDeliveryFixture(t)
			parent := transitionDependencyFixture(t, f, ticket, fence)
			hook := &transitionOptimisticHook{db: f.db, fence: fence}
			changed, err := persistence.NewSetupManagerRepository(f.db.WithQueryHook(hook)).TransitionProviderOperationForDelivery(
				t.Context(), fence.OperationID, fence.Attempt, fence.RiverJobID, fence.ExecutionEpoch, func(op *persistence.Operation) error {
					now := time.Now().UTC()
					op.State, op.FinishedAt = state, &now
					if state == "failed" {
						message := "lookup failed"
						op.SafeError = &message
					}
					return nil
				})
			if len(hook.locking) != 0 {
				t.Errorf("locking operation reads: %v", hook.locking)
			}
			if hook.updates != 1 || hook.err != nil || !hook.released {
				t.Errorf("independent release before update: updates=%d released=%t err=%v", hook.updates, hook.released, hook.err)
			}
			if changed || err != nil {
				t.Errorf("stale transition changed operation: err=%v", err)
			}
			wantEpoch := fence.ExecutionEpoch
			if hook.released {
				wantEpoch++
			}
			assertTransitionUnsettled(t, f, fence, parent, wantEpoch)
		})
	}
}

func TestProviderTransitionExactRiverExecution(t *testing.T) {
	for _, mutation := range []string{"restart", "arguments", "rollback"} {
		t.Run(mutation, func(t *testing.T) {
			t.Parallel()
			f, ticket, fence := failureDeliveryFixture(t)
			parent := transitionDependencyFixture(t, f, ticket, fence)
			ctx := t.Context()
			if _, err := f.db.ExecContext(ctx, `UPDATE matching_run SET quiesced_at=now() WHERE id=?`, parent); err != nil {
				t.Fatal(err)
			}
			stamp := deliverydiagnostic.ExecutionStamp{JobID: fence.RiverJobID, Attempt: 2}
			if err := f.db.NewRaw(`INSERT INTO river_job(id,kind,queue,args,state,attempt,attempted_at)
				VALUES (?,'musicbrainz_ttl_fetch_v1','provider-musicbrainz',jsonb_build_object('operation_id',?::text),
					'running',?,now()) RETURNING attempted_at`, stamp.JobID, fence.OperationID, stamp.Attempt).
				Scan(ctx, &stamp.AttemptedAt); err != nil {
				t.Fatal(err)
			}
			repo := persistence.NewSetupManagerRepository(f.db)
			changed, err := repo.TransitionProviderOperationForDelivery(deliverydiagnostic.WithExecutionStamp(ctx, stamp),
				fence.OperationID, fence.Attempt, stamp.JobID, fence.ExecutionEpoch, func(op *persistence.Operation) error {
					writer, cancel := context.WithTimeout(ctx, 3*time.Second)
					defer cancel()
					tx, err := f.db.BeginTx(writer, nil)
					if err != nil {
						return err
					}
					defer func() { _ = tx.Rollback() }()
					query := `UPDATE river_job SET attempted_at=attempted_at+interval '1 second' WHERE id=?`
					if mutation == "arguments" {
						query = `UPDATE river_job SET args=args || '{"discography":true}'::jsonb WHERE id=?`
					}
					if _, err := tx.ExecContext(writer, query, stamp.JobID); err != nil {
						return err
					}
					now := time.Now().UTC()
					op.State, op.FinishedAt = "succeeded", &now
					if mutation == "rollback" {
						return tx.Rollback()
					}
					return tx.Commit()
				})
			if mutation == "rollback" {
				if err != nil || !changed {
					t.Fatalf("rolled-back restart: changed=%t err=%v", changed, err)
				}
			} else {
				if changed || err == nil || !strings.Contains(err.Error(), "River execution is no longer current") {
					t.Fatalf("superseded execution: changed=%t err=%v", changed, err)
				}
				assertTransitionUnsettled(t, f, fence, parent, fence.ExecutionEpoch+1)
			}
			var recorded bool
			if err := f.db.NewRaw(`SELECT COALESCE(metadata#>>'{melotrove_provider_transition,state}'='succeeded',false)
				FROM river_job WHERE id=?`, stamp.JobID).Scan(ctx, &recorded); err != nil || recorded != changed {
				t.Fatalf("execution receipt: recorded=%t changed=%t err=%v", recorded, changed, err)
			}
		})
	}
}

func TestProviderTransitionRollbackAllowsSuccess(t *testing.T) {
	f, ticket, fence := failureDeliveryFixture(t)
	parent := transitionDependencyFixture(t, f, ticket, fence)
	repo := persistence.NewSetupManagerRepository(f.db)
	changed, err := repo.TransitionProviderOperationForDelivery(t.Context(), fence.OperationID, fence.Attempt, fence.RiverJobID, fence.ExecutionEpoch, func(op *persistence.Operation) error {
		now := time.Now().UTC()
		op.State, op.FinishedAt = "failed", &now
		message := "lookup failed"
		op.SafeError = &message
		return nil
	})
	if changed || err == nil || !strings.Contains(err.Error(), "requires a River client") {
		t.Fatalf("failed settlement must roll back: changed=%t err=%v", changed, err)
	}
	assertTransitionUnsettled(t, f, fence, parent, fence.ExecutionEpoch)
	// A quiesced parent receives the outcome but needs no River wake.
	if _, err := f.db.ExecContext(t.Context(), `UPDATE matching_run SET quiesced_at=now() WHERE id=?`, parent); err != nil {
		t.Fatal(err)
	}
	changed, err = repo.TransitionProviderOperationForDelivery(t.Context(), fence.OperationID, fence.Attempt, fence.RiverJobID, fence.ExecutionEpoch, func(op *persistence.Operation) error {
		now := time.Now().UTC()
		op.State, op.FinishedAt = "succeeded", &now
		return nil
	})
	if err != nil || !changed {
		t.Fatalf("success after rollback: changed=%t err=%v", changed, err)
	}
	var settled bool
	err = f.db.NewRaw(`SELECT o.state='succeeded' AND d.terminal_outcome='succeeded' AND d.settled_at IS NOT NULL
		FROM operation o JOIN matching_provider_dependency d ON d.request_id=o.id WHERE o.id=? AND d.parent_run_id=?`,
		fence.OperationID, parent).Scan(t.Context(), &settled)
	if err != nil || !settled {
		t.Fatalf("success and dependency settled=%t err=%v", settled, err)
	}
}
