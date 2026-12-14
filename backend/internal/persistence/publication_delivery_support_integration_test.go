//go:build integration

package persistence

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func TestGuardedPublicationDeliveryDiagnosticRejectsRiverStampChangeWhileWaiting(t *testing.T) {
	t.Parallel()
	f := preparePublicationResultFixture(t)
	repository := NewSetupManagerRepository(f.db)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if changed, err := repository.GuardedPublicationDeliveryDiagnostic(ctx, f.guard, "original"); err != nil || !changed {
		t.Fatalf("record original diagnostic = %v, %v; want true, nil", changed, err)
	}

	blocker, pid := beginPublicationNamespaceBlocker(t, ctx, f.db)
	if _, err := blocker.ExecContext(ctx, `SELECT id FROM operation WHERE id=? FOR UPDATE`, f.guard.OperationID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		changed, err := repository.GuardedPublicationDeliveryDiagnostic(ctx, f.guard, "stale")
		if err == nil && changed {
			err = fmt.Errorf("stale delivery reported a diagnostic change")
		}
		done <- err
	}()
	waitForPublicationNamespaceBlocker(t, ctx, f.db, pid, done)
	if _, err := blocker.ExecContext(ctx, `UPDATE river_job SET attempted_at=COALESCE(attempted_at,now())+interval '1 second' WHERE id=?`, f.guard.RiverJobID); err != nil {
		t.Fatal(err)
	}
	if err := blocker.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var safeError string
	if err := f.db.NewRaw(`SELECT safe_error FROM operation WHERE id=?`, f.guard.OperationID).Scan(ctx, &safeError); err != nil || safeError != "original" {
		t.Fatalf("persisted diagnostic = %q, %v; want original", safeError, err)
	}
}
