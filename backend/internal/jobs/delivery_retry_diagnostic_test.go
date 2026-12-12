package jobs

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

func TestPublicationRetryReportsStaleInputs(t *testing.T) {
	t.Parallel()

	cause := fmt.Errorf("revalidate publication candidate: %w", persistence.ErrPublicationAdmissionConflict)
	facts, safeErr := safeDeliveryError(t.Context(), cause)
	if facts.Reason != "inputs_changed" || safeErr == nil || safeErr.Error() != "delivery:inputs_changed" {
		t.Fatalf("retry diagnostic = (%q, %v), want a safe inputs_changed reason", facts.Reason, safeErr)
	}

	// Do not invent a cause for legacy or unexpected errors without a typed reason.
	facts, _ = safeDeliveryError(t.Context(), errors.New(cause.Error()))
	if facts.Reason != "reason_unknown" {
		t.Fatalf("untyped retry reason = %q, want reason_unknown", facts.Reason)
	}

	busy := errors.Join(persistence.ErrPublicationAdmissionConflict, persistence.ErrPublicationProjectionBusy)
	facts, _ = safeDeliveryError(t.Context(), busy)
	if facts.Reason != "database_contention" {
		t.Fatalf("contended projection retry reason = %q, want database_contention", facts.Reason)
	}
}

func TestDeliveryCleanupPreservesRiverControl(t *testing.T) {
	t.Parallel()

	cause := errors.New("private body")
	primary := deliverydiagnostic.WithFacts(cause, deliverydiagnostic.Facts{
		Stage: deliverydiagnostic.StageProcessingResponse, HTTPStatus: 206,
	})
	for _, control := range []error{river.JobSnooze(time.Second), river.JobCancel(cause), context.Canceled} {
		facts, safeErr := safeDeliveryError(t.Context(), deliverydiagnostic.WithCleanup(primary, control))
		if !errors.Is(safeErr, control) {
			t.Errorf("River control %T was lost: %v", control, safeErr)
		}
		if facts.Stage != deliverydiagnostic.StageProcessingResponse || facts.HTTPStatus != 206 || facts.Cleanup == nil {
			t.Errorf("diagnostic for %T = %+v", control, facts)
		}
	}
}

func TestDeliveryWaitRequiresConfirmedDeferral(t *testing.T) {
	t.Parallel()

	cause := service.ErrProviderArtworkPending
	wait, _ := safeDeliveryError(t.Context(), snoozeDelivery(time.Second, cause))
	if wait.Reason != "dependency_pending" ||
		wait.Impact != deliverydiagnostic.ImpactWaiting || wait.RetryCondition != deliverydiagnostic.RetryDependencyReady {
		t.Errorf("unexpected wait diagnostic: %+v", wait)
	}
	failed, _ := safeDeliveryError(t.Context(), cause)
	if failed.Reason != wait.Reason || failed.Impact != deliverydiagnostic.ImpactFailed || failed.RetryCondition != "" {
		t.Errorf("unexpected error diagnostic: %+v", failed)
	}
}

func TestSnoozeDoesNotReclassifyUnknownPrimaryFromCleanup(t *testing.T) {
	t.Parallel()

	cause := deliverydiagnostic.WithCleanup(errors.New("private primary"), service.ErrProviderArtworkPending)
	facts, _ := safeDeliveryError(t.Context(), snoozeDelivery(time.Second, cause))
	if facts.Reason != "reason_unknown" || facts.Impact != deliverydiagnostic.ImpactDeferred ||
		facts.Cleanup == nil || facts.Cleanup.Reason != "dependency_pending" {
		t.Fatalf("cleanup masked the snooze cause: %+v", facts)
	}
}
