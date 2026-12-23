package jobs

import (
	"context"
	"errors"
	"fmt"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic/testerrno"
	"github.com/ruckus/MusicEnreachment/backend/internal/filedecision"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type publicationExecutorFunc func(context.Context, uuid.UUID, int64, int) error

func TestPublicationWorkerExtendsOnlyPreparationTimeout(t *testing.T) {
	worker := NewPublicationWorker(nil, nil)
	job := &river.Job[publication.TrackArgs]{JobRow: &rivertype.JobRow{Queue: publication.PreparationQueue}}
	if got := worker.Timeout(job); got != 15*time.Minute {
		t.Fatalf("preparation timeout = %s", got)
	}
	job.Queue = publication.Queue
	if got := worker.Timeout(job); got != 0 {
		t.Fatalf("installer should inherit the client timeout, got %s", got)
	}
}

func (executor publicationExecutorFunc) ExecutePublicationDelivery(ctx context.Context, id uuid.UUID, jobID int64, attempt int) error {
	return executor(ctx, id, jobID, attempt)
}

type publicationPreparationExecutorFunc func(context.Context, uuid.UUID, int64, int) error

func (executor publicationPreparationExecutorFunc) ExecutePublicationDelivery(context.Context, uuid.UUID, int64, int) error {
	return errors.New("unexpected installer delivery")
}

func (executor publicationPreparationExecutorFunc) ExecutePublicationPreparationDelivery(ctx context.Context, id uuid.UUID, jobID int64, attempt int) error {
	return executor(ctx, id, jobID, attempt)
}

func TestPublicationWorkerDispatchesIdentity(t *testing.T) {
	opID := uuid.New()
	started := time.Now().UTC().Truncate(time.Microsecond)
	called := false
	worker := NewPublicationWorker(publicationExecutorFunc(func(ctx context.Context, gotID uuid.UUID, jobID int64, attempt int) error {
		called = true
		if gotID != opID || jobID != 44 || attempt != 2 {
			t.Fatalf("unexpected delivery identity: %s %d %d", gotID, jobID, attempt)
		}
		if stamp, ok := deliverydiagnostic.ExecutionStampFromContext(ctx); !ok || stamp.JobID != jobID ||
			stamp.Attempt != attempt || !stamp.AttemptedAt.Equal(started) {
			t.Fatalf("unexpected execution stamp: %+v", stamp)
		}
		return nil
	}), nil)
	job := publicationWorkerTestJob(opID, 44, 2)
	job.State = rivertype.JobStateRunning
	job.AttemptedAt = &started
	if err := worker.Work(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("executor was not called")
	}
}

func TestPublicationWorkerRejectsRunningJobWithoutTimestamp(t *testing.T) {
	worker := NewPublicationWorker(publicationExecutorFunc(func(context.Context, uuid.UUID, int64, int) error {
		t.Fatal("executor was called without an actual execution stamp")
		return nil
	}), nil)
	job := publicationWorkerTestJob(uuid.New(), 44, 2)
	job.State = rivertype.JobStateRunning
	if err := worker.Work(t.Context(), job); err == nil {
		t.Fatal("running job without attempted_at was accepted")
	}
}

func TestPublicationWorkerDispatchesPreparationQueue(t *testing.T) {
	opID := uuid.New()
	called := false
	worker := NewPublicationWorker(publicationPreparationExecutorFunc(func(_ context.Context, gotID uuid.UUID, jobID int64, attempt int) error {
		called = true
		if gotID != opID || jobID != 44 || attempt != 2 {
			t.Fatalf("unexpected preparation identity: %s %d %d", gotID, jobID, attempt)
		}
		return nil
	}), nil)
	job := publicationWorkerTestJob(opID, 44, 2)
	job.Queue = publication.PreparationQueue
	if err := worker.Work(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("preparation executor was not called")
	}
}

func TestPublicationWorkerRequiresPreparationExecutor(t *testing.T) {
	called := false
	worker := NewPublicationWorker(publicationExecutorFunc(func(context.Context, uuid.UUID, int64, int) error {
		called = true
		return nil
	}), nil)
	job := publicationWorkerTestJob(uuid.New(), 44, 2)
	job.Queue = publication.PreparationQueue
	if err := worker.Work(context.Background(), job); err == nil {
		t.Fatal("Work() error = nil, want unavailable preparation executor")
	}
	if called {
		t.Fatal("installer executor was called for a preparation delivery")
	}
}

func TestPublicationWorkerPassesThroughSnooze(t *testing.T) {
	worker := NewPublicationWorker(publicationPreparationExecutorFunc(func(context.Context, uuid.UUID, int64, int) error {
		return river.JobSnooze(time.Second)
	}), nil)
	job := publicationWorkerTestJob(uuid.New(), 44, 2)
	job.Queue = publication.PreparationQueue
	err := worker.Work(context.Background(), job)
	var snooze *river.JobSnoozeError
	if !errors.As(err, &snooze) || snooze.Duration != time.Second {
		t.Fatalf("Work() error = %v, want the original snooze", err)
	}
	if got := filedecision.KindOf(err); got != filedecision.Wait {
		t.Fatalf("normal snooze decision = %v, want Wait", got)
	}
}

func TestPublicationWorkerCurrentFirstContentionSnooze(t *testing.T) {
	t.Parallel()

	postgres := &pgconn.PgError{Code: "40001"}
	contention := &persistence.CurrentFirstPublicationContentionError{Cause: postgres}
	proof := &service.CurrentFirstPublicationRetryError{Cause: contention}
	for _, tt := range []struct {
		name        string
		executorErr error
		wantsSnooze bool
	}{
		{name: "returned pre-file claim", executorErr: proof, wantsSnooze: true},
		{name: "raw PostgreSQL contention", executorErr: postgres},
		{name: "contention without claim return proof", executorErr: contention},
		{name: "joined errors", executorErr: errors.Join(proof, errors.New("cleanup failed"))},
		{name: "unknown database error", executorErr: &pgconn.PgError{Code: "23505"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			worker := NewPublicationWorker(publicationPreparationExecutorFunc(
				func(context.Context, uuid.UUID, int64, int) error { return tt.executorErr },
			), nil)
			job := publicationWorkerTestJob(uuid.New(), 44, 2)
			job.Queue = publication.PreparationQueue
			err := worker.Work(t.Context(), job)

			var snooze *river.JobSnoozeError
			if got := errors.As(err, &snooze); got != tt.wantsSnooze {
				t.Fatalf("Work() error = %v; snooze = %t, want %t", err, got, tt.wantsSnooze)
			}
			if !tt.wantsSnooze {
				if !errors.Is(err, tt.executorErr) {
					t.Fatalf("Work() error = %v; lost %v", err, tt.executorErr)
				}
				return
			}
			if snooze.Duration < time.Second || snooze.Duration >= 2*time.Second {
				t.Errorf("snooze = %v, want [1s, 2s)", snooze.Duration)
			}
			if got := filedecision.KindOf(err); got != filedecision.TemporaryFailure {
				t.Errorf("pre-file contention decision = %v, want TemporaryFailure", got)
			}
			var diagnosed deliverySnooze
			if !errors.As(err, &diagnosed) || !errors.Is(diagnosed.reason, postgres) {
				t.Fatalf("snooze lost its PostgreSQL cause: %v", err)
			}
			if facts, _ := safeDeliveryError(t.Context(), err); facts.Reason != "database_contention" {
				t.Errorf("snooze reason = %q, want database_contention", facts.Reason)
			}
		})
	}
}

func TestPublicationWorkerPreservesFileDecisionIndependentlyOfReason(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name string
		kind filedecision.Kind
	}{
		{name: "wait", kind: filedecision.Wait},
		{name: "temporary", kind: filedecision.TemporaryFailure},
		{name: "refused", kind: filedecision.RefusedBeforeMutation},
		{name: "recovery", kind: filedecision.RecoveryRequired},
		{name: "completed with outstanding cleanup", kind: filedecision.CompletedCleanupOutstanding},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			for _, reason := range []string{"inputs_changed", "database_contention"} {
				cause := errors.New("executor diagnostic: " + reason)
				annotated := river.JobCancel(filedecision.WithKind(
					deliverydiagnostic.WithFacts(cause, deliverydiagnostic.Facts{Reason: reason}),
					tt.kind,
				))
				worker := NewPublicationWorker(publicationExecutorFunc(
					func(context.Context, uuid.UUID, int64, int) error { return annotated },
				), nil)
				err := worker.Work(t.Context(), publicationWorkerTestJob(uuid.New(), 44, 2))
				if got := filedecision.KindOf(err); got != tt.kind {
					t.Errorf("decision with reason %q = %v, want %v", reason, got, tt.kind)
				}
				if got := deliverydiagnostic.FactsOf(err).Reason; got != reason {
					t.Errorf("reason = %q, want %q", got, reason)
				}
				var canceled *river.JobCancelError
				if !errors.As(err, &canceled) || !errors.Is(err, cause) {
					t.Fatalf("Work() = %v, want original cancellation and cause", err)
				}
				facts, safeErr := safeDeliveryError(t.Context(), err)
				if !errors.As(safeErr, &canceled) || !errors.Is(safeErr, cause) ||
					facts.Impact != deliverydiagnostic.ImpactCancelled || safeErr.Error() != "JobCancelError: delivery:"+reason {
					t.Errorf("safe error = %v, want sanitized cancel; facts = %+v", safeErr, facts)
				}
			}
		})
	}
}

