//go:build integration

package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
)

func TestPublicationSourceCleanupFailureCommitsDiagnosticWithOperationPostgreSQL(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, stage string
		native      PublicationSourceCleanupNativeOutcome
		nativeErr   error
		facts       deliverydiagnostic.Facts
	}{
		{
			name: "unstarted retirement", stage: "finished",
			facts: deliverydiagnostic.Facts{Reason: "inputs_changed", Stage: deliverydiagnostic.StageReadingState,
				Action: deliverydiagnostic.ActionRemoveSourceFile, Role: deliverydiagnostic.RoleSourceFile, NextStep: deliverydiagnostic.NextCheckInputs},
		},
		{
			name: "recovery required", stage: "cleanup_recovery_required", native: PublicationSourceCleanupNativeUnresolved,
			nativeErr: errors.New("native removal failed"),
			facts: deliverydiagnostic.Facts{Reason: "filesystem_error", Stage: deliverydiagnostic.StageCleaningUp,
				Action: deliverydiagnostic.ActionRemoveSourceFile, Role: deliverydiagnostic.RoleSourceFile, OSCode: 13},
		},
		{
			name: "first leaf missing", stage: "finished", native: PublicationSourceCleanupNativeMissingLeaf, nativeErr: os.ErrNotExist,
			facts: deliverydiagnostic.Facts{Reason: "inputs_changed", Stage: deliverydiagnostic.StageCleaningUp,
				Action: deliverydiagnostic.ActionRemoveSourceFile, Role: deliverydiagnostic.RoleSourceFile, NextStep: deliverydiagnostic.NextCheckInputs},
		},
		{
			name: "first leaf changed", stage: "finished", native: PublicationSourceCleanupNativeNotRemoved, nativeErr: sourcefs.ErrSourceChanged,
			facts: deliverydiagnostic.Facts{Reason: "inputs_changed", Stage: deliverydiagnostic.StageCleaningUp,
				Action: deliverydiagnostic.ActionRemoveSourceFile, Role: deliverydiagnostic.RoleSourceFile, NextStep: deliverydiagnostic.NextCheckInputs},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, fixture, repo, guard, operationID, itemID, _ := setupStartedCleanupRemoval(t)
			fail := repo.FailUnstartedPublicationSourceCleanupDelivery
			if tt.native != "" {
				outcome, proof, err := repo.RemovePublicationSourceCleanupItem(ctx, guard, itemID, func(context.Context, PublicationSourceCleanupRemovalRequest) (PublicationSourceCleanupNativeOutcome, error) {
					return tt.native, tt.nativeErr
				})
				known := tt.native != PublicationSourceCleanupNativeUnresolved
				if outcome != PublicationSourceCleanupRemovalBlocked || (proof != nil) != known || !errors.Is(err, tt.nativeErr) {
					t.Fatalf("remove = %q, %v", outcome, err)
				}
				if proof != nil {
					stale := *proof
					stale.start = stale.start.Add(time.Microsecond)
					if got, err := repo.FailPublicationSourceCleanupDelivery(ctx, guard, "stale proof", &stale); err != nil || got != PublicationSourceCleanupFailureBlocked {
						t.Fatalf("wrong start proof settled failure = %q, %v", got, err)
					}
				}
				fail = func(ctx context.Context, guard PublicationSourceCleanupDeliveryGuard, safeError string) (bool, error) {
					want := PublicationSourceCleanupFailureRecoveryRequired
					if known {
						want = PublicationSourceCleanupFailureKnown
					}
					got, err := repo.FailPublicationSourceCleanupDelivery(ctx, guard, safeError, proof)
					return got == want, err
				}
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
				if tt.native != "" {
					var started bool
					if err := fixture.db.NewRaw(`SELECT mutation_started_at IS NOT NULL AND mutation_completed_at IS NULL
						FROM source_cleanup_item WHERE id=? AND state='claimed'`, itemID).Scan(ctx, &started); err != nil || !started {
						t.Fatalf("uncommitted failure removed mutation start: %v, %v", started, err)
					}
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
			var items, owners, claims, markers int
			if err := fixture.db.NewRaw(`SELECT
				(SELECT count(*) FROM source_cleanup_item WHERE operation_id=?),
				(SELECT count(*) FROM source_cleanup_owner WHERE operation_id=?),
				(SELECT count(*) FROM publication_execution_claim WHERE operation_id=?),
				(SELECT count(*) FROM source_cleanup_completion)`, operationID, operationID, operationID).Scan(ctx, &items, &owners, &claims, &markers); err != nil {
				t.Fatal(err)
			}
			wantRetained := 0
			if tt.native == PublicationSourceCleanupNativeUnresolved {
				wantRetained = 1
			}
			if items != wantRetained || owners != wantRetained || claims != wantRetained || markers != 0 {
				t.Fatalf("retained items/owners/claims/completions = %d/%d/%d/%d, expected %d/%d/%d/0", items, owners, claims, markers, wantRetained, wantRetained, wantRetained)
			}
		})
	}
}

