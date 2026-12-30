package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

func TestPublicationRetryReportsStaleInputs(t *testing.T) {
	t.Parallel()

	cause := fmt.Errorf("revalidate publication candidate: %w", persistence.ErrPublicationAdmissionConflict)
	for _, tt := range []struct {
		err  error
		want string
	}{
		{cause, "reason_unknown"},
		{persistence.ErrPublicationAdmissionInputsChanged, "reason_unknown"},
		{deliverydiagnostic.InputChange(t.Context(), persistence.ErrPublicationAdmissionInputsChanged, "output_epoch", true, true, true), "inputs_changed"},
		{deliverydiagnostic.InputChange(t.Context(), persistence.ErrPublicationAdmissionInputsChanged, "output_epoch", true, true, false), "reason_unknown"},
		{deliverydiagnostic.InputChange(t.Context(), persistence.ErrPublicationAdmissionInputsChanged, "private", true, true, true), "reason_unknown"},
		{deliverydiagnostic.WithFacts(cause, deliverydiagnostic.Facts{Reason: "inputs_changed", SQLState: "40001"}), "database_contention"},
		{persistence.ErrAutomaticAlbumInvalidLookup, "invalid_input"},
		{persistence.ErrPublicationAdmissionBusy, "resource_busy"},
		{errors.Join(errors.New("read recheck"), cause), "reason_unknown"},
		{errors.Join(persistence.ErrPublicationAlbumDeliveryStale, cause), "reason_unknown"},
		{errors.Join(persistence.ErrPublicationProjectionBusy, cause), "database_contention"},
		{errors.Join(persistence.ErrPublicationAdmissionInputsChanged, &pgconn.PgError{Code: "40001"}), "database_contention"},
	} {
		facts, safeErr := safeDeliveryError(t.Context(), fmt.Errorf("private: %w", tt.err))
		if facts.Reason != tt.want || !errors.Is(safeErr, persistence.ErrPublicationAdmissionConflict) ||
			safeErr.Error() != "delivery:"+tt.want {
			t.Fatalf("retry diagnostic = (%q, %v), want a safe %s reason", facts.Reason, safeErr, tt.want)
		}
	}

	for _, stale := range []error{persistence.ErrSourceAnalysisStale, service.ErrSourceAnalysisInputChanged} {
		if facts := describeDeliveryCause(stale); facts.Reason != "reason_unknown" {
			t.Fatalf("unproven source change: %+v", facts)
		}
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
	facts, _ := safeDeliveryError(t.Context(), errors.New(cause.Error()))
	if facts.Reason != "reason_unknown" {
		t.Fatalf("untyped retry reason = %q, want reason_unknown", facts.Reason)
	}
}

type albumRetryCase struct {
	cause  error
	reason string
	state  string
	snooze time.Duration
}

// Drive the same River job twice. A snooze returns the attempt number to River.
func exerciseAlbumRetry(t *testing.T, row *rivertype.JobRow, retry albumRetryCase, work func(context.Context) error, redeliver func()) {
	t.Helper()
	start := time.Unix(100, 0).UTC()
	row.AttemptedAt = &start
	first := deliverydiagnostic.ExecutionStamp{JobID: row.ID, Attempt: row.Attempt, AttemptedAt: start}
	outputs := 0
	store := operationDiagnosticStoreFuncs{output: func(stamp deliverydiagnostic.ExecutionStamp, output deliverydiagnostic.DeliveryOutput) {
		outputs++
		if stamp != first || output.Reason != retry.reason || output.SQLState != retry.state || output.Failed || output.Cancelled {
			t.Fatalf("retry output for %+v = %+v, want %+v for %+v", stamp, output, retry, first)
		}
	}}
	run := diagnoseDelivery(slog.New(slog.DiscardHandler), store)
	err := run(t.Context(), row, work)
	var snooze *river.JobSnoozeError
	if retry.snooze > 0 {
		if !errors.As(err, &snooze) || snooze.Duration != retry.snooze {
			t.Fatalf("expected %v snooze, got %v", retry.snooze, err)
		}
	} else {
		if !errors.Is(err, retry.cause) || err.Error() != "delivery:"+retry.reason {
			t.Fatalf("expected ordinary retry, got %v", err)
		}
		row.Attempt++
	}
	redeliver()
	next := start.Add(max(retry.snooze, time.Second))
	row.AttemptedAt = &next
	err = run(t.Context(), row, func(ctx context.Context) error {
		stamp, ok := deliverydiagnostic.ExecutionStampFromContext(ctx)
		if !ok || stamp.JobID != first.JobID || stamp.Attempt != row.Attempt || stamp.AttemptedAt != next || stamp.Reference() == first.Reference() {
			t.Fatalf("redelivery stamp = %+v after %+v", stamp, first)
		}
		return work(ctx)
	})
	if err != nil || outputs != 1 {
		t.Fatalf("redelivery = %v, retry outputs = %d", err, outputs)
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