func TestPublicationWorkerSuppressesOverriddenRiverInstructions(t *testing.T) {
	t.Parallel()

	privateCause := errors.New("private output path")
	diagnosed := deliverydiagnostic.WithFacts(privateCause, deliverydiagnostic.Facts{
		Reason:         "resource_busy",
		Impact:         deliverydiagnostic.ImpactWaiting,
		RetryCondition: deliverydiagnostic.RetryResourceAvailable,
		NextStep:       deliverydiagnostic.NextWait,
	})
	snooze := errors.Join(diagnosed, river.JobSnooze(time.Second))
	cancelJob := river.JobCancel(diagnosed)
	cleanup := fmt.Errorf("private staging path: %w", testerrno.DeviceIO)
	for _, tt := range []struct {
		name        string
		err         error
		interrupt   bool
		wantContext error
		wantKind    filedecision.Kind
		wantCleanup bool
	}{
		{
			name:        "failed unwind after joined snooze",
			err:         filedecision.WithKind(deliverydiagnostic.WithCleanup(snooze, cleanup), filedecision.RecoveryRequired),
			wantKind:    filedecision.RecoveryRequired,
			wantCleanup: true,
		},
		{
			name:     "recovery outside explicit cancel",
			err:      filedecision.WithKind(cancelJob, filedecision.RecoveryRequired),
			wantKind: filedecision.RecoveryRequired,
		},
		{
			name:        "context interruption over snooze",
			err:         errors.Join(context.Canceled, snooze),
			wantContext: context.Canceled,
		},
		{
			name:        "deadline over cancel",
			err:         errors.Join(context.DeadlineExceeded, cancelJob),
			wantContext: context.DeadlineExceeded,
		},
		{
			name:        "context interrupted during delivery",
			err:         filedecision.WithKind(snooze, filedecision.Wait),
			interrupt:   true,
			wantContext: context.Canceled,
			wantKind:    filedecision.Wait,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			worker := NewPublicationWorker(publicationExecutorFunc(func(context.Context, uuid.UUID, int64, int) error {
				if tt.interrupt {
					cancel()
				}
				return fmt.Errorf("executor result: %w", tt.err)
			}), nil)
			err := worker.Work(ctx, publicationWorkerTestJob(uuid.New(), 44, 1))
			facts, safeErr := safeDeliveryError(ctx, err)
			for _, err := range []error{err, safeErr} {
				var snoozed *river.JobSnoozeError
				var cancelled *river.JobCancelError
				if errors.As(err, &snoozed) || errors.As(err, &cancelled) {
					t.Errorf("overridden River control escaped: %v", err)
				}
				if !errors.Is(err, privateCause) || tt.wantContext != nil && !errors.Is(err, tt.wantContext) {
					t.Errorf("lost original or context cause: %v", err)
				}
			}
			if got := filedecision.KindOf(err); got != tt.wantKind {
				t.Errorf("decision = %v, want %v", got, tt.wantKind)
			}
			if safeErr == nil || safeErr.Error() != "delivery:resource_busy" ||
				facts.Impact != deliverydiagnostic.ImpactFailed || facts.RetryCondition != "" || facts.NextStep == deliverydiagnostic.NextWait {
				t.Errorf("safe error = %v, want sanitized failure; facts = %+v", safeErr, facts)
			}
			if tt.wantCleanup && (facts.Cleanup == nil || facts.Cleanup.OSCode != int(testerrno.DeviceIO) || !errors.Is(safeErr, cleanup)) {
				t.Errorf("lost cleanup cause: error = %v, facts = %+v", safeErr, facts.Cleanup)
			}
		})
	}
}

