package jobs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type reconcileWorkerRepositoryFake struct {
	epoch      int64
	outcome    persistence.IncomingMatchingReconciliationClaimOutcome
	claimedID  uuid.UUID
	claimedJob int64
	claimedTry int
	completed  []any
	released   []any
	completeOK bool
	releaseOK  bool
	releaseErr error
}

func (fake *reconcileWorkerRepositoryFake) ClaimIncomingMatchingReconciliationDeliveryWithOutcome(_ context.Context, eventID uuid.UUID, jobID int64, attempt int) (int64, persistence.IncomingMatchingReconciliationClaimOutcome, error) {
	fake.claimedID, fake.claimedJob, fake.claimedTry = eventID, jobID, attempt
	return fake.epoch, fake.outcome, nil
}

func (fake *reconcileWorkerRepositoryFake) ReleaseIncomingMatchingReconciliationClaim(_ context.Context, eventID uuid.UUID, jobID int64, attempt int, epoch int64) (bool, error) {
	fake.released = []any{eventID, jobID, attempt, epoch}
	return fake.releaseOK, fake.releaseErr
}

func (fake *reconcileWorkerRepositoryFake) MarkIncomingMatchingReconciliationComplete(_ context.Context, eventID uuid.UUID, jobID int64, attempt int, epoch int64) (bool, error) {
	fake.completed = []any{eventID, jobID, attempt, epoch}
	return fake.completeOK, nil
}

type reconcileWorkerConsumerFake struct {
	err        error
	deliveries []service.IncomingMatchingReconcileDelivery
}

func (fake *reconcileWorkerConsumerFake) ReconcileCurrent(_ context.Context, delivery service.IncomingMatchingReconcileDelivery) error {
	fake.deliveries = append(fake.deliveries, delivery)
	return fake.err
}

func reconcileWorkerTestJob(id uuid.UUID, jobID int64, attempt int) *river.Job[persistence.IncomingMatchingReconcileJobArgs] {
	return &river.Job[persistence.IncomingMatchingReconcileJobArgs]{
		JobRow: &rivertype.JobRow{ID: jobID, Attempt: attempt},
		Args:   persistence.IncomingMatchingReconcileJobArgs{EventID: id},
	}
}

func TestIncomingMatchingReconcileWorkerBusyAndStaleClaims(t *testing.T) {
	eventID := uuid.New()
	for _, test := range []struct {
		name    string
		outcome persistence.IncomingMatchingReconciliationClaimOutcome
		wantErr bool
	}{
		{name: "busy snoozes", outcome: persistence.IncomingMatchingReconciliationBusy, wantErr: true},
		{name: "stale no-op", outcome: persistence.IncomingMatchingReconciliationNotClaimed},
	} {
		t.Run(test.name, func(t *testing.T) {
			repository := &reconcileWorkerRepositoryFake{outcome: test.outcome}
			consumer := &reconcileWorkerConsumerFake{}
			err := NewIncomingMatchingReconcileWorker(repository, consumer).Work(context.Background(), reconcileWorkerTestJob(eventID, 19, 2))
			if (err != nil) != test.wantErr {
				t.Fatalf("Work error = %v, want error %t", err, test.wantErr)
			}
			if len(consumer.deliveries) != 0 || len(repository.completed) != 0 || len(repository.released) != 0 {
				t.Fatalf("non-claimed delivery did work: consumer=%v completed=%v released=%v", consumer.deliveries, repository.completed, repository.released)
			}
		})
	}
}

