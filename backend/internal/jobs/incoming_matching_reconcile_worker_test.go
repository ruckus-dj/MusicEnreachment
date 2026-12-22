package jobs

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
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
	for _, test := range []struct {
		name       string
		conflict   error
		released   bool
		releaseErr error
	}{
		{name: "grouping conflict", conflict: persistence.ErrIncomingGroupingConflict, released: true},
		{name: "match conflict", conflict: persistence.ErrIncomingMatchConflict, released: true},
		{name: "proven grouping invalidation", conflict: persistence.ErrIncomingMatchingGroupingDirty, released: true},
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
				if !errors.As(safeErr, &snooze) || snooze.Duration != 6*time.Second ||
					facts.Reason != "inputs_changed" || facts.Impact != deliverydiagnostic.ImpactDeferred {
					t.Fatalf("Work error = %v, facts = %+v; want short inputs_changed snooze", safeErr, facts)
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