func TestPublicationWorkerSchedulesOnlyFinalRefusalAsCancel(t *testing.T) {
	t.Parallel()

	cause := errors.New("private output path")
	diagnosed := deliverydiagnostic.WithFacts(cause, deliverydiagnostic.Facts{
		Reason: deliverydiagnostic.ReasonAtomicInstallUnavailable,
		Stage:  deliverydiagnostic.StageInstallingFile,
	})
	refused := filedecision.WithKind(diagnosed, filedecision.RefusedBeforeMutation)
	explicitWait := filedecision.WithKind(errors.Join(diagnosed, river.JobSnooze(time.Second)), filedecision.RefusedBeforeMutation)
	for _, tt := range []struct {
		name        string
		err         error
		interrupt   bool
		wantCause   error
		wantCancel  bool
		wantSnooze  bool
		wantSuccess bool
	}{
		{name: "final refusal", err: refused, wantCause: cause, wantCancel: true},
		{name: "same reason without decision", err: diagnosed, wantCause: cause},
		{name: "generic I/O", err: syscall.EIO, wantCause: syscall.EIO},
		{name: "stale admission authority", err: persistence.ErrPublicationAdmissionConflict, wantCause: persistence.ErrPublicationAdmissionConflict},
		{name: "temporary", err: filedecision.WithKind(refused, filedecision.TemporaryFailure), wantCause: cause},
		{name: "ambiguous", err: filedecision.WithKind(refused, filedecision.RecoveryRequired), wantCause: cause},
		{name: "secondary refusal", err: errors.Join(syscall.EIO, refused), wantCause: syscall.EIO},
		{name: "completed", err: filedecision.WithKind(diagnosed, filedecision.CompletedCleanupOutstanding), wantSuccess: true},
		{name: "explicit snooze", err: explicitWait, wantCause: cause, wantSnooze: true},
		{name: "executor returned context cancellation", err: errors.Join(refused, context.Canceled), wantCause: context.Canceled},
		{name: "executor returned context deadline", err: errors.Join(refused, context.DeadlineExceeded), wantCause: context.DeadlineExceeded},
		{name: "interrupted during refusal", err: refused, interrupt: true, wantCause: context.Canceled},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			worker := NewPublicationWorker(publicationExecutorFunc(func(context.Context, uuid.UUID, int64, int) error {
				if tt.interrupt {
					cancel()
				}
				return tt.err
			}), nil)
			err := worker.Work(ctx, publicationWorkerTestJob(uuid.New(), 44, 1))
			if (err == nil) != tt.wantSuccess {
				t.Fatalf("Work() error = %v, want success %t", err, tt.wantSuccess)
			}
			if tt.wantSuccess {
				return
			}
			var canceled *river.JobCancelError
			var snoozed *river.JobSnoozeError
			if errors.As(err, &canceled) != tt.wantCancel || errors.As(err, &snoozed) != tt.wantSnooze ||
				!errors.Is(err, tt.wantCause) {
				t.Fatalf("Work() = %v, want cause %v, cancel %t, snooze %t", err, tt.wantCause, tt.wantCancel, tt.wantSnooze)
			}
			facts, safeErr := safeDeliveryError(ctx, err)
			if errors.As(safeErr, &canceled) != tt.wantCancel || errors.As(safeErr, &snoozed) != tt.wantSnooze {
				t.Fatalf("safe error = %v, want cancel %t, snooze %t", safeErr, tt.wantCancel, tt.wantSnooze)
			}
			if !tt.wantSnooze && !errors.Is(safeErr, tt.wantCause) {
				t.Fatalf("safe error = %v, want cause %v", safeErr, tt.wantCause)
			}
			if tt.wantCancel && (facts.Reason != deliverydiagnostic.ReasonAtomicInstallUnavailable ||
				facts.Stage != deliverydiagnostic.StageInstallingFile ||
				safeErr.Error() != "JobCancelError: delivery:atomic_install_unavailable") {
				t.Fatalf("safe cancellation lost its cause or diagnostic: error=%v facts=%+v", safeErr, facts)
			}
		})
	}
}