func TestIncomingMatchingReconcileWorkerDeferredErrorAndSuccessFences(t *testing.T) {
	ctx := context.Background()
	eventID := uuid.New()
	const jobID, attempt, epoch = int64(47), 3, int64(11)
	delivery := []any{eventID, jobID, attempt, epoch}

	t.Run("deferred releases then snoozes", func(t *testing.T) {
		repository := &reconcileWorkerRepositoryFake{epoch: epoch, outcome: persistence.IncomingMatchingReconciliationClaimed, releaseOK: true}
		consumer := &reconcileWorkerConsumerFake{err: service.ErrIncomingMatchingReconciliationDeferred}
		err := NewIncomingMatchingReconcileWorker(repository, consumer).Work(ctx, reconcileWorkerTestJob(eventID, jobID, attempt))
		var snooze *river.JobSnoozeError
		if !errors.As(err, &snooze) || snooze.Duration != time.Minute {
			t.Fatalf("Work error = %v, want one-minute snooze", err)
		}
		if !equalReconcileWorkerFence(repository.released, delivery) || len(repository.completed) != 0 {
			t.Fatalf("deferred delivery fence mismatch: released=%v completed=%v", repository.released, repository.completed)
		}
	})

	t.Run("consumer error releases owned claim", func(t *testing.T) {
		repository := &reconcileWorkerRepositoryFake{epoch: epoch, outcome: persistence.IncomingMatchingReconciliationClaimed, releaseOK: true}
		consumer := &reconcileWorkerConsumerFake{err: errors.New("consumer failed")}
		err := NewIncomingMatchingReconcileWorker(repository, consumer).Work(ctx, reconcileWorkerTestJob(eventID, jobID, attempt))
		if !errors.Is(err, consumer.err) || !equalReconcileWorkerFence(repository.released, delivery) || len(repository.completed) != 0 {
			t.Fatalf("Work error=%v released=%v completed=%v", err, repository.released, repository.completed)
		}
	})

	t.Run("success completes exact attempt epoch", func(t *testing.T) {
		repository := &reconcileWorkerRepositoryFake{epoch: epoch, outcome: persistence.IncomingMatchingReconciliationClaimed, completeOK: true}
		consumer := &reconcileWorkerConsumerFake{}
		if err := NewIncomingMatchingReconcileWorker(repository, consumer).Work(ctx, reconcileWorkerTestJob(eventID, jobID, attempt)); err != nil {
			t.Fatal(err)
		}
		if !equalReconcileWorkerFence(repository.completed, delivery) || len(repository.released) != 0 {
			t.Fatalf("successful delivery fence mismatch: completed=%v released=%v", repository.completed, repository.released)
		}
		if len(consumer.deliveries) != 1 || consumer.deliveries[0] != (service.IncomingMatchingReconcileDelivery{EventID: eventID, RiverJobID: jobID, RiverAttempt: attempt, Epoch: epoch}) {
			t.Fatalf("consumer deliveries = %#v", consumer.deliveries)
		}
	})
}

