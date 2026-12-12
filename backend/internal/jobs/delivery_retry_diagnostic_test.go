package jobs

import (
	"errors"
	"fmt"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestPublicationRetryReportsStaleInputs(t *testing.T) {
	t.Parallel()

	cause := fmt.Errorf("revalidate publication candidate: %w", persistence.ErrPublicationAdmissionConflict)
	reason, safeErr := safeDeliveryError(t.Context(), cause)
	if reason != "inputs_changed" || safeErr == nil || safeErr.Error() != "delivery:inputs_changed" {
		t.Fatalf("retry diagnostic = (%q, %v), want a safe inputs_changed reason", reason, safeErr)
	}

	// Do not invent a cause for legacy or unexpected errors without a typed reason.
	reason, _ = safeDeliveryError(t.Context(), errors.New(cause.Error()))
	if reason != "reason_unknown" {
		t.Fatalf("untyped retry reason = %q, want reason_unknown", reason)
	}

	busy := errors.Join(persistence.ErrPublicationAdmissionConflict, persistence.ErrPublicationProjectionBusy)
	reason, _ = safeDeliveryError(t.Context(), busy)
	if reason != "database_contention" {
		t.Fatalf("contended projection retry reason = %q, want database_contention", reason)
	}
}