func TestPublicationWorkerReturnsExecutorError(t *testing.T) {
	want := errors.New("executor failed")
	worker := NewPublicationWorker(publicationExecutorFunc(func(context.Context, uuid.UUID, int64, int) error { return want }), nil)
	err := worker.Work(context.Background(), publicationWorkerTestJob(uuid.New(), 44, 2))
	if !errors.Is(err, want) {
		t.Fatalf("Work() error = %v, want %v", err, want)
	}
}

func TestPublicationWorkerHonorsCancellation(t *testing.T) {
	called := false
	operations := service.NewOperations(nil)
	operationID := uuid.New()
	changed, unsubscribe := operations.Subscribe(operationID)
	defer unsubscribe()
	worker := NewPublicationWorker(publicationExecutorFunc(func(context.Context, uuid.UUID, int64, int) error { called = true; return nil }), operations)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := worker.Work(ctx, publicationWorkerTestJob(operationID, 44, 2))
	if !errors.Is(err, context.Canceled) || called {
		t.Fatalf("Work() = %v, called = %v", err, called)
	}
	select {
	case <-changed:
		t.Fatal("cancelled delivery woke operation subscriber")
	default:
	}
}

func TestPublicationWorkerRejectsIncompleteIdentity(t *testing.T) {
	opID := uuid.New()
	newJob := func() *river.Job[publication.TrackArgs] {
		return publicationWorkerTestJob(opID, 44, 2)
	}
	var nilWorker *PublicationWorker
	for _, test := range []struct {
		name        string
		job         *river.Job[publication.TrackArgs]
		nilWorker   bool
		nilExecutor bool
	}{
		{name: "nil receiver", job: newJob(), nilWorker: true},
		{name: "nil executor", job: newJob(), nilExecutor: true},
		{name: "nil job"},
		{name: "nil job row", job: &river.Job[publication.TrackArgs]{Args: publication.TrackArgs{OperationID: opID}}},
		{name: "invalid job ID", job: publicationWorkerTestJob(opID, 0, 2)},
		{name: "invalid attempt", job: publicationWorkerTestJob(opID, 44, 0)},
		{name: "nil operation ID", job: publicationWorkerTestJob(uuid.Nil, 44, 2)},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			operations := service.NewOperations(nil)
			changed, unsubscribe := operations.Subscribe(opID)
			defer unsubscribe()
			worker := NewPublicationWorker(publicationExecutorFunc(func(context.Context, uuid.UUID, int64, int) error {
				calls++
				return nil
			}), operations)
			if test.nilWorker {
				worker = nilWorker
			} else if test.nilExecutor {
				worker = NewPublicationWorker(nil, operations)
			}
			var err error
			func() {
				defer func() {
					if recovered := recover(); recovered != nil {
						t.Fatalf("Work panicked: %v", recovered)
					}
				}()
				err = worker.Work(context.Background(), test.job)
			}()
			if err == nil {
				t.Fatal("Work() error = nil, want incomplete identity error")
			}
			if calls != 0 {
				t.Fatalf("executor calls = %d, want 0", calls)
			}
			select {
			case <-changed:
				t.Fatal("invalid delivery woke operation subscriber")
			default:
			}
		})
	}
}