func TestIncomingMatchingReconcileWorkerChangedInputs(t *testing.T) {
	t.Parallel()
	eventID := uuid.New()
	const jobID, attempt, epoch = int64(47), 3, int64(11)
	releaseErr := errors.New("release unavailable")
	groupRevision := func(comparison string) error {
		return deliverydiagnostic.GroupingRevisionChange(t.Context(), persistence.ErrIncomingGroupingInvalidated, 7, 8, comparison)
	}
	admission := persistence.ErrIncomingMatchingAdmissionInputsChanged
	generation := deliverydiagnostic.GenerationChange(t.Context(), admission, 3, 4)
	if !errors.Is(generation, admission) || deliverydiagnostic.HasInputChange(generation) {
		t.Fatal("request supersession must preserve the admission conflict without proving input drift")
	}
	groupChange := deliverydiagnostic.InputChange(t.Context(), admission, "group_revision", true, true, true)
	for _, test := range []struct {
		name       string
		conflict   error
		released   bool
		releaseErr error
		reason     string
	}{
		{name: "grouping conflict", conflict: persistence.ErrIncomingGroupingConflict, released: true, reason: "reason_unknown"},
		{name: "match conflict", conflict: persistence.ErrIncomingMatchConflict, released: true, reason: "reason_unknown"},
		{name: "grouping invalidated", conflict: persistence.ErrIncomingGroupingInvalidated, released: true, reason: "reason_unknown"},
		{name: "dirty grouping", conflict: persistence.ErrIncomingMatchingGroupingDirty, released: true, reason: "reason_unknown"},
		{name: "admission changed", conflict: persistence.ErrIncomingMatchingAdmissionInputsChanged, released: true, reason: "reason_unknown"},
		{name: "group revision significant", conflict: groupRevision("significant"), released: true, reason: "inputs_changed"},
		{name: "group revision equal", conflict: groupRevision("equal"), released: true, reason: "reason_unknown"},
		{name: "group revision incidental", conflict: groupRevision("incidental"), released: true, reason: "reason_unknown"},
		{name: "group revision unconfirmed", conflict: groupRevision("unconfirmed"), released: true, reason: "reason_unknown"},
		{name: "group revision empty", conflict: groupRevision(""), released: true, reason: "reason_unknown"},
		{name: "group revision unknown", conflict: groupRevision("unknown"), released: true, reason: "reason_unknown"},
		{name: "request generation pair", conflict: generation, released: true, reason: "reason_unknown"},
		{name: "evaluation token only", conflict: deliverydiagnostic.InputChange(t.Context(), admission, "evaluation_revision", true, true, true), released: true, reason: "reason_unknown"},
		{name: "evaluation and group change", conflict: deliverydiagnostic.InputChange(t.Context(), groupChange, "evaluation_revision", true, true, true), released: true, reason: "inputs_changed"},
		{name: "search busy", conflict: errors.Join(service.ErrIncomingMatchingReconciliationDeferred, service.ErrIncomingMatchingSearchBusy), released: true, reason: "resource_busy"},
		{name: "secondary catalog busy", conflict: persistence.ErrSecondaryCatalogBusy, released: true, reason: "resource_busy"},
		{name: "SQL priority", conflict: errors.Join(persistence.ErrIncomingMatchConflict, &pgconn.PgError{Code: "40001"}), released: true, reason: "database_contention"},
		{name: "SQL before busy", conflict: deliverydiagnostic.WithFacts(service.ErrIncomingMatchingSearchBusy,
			deliverydiagnostic.Facts{Reason: "database_contention", SQLState: "40001"}), released: true, reason: "database_contention"},
		{name: "claim lost", conflict: persistence.ErrIncomingGroupingConflict},
		{name: "release failed", conflict: persistence.ErrIncomingMatchConflict, releaseErr: releaseErr},
	} {
		t.Run(test.name, func(t *testing.T) {
			repository := &reconcileWorkerRepositoryFake{
				epoch: epoch, outcome: persistence.IncomingMatchingReconciliationClaimed,
				releaseOK: test.released, releaseErr: test.releaseErr,
			}
			consumer := &reconcileWorkerConsumerFake{err: fmt.Errorf("reconcile current: %w", test.conflict)}
			err := NewIncomingMatchingReconcileWorker(repository, consumer).Work(t.Context(), reconcileWorkerTestJob(eventID, jobID, attempt))
			if !equalReconcileWorkerFence(repository.released, []any{eventID, jobID, attempt, epoch}) || len(repository.completed) != 0 {
				t.Fatalf("changed-input delivery fence mismatch: released=%v completed=%v", repository.released, repository.completed)
			}
			facts, safeErr := safeDeliveryError(t.Context(), err)
			var snooze *river.JobSnoozeError
			switch {
			case test.releaseErr != nil:
				if !errors.Is(safeErr, test.releaseErr) || errors.As(safeErr, &snooze) || facts.Impact != deliverydiagnostic.ImpactFailed {
					t.Fatalf("release failure = %v, facts = %+v; want failed release, not snooze", err, facts)
				}
			case !test.released:
				if safeErr != nil {
					t.Fatalf("stale claim returned %v, want no-op", safeErr)
				}
			default:
				impact := deliverydiagnostic.ImpactDeferred
				if test.reason == "database_contention" && facts.SQLState != "40001" {
					t.Fatalf("lost SQLSTATE: %+v", facts)
				}
				if test.reason == "resource_busy" {
					impact = deliverydiagnostic.ImpactWaiting
				}
				delay := 6 * time.Second
				if test.conflict == persistence.ErrSecondaryCatalogBusy {
					delay = time.Second
				}
				if !errors.As(safeErr, &snooze) || snooze.Duration != delay ||
					facts.Reason != test.reason || facts.Impact != impact {
					t.Fatalf("Work error = %v, facts = %+v; want short %s snooze", safeErr, facts, test.reason)
				}
				var logs bytes.Buffer
				logger := slog.New(slog.NewJSONHandler(&logs, nil))
				job := reconcileWorkerTestJob(eventID, jobID, attempt)
				stamp := deliverydiagnostic.ExecutionStamp{JobID: jobID, Attempt: attempt, AttemptedAt: time.Unix(100, 1)}
				job.AttemptedAt = &stamp.AttemptedAt
				logged := diagnoseDelivery(logger, nil)(t.Context(), job.JobRow, func(context.Context) error { return err })
				if !errors.As(logged, &snooze) || snooze.Duration != delay {
					t.Fatalf("middleware changed snooze: %v", logged)
				}
				if !strings.Contains(logs.String(), `"diagnostic_ref":"`+stamp.Reference()+`"`) ||
					!strings.Contains(logs.String(), `"reason":"`+test.reason+`"`) || strings.Contains(logs.String(), "reconcile current:") {
					t.Fatalf("unexpected execution log: %s", logs.String())
				}
			}
		})
	}
	t.Run("coalesced", func(t *testing.T) {
		repository := &reconcileWorkerRepositoryFake{epoch: epoch, outcome: persistence.IncomingMatchingReconciliationClaimed}
		consumer := &reconcileWorkerConsumerFake{err: service.ErrIncomingMatchingDeliverySettled}
		err := NewIncomingMatchingReconcileWorker(repository, consumer).Work(t.Context(), reconcileWorkerTestJob(eventID, jobID, attempt))
		if err != nil || len(repository.released) != 0 || len(repository.completed) != 0 {
			t.Fatalf("coalesced delivery should not release or complete again: err=%v released=%v completed=%v", err, repository.released, repository.completed)
		}
	})
}

func equalReconcileWorkerFence(actual, expected []any) bool {
	if len(actual) != len(expected) {
		return false
	}
	for index := range expected {
		if actual[index] != expected[index] {
			return false
		}
	}
	return true
}
