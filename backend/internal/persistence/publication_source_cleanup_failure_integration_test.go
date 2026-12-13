//go:build integration

package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
)

func TestPublicationSourceCleanupFailureCommitsDiagnosticWithOperationPostgreSQL(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, stage string
		recovery    bool
		facts       deliverydiagnostic.Facts
	}{
		{
			name: "unstarted retirement", stage: "finished",
			facts: deliverydiagnostic.Facts{Reason: "inputs_changed", Stage: deliverydiagnostic.StageReadingState,
				Action: deliverydiagnostic.ActionRemoveSourceFile, Role: deliverydiagnostic.RoleSourceFile, NextStep: deliverydiagnostic.NextCheckInputs},
		},
		{
			name: "recovery required", stage: "cleanup_recovery_required", recovery: true,
			facts: deliverydiagnostic.Facts{Reason: "filesystem_error", Stage: deliverydiagnostic.StageCleaningUp,
				Action: deliverydiagnostic.ActionRemoveSourceFile, Role: deliverydiagnostic.RoleSourceFile, OSCode: 13},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, fixture, repo, guard, operationID, itemID, _ := setupStartedCleanupRemoval(t)
			fail := repo.FailUnstartedPublicationSourceCleanupDelivery
			if tt.recovery {
				nativeErr := errors.New("native removal failed")
				outcome, err := repo.RemovePublicationSourceCleanupItem(ctx, guard, itemID, func(context.Context, PublicationSourceCleanupRemovalRequest) error {
					return nativeErr
				})
				if outcome != PublicationSourceCleanupRemovalBlocked || !errors.Is(err, nativeErr) {
					t.Fatalf("remove = %q, %v", outcome, err)
				}
				fail = repo.FailPublicationSourceCleanupDelivery
			}
			stamp := deliverydiagnostic.ExecutionStamp{
				JobID: guard.RiverJobID, Attempt: guard.RiverAttempt, AttemptedAt: time.Now().UTC().Truncate(time.Microsecond),
			}
			if _, err := fixture.db.NewRaw(`UPDATE river_job SET attempted_at=?,queue=? WHERE id=?`,
				stamp.AttemptedAt, MaintenanceQueue, stamp.JobID).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			ctx, reported := deliverydiagnostic.WithOutcome(WithPublicationSourceCleanupFailureFacts(ctx, tt.facts))
			assertUncommitted := func() {
				t.Helper()
				var state string
				if err := fixture.db.NewRaw(`SELECT state FROM operation WHERE id=?`, operationID).Scan(ctx, &state); err != nil || state != "running" {
					t.Fatalf("operation state = %q, %v; want running", state, err)
				}
				var count int
				if err := fixture.db.NewRaw(`SELECT count(*) FROM operation_delivery_diagnostic WHERE operation_id=?`, operationID).Scan(ctx, &count); err != nil || count != 0 {
					t.Fatalf("diagnostic count = %d, %v; want zero", count, err)
				}
				if facts, ok := reported(); ok {
					t.Fatalf("reported uncommitted facts: %+v", facts)
				}
			}

			// A reused River attempt number cannot settle the newer execution.
			stale := stamp
			stale.AttemptedAt = stale.AttemptedAt.Add(-time.Second)
			if changed, err := fail(deliverydiagnostic.WithExecutionStamp(ctx, stale), guard, "safe failure"); changed || !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("stale failure = %v, %v", changed, err)
			}
			assertUncommitted()

			if _, err := fixture.db.ExecContext(ctx, `CREATE FUNCTION reject_cleanup_diagnostic() RETURNS trigger LANGUAGE plpgsql
				AS $$ BEGIN RAISE EXCEPTION 'injected diagnostic commit failure'; END $$;
				CREATE CONSTRAINT TRIGGER reject_cleanup_diagnostic AFTER INSERT ON operation_delivery_diagnostic
				DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION reject_cleanup_diagnostic()`); err != nil {
				t.Fatal(err)
			}
			ctx = deliverydiagnostic.WithExecutionStamp(ctx, stamp)
			if changed, err := fail(ctx, guard, "safe failure"); changed || err == nil || !strings.Contains(err.Error(), "injected diagnostic commit failure") {
				t.Fatalf("failed commit = %v, %v", changed, err)
			}
			assertUncommitted()
			if _, err := fixture.db.ExecContext(ctx, `DROP TRIGGER reject_cleanup_diagnostic ON operation_delivery_diagnostic`); err != nil {
				t.Fatal(err)
			}

			if changed, err := fail(ctx, guard, "safe failure"); !changed || err != nil {
				t.Fatalf("current failure = %v, %v", changed, err)
			}
			var state, stage string
			var encoded []byte
			var actualStamp deliverydiagnostic.ExecutionStamp
			var operationAttempt int
			var businessFailed, terminalFailure bool
			err := fixture.db.DB.QueryRowContext(ctx, `SELECT op.state,op.stage,d.facts,d.river_job_id,d.river_attempt,d.river_attempted_at,
				d.operation_attempt,d.business_failed,d.terminal_failure
				FROM operation op JOIN operation_delivery_diagnostic d ON d.operation_id=op.id WHERE op.id=$1`, operationID).
				Scan(&state, &stage, &encoded, &actualStamp.JobID, &actualStamp.Attempt, &actualStamp.AttemptedAt, &operationAttempt, &businessFailed, &terminalFailure)
			if err != nil || state != "failed" || stage != tt.stage || !businessFailed || !terminalFailure ||
				actualStamp.JobID != stamp.JobID || actualStamp.Attempt != stamp.Attempt || !actualStamp.AttemptedAt.Equal(stamp.AttemptedAt) ||
				operationAttempt != guard.ApplicationAttempt {
				t.Fatalf("terminal slot: operation=%s/%s slot=%+v attempt=%d failed=%t terminal=%t err=%v",
					state, stage, actualStamp, operationAttempt, businessFailed, terminalFailure, err)
			}
			want := tt.facts
			want.Impact = deliverydiagnostic.ImpactFailed
			var saved deliverydiagnostic.Facts
			if err := json.Unmarshal(encoded, &saved); err != nil || saved != want {
				t.Fatalf("saved facts = %s, %v; want %+v", encoded, err, want)
			}
			if facts, ok := reported(); !ok || !deliverydiagnostic.FailureWasPersisted(ctx) || facts != want {
				t.Fatalf("reported facts = %+v, %v; want committed %+v", facts, ok, want)
			}
		})
	}
}