func TestPublicationWorkerNotifiesAfterExecutorReturns(t *testing.T) {
	for _, test := range []struct {
		name        string
		executorErr error
	}{
		{name: "success"},
		{name: "error", executorErr: errors.New("executor failed")},
	} {
		t.Run(test.name, func(t *testing.T) {
			operationID, unrelatedID := uuid.New(), uuid.New()
			operations := service.NewOperations(nil)
			changed, unsubscribe := operations.Subscribe(operationID)
			defer unsubscribe()
			other, unsubscribeOther := operations.Subscribe(unrelatedID)
			defer unsubscribeOther()
			started, release := make(chan struct{}), make(chan struct{})
			worker := NewPublicationWorker(publicationExecutorFunc(func(context.Context, uuid.UUID, int64, int) error {
				close(started)
				<-release
				return test.executorErr
			}), operations)
			done := make(chan error, 1)
			go func() {
				done <- worker.Work(context.Background(), publicationWorkerTestJob(operationID, 44, 2))
			}()
			<-started
			select {
			case <-changed:
				t.Fatal("subscriber woke before executor returned")
			default:
			}
			close(release)
			if err := <-done; !errors.Is(err, test.executorErr) {
				t.Fatalf("Work() error = %v, want %v", err, test.executorErr)
			}
			select {
			case <-changed:
			case <-time.After(time.Second):
				t.Fatal("operation subscriber was not woken after executor returned")
			}
			select {
			case <-other:
				t.Fatal("unrelated operation subscriber was woken")
			default:
			}
		})
	}
}

func publicationWorkerTestJob(operationID uuid.UUID, jobID int64, attempt int) *river.Job[publication.TrackArgs] {
	return &river.Job[publication.TrackArgs]{
		JobRow: &rivertype.JobRow{ID: jobID, Attempt: attempt},
		Args:   publication.TrackArgs{OperationID: operationID},
	}
}
