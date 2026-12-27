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

	// A snooze can reuse the attempt number. Only the actual start time
	// distinguishes the dispatcher or position log from the next execution.
	start := time.Unix(100, 0)
	next := start.Add(time.Second)
	for _, at := range []*time.Time{&start, &next, nil, new(time.Time)} {
		execution := persistence.AutomaticAlbumJobExecution{ID: 73, Attempt: 2, AttemptedAt: at}
		fields := map[string]string{}
		for _, attr := range service.AutomaticAlbumConflictAttributes(execution, cause) {
			fields[attr.Key] = attr.Value.String()
		}
		if fields["reason"] != "unattributed_admission_conflict" {
			t.Fatalf("unproven admission change: %v", fields)
		}
		if at == nil || at.IsZero() {
			if _, ok := fields["diagnostic_ref"]; ok || fields["attempted_at"] != "" {
				t.Fatalf("invented execution identity: %v", fields)
			}
			continue
		}
		stamp := deliverydiagnostic.ExecutionStamp{JobID: 73, Attempt: 2, AttemptedAt: *at}
		if fields["diagnostic_ref"] != stamp.Reference() {
			t.Fatalf("conflict reference for %+v: %v", stamp, fields)
		}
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

func TestPublicationContentionSnoozeReasons(t *testing.T) {
	t.Parallel()

	const delay = 3 * time.Second
	for _, tt := range []struct {
		name string
		err  error
		want string
	}{
		{"position", snoozeDelivery(delay, service.ErrAutomaticAlbumCurrentPositionBusy), "album_position_busy"},
		{"quota lock", errors.Join(service.ErrPublicationStagingQuotaLocked, service.ErrPublicationStagingBusy, river.JobSnooze(delay)), "publication_staging_quota_locked"},
		{"staging full", errors.Join(service.ErrPublicationStagingBusy, river.JobSnooze(delay)), "publication_staging_capacity_full"},
		{"writer lease", errors.Join(service.ErrPublicationStagingWriterBusy, service.ErrPublicationStagingBusy, river.JobSnooze(delay)), "publication_staging_writer_busy"},
		{"unrelated busy", snoozeDelivery(delay, persistence.ErrPreparedPublicationInstallPending), "resource_busy"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			facts, err := safeDeliveryError(t.Context(), tt.err)
			if facts.Reason != tt.want || facts.Impact != deliverydiagnostic.ImpactWaiting ||
				facts.RetryCondition != deliverydiagnostic.RetryResourceAvailable || facts.NextStep != deliverydiagnostic.NextWait {
				t.Errorf("unexpected diagnostic: %+v", facts)
			}
			var snooze *river.JobSnoozeError
			if !errors.As(err, &snooze) || snooze.Duration != delay {
				t.Errorf("snooze duration changed: %v", err)
			}
		})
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