func TestPublicationSourceCleanupKnownFailureKeepsCompletedPrefixPostgreSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture, repo, variantID := publicationSourceCleanupReadyFixture(t)
	if _, err := fixture.db.NewRaw(`UPDATE track_source SET decision_method='automatic',policy_version='cleanup-remove-v1' WHERE media_variant_id=?`, variantID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	var work SourceAnalysisWork
	if err := fixture.db.NewSelect().Model(&work).Where("id IN (SELECT work_id FROM source_work_variant_identity WHERE media_variant_id=?)", variantID).Scan(ctx); err != nil {
		t.Fatal(err)
	}
	addCleanupRetrySourceCopies(t, ctx, fixture, work, "missing-second.flac")
	guard, operationID := admitAndClaimSourceCleanup(t, ctx, fixture, repo)
	if started, err := repo.StartPublicationSourceCleanupExecution(ctx, guard); err != nil || !started {
		t.Fatalf("start cleanup = %v, %v", started, err)
	}
	var owners []SourceCleanupOwner
	if err := fixture.db.NewSelect().Model(&owners).Where("operation_id=?", operationID).Order("item_id ASC").Scan(ctx); err != nil || len(owners) != 2 {
		t.Fatalf("load cleanup owners = %d, %v", len(owners), err)
	}
	first, second := owners[0], owners[1]
	if got, proof, err := repo.RemovePublicationSourceCleanupItem(ctx, guard, first.ItemID, successfulPublicationSourceCleanupRemoval); err != nil || proof != nil || got != PublicationSourceCleanupRemovalCompleted {
		t.Fatalf("complete first item = %q, %v", got, err)
	}
	got, proof, err := repo.RemovePublicationSourceCleanupItem(ctx, guard, second.ItemID, func(context.Context, PublicationSourceCleanupRemovalRequest) (PublicationSourceCleanupNativeOutcome, error) {
		return PublicationSourceCleanupNativeMissingLeaf, os.ErrNotExist
	})
	if got != PublicationSourceCleanupRemovalBlocked || proof == nil || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("observe missing second item = %q, %v", got, err)
	}
	if got, err := repo.FailPublicationSourceCleanupDelivery(ctx, guard, "source inputs changed", proof); err != nil || got != PublicationSourceCleanupFailureKnown {
		t.Fatalf("record known failure with completed prefix = %q, %v", got, err)
	}
	var markers []struct {
		WorkID uuid.UUID
		Kind   string
	}
	if err := fixture.db.NewRaw(`SELECT work_id, kind FROM source_cleanup_completion`).Scan(ctx, &markers); err != nil || len(markers) != 1 || markers[0].WorkID != first.WorkID || markers[0].Kind != "native_removed" {
		t.Fatalf("completion evidence = %+v, %v; want only native-removed first item", markers, err)
	}
	var retained int
	if err := fixture.db.NewRaw(`SELECT
		(SELECT count(*) FROM source_cleanup_owner WHERE operation_id=?) +
		(SELECT count(*) FROM source_cleanup_item WHERE operation_id=?) +
		(SELECT count(*) FROM publication_execution_claim WHERE operation_id=?)`, operationID, operationID, operationID).Scan(ctx, &retained); err != nil || retained != 0 {
		t.Fatalf("known failure retained active execution state = %d, %v", retained, err)
	}
}
