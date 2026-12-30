package jobs

import (
	"context"
	"errors"
	"fmt"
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

type publicationAutoAlbumWorkerRepository struct {
	reads             int
	read              func(call int) (*persistence.PublicationAutoAlbumRequest, error)
	completions       []bool
	completeErr       error
	completedID       uuid.UUID
	completedDelivery uuid.UUID
}

func (repository *publicationAutoAlbumWorkerRepository) ReadPublicationAutoAlbumDelivery(context.Context, uuid.UUID, uuid.UUID) (*persistence.PublicationAutoAlbumRequest, error) {
	repository.reads++
	if repository.read == nil {
		return nil, nil
	}
	return repository.read(repository.reads)
}

func (repository *publicationAutoAlbumWorkerRepository) CompletePublicationAutoAlbumDelivery(_ context.Context, id uuid.UUID, delivery uuid.UUID, failed bool) error {
	repository.completions = append(repository.completions, failed)
	repository.completedID = id
	repository.completedDelivery = delivery
	return repository.completeErr
}

type publicationAutoAlbumPlannerRepository struct {
	*publicationAutoAlbumWorkerRepository
	diagnostic *deliverydiagnostic.Facts
}

func (repository *publicationAutoAlbumPlannerRepository) SettleAutomaticAlbumPlanner(ctx context.Context, id uuid.UUID, delivery uuid.UUID, failed bool, diagnostic *deliverydiagnostic.Facts) error {
	repository.diagnostic = diagnostic
	return repository.CompletePublicationAutoAlbumDelivery(ctx, id, delivery, failed)
}

type publicationAutoAlbumWorkerAdmitter struct {
	calls   int
	admit   func(call int) error
	request persistence.PublicationAutoAlbumRequest
}

func (admitter *publicationAutoAlbumWorkerAdmitter) AdmitAutomaticAlbum(_ context.Context, request persistence.PublicationAutoAlbumRequest) error {
	admitter.calls++
	admitter.request = request
	if admitter.admit == nil {
		return nil
	}
	return admitter.admit(admitter.calls)
}

type publicationAutoAlbumWorkerGroups struct {
	calls int
	err   error
}

func (groups *publicationAutoAlbumWorkerGroups) RefreshIfNeeded(context.Context) error {
	groups.calls++
	return groups.err
}

func publicationAutoAlbumTestJob(attempt, maxAttempts int) *river.Job[persistence.PublicationAutoAlbumArgs] {
	return &river.Job[persistence.PublicationAutoAlbumArgs]{
		JobRow: &rivertype.JobRow{ID: 1, Attempt: attempt, MaxAttempts: maxAttempts},
		Args:   persistence.PublicationAutoAlbumArgs{ApplyOperationID: uuid.New(), Delivery: uuid.New()},
	}
}

func TestPublicationAutoAlbumWorkerRejectsJobWithoutDelivery(t *testing.T) {
	repository := &publicationAutoAlbumWorkerRepository{}
	admitter := &publicationAutoAlbumWorkerAdmitter{}
	worker := NewPublicationAutoAlbumWorker(repository, admitter)
	job := publicationAutoAlbumTestJob(1, 5)
	job.Args.Delivery = uuid.Nil

	var cancelled *river.JobCancelError
	if err := worker.Work(t.Context(), job); !errors.As(err, &cancelled) {
		t.Fatalf("job without delivery: %v; want cancellation", err)
	}
	if repository.reads != 0 || admitter.calls != 0 || len(repository.completions) != 0 {
		t.Fatal("job without delivery touched album work")
	}
}

func TestPublicationAutoAlbumWorkerCannotSettleBareManualReason(t *testing.T) {
	job := publicationAutoAlbumTestJob(1, 5)
	repository := &publicationAutoAlbumWorkerRepository{read: func(int) (*persistence.PublicationAutoAlbumRequest, error) {
		return &persistence.PublicationAutoAlbumRequest{ApplyOperationID: job.Args.ApplyOperationID, Delivery: job.Args.Delivery}, nil
	}}
	admitter := &publicationAutoAlbumWorkerAdmitter{admit: func(int) error { return service.ErrAutomaticAlbumCurrentManualSourceRequired }}
	var snooze *river.JobSnoozeError
	if err := NewPublicationAutoAlbumWorker(repository, admitter).Work(t.Context(), job); !errors.As(err, &snooze) {
		t.Fatalf("unscoped manual reason should retry without settling: %v", err)
	}
	if len(repository.completions) != 0 {
		t.Fatalf("unscoped manual reason consumed the grant: %v", repository.completions)
	}
}

func TestPublicationAutoAlbumWorkerRefreshesStaleReadOnce(t *testing.T) {
	id := uuid.New()
	request := &persistence.PublicationAutoAlbumRequest{ApplyOperationID: id}
	repository := &publicationAutoAlbumWorkerRepository{read: func(call int) (*persistence.PublicationAutoAlbumRequest, error) {
		if call == 1 {
			return nil, persistence.ErrMatchingTargetNeedsRefresh
		}
		return request, nil
	}}
	groups := &publicationAutoAlbumWorkerGroups{}
	admitter := &publicationAutoAlbumWorkerAdmitter{}
	worker := NewPublicationAutoAlbumWorker(repository, admitter)
	worker.SetIncomingGroupsRefresher(groups)

	job := publicationAutoAlbumTestJob(1, 5)
	job.Args.ApplyOperationID = id
	if err := worker.Work(context.Background(), job); err != nil {
		t.Fatalf("Work() error = %v", err)
	}
	if groups.calls != 1 || repository.reads != 2 || admitter.calls != 1 {
		t.Fatalf("refresh/read/admit calls = %d/%d/%d, want 1/2/1", groups.calls, repository.reads, admitter.calls)
	}
	if len(repository.completions) != 1 || repository.completions[0] {
		t.Fatalf("completions = %v, want one successful settlement", repository.completions)
	}
}

func TestPublicationAutoAlbumWorkerRefreshesAfterAdmissionNeedsRefresh(t *testing.T) {
	id := uuid.New()
	request := &persistence.PublicationAutoAlbumRequest{ApplyOperationID: id}
	repository := &publicationAutoAlbumWorkerRepository{read: func(int) (*persistence.PublicationAutoAlbumRequest, error) {
		return request, nil
	}}
	groups := &publicationAutoAlbumWorkerGroups{}
	admitter := &publicationAutoAlbumWorkerAdmitter{admit: func(call int) error {
		if call == 1 {
			return persistence.ErrMatchingTargetNeedsRefresh
		}
		return nil
	}}
	worker := NewPublicationAutoAlbumWorker(repository, admitter)
	worker.SetIncomingGroupsRefresher(groups)

	job := publicationAutoAlbumTestJob(1, 5)
	job.Args.ApplyOperationID = id
	if err := worker.Work(context.Background(), job); err != nil {
		t.Fatalf("Work() error = %v", err)
	}
	if groups.calls != 1 || repository.reads != 2 || admitter.calls != 2 {
		t.Fatalf("refresh/read/admit calls = %d/%d/%d, want 1/2/2", groups.calls, repository.reads, admitter.calls)
	}
	if len(repository.completions) != 1 || repository.completions[0] {
		t.Fatalf("completions = %v, want one successful settlement", repository.completions)
	}
}

func TestPublicationAutoAlbumWorkerKeepsTransientDependencyAtFinalAttempt(t *testing.T) {
	pending := fmt.Errorf("%w: %w", service.ErrPublicationArtwork, service.ErrProviderArtworkPending)
	for _, retry := range []albumRetryCase{
		{pending, "dependency_pending", "", publicationAutoAlbumTransientSnooze},
		{persistence.ErrPublicationAdmissionInputsChanged, "inputs_changed", "", 0},
		{persistence.ErrAutomaticAlbumInvalidLookup, "invalid_input", "", 0},
		{persistence.ErrPublicationAdmissionConflict, "reason_unknown", "", 0},
		{errors.Join(persistence.ErrPublicationAdmissionConflict, &pgconn.PgError{Code: "40001"}), "database_contention", "40001", 0},
		{errors.Join(persistence.ErrPublicationAdmissionConflict, &pgconn.PgError{Code: "40P01"}), "database_contention", "40P01", 0},
	} {
		job := publicationAutoAlbumTestJob(4, 5)
		job.Kind = job.Args.Kind()
		if retry.snooze > 0 {
			job.Attempt = job.MaxAttempts
		}
		current := persistence.PublicationAutoAlbumRequest{ApplyOperationID: job.Args.ApplyOperationID, Delivery: job.Args.Delivery, OutputEpoch: uuid.New()}
		repository := &publicationAutoAlbumWorkerRepository{read: func(int) (*persistence.PublicationAutoAlbumRequest, error) {
			snapshot := current
			return &snapshot, nil
		}}
		admitter := &publicationAutoAlbumWorkerAdmitter{}
		admitter.admit = func(call int) error {
			if call == 1 {
				if !errors.Is(retry.cause, persistence.ErrPublicationAdmissionInputsChanged) {
					return retry.cause
				}
				current.OutputEpoch = uuid.New()
			}
			if admitter.request.OutputEpoch != current.OutputEpoch {
				return deliverydiagnostic.InputChange(t.Context(), persistence.ErrPublicationAdmissionInputsChanged, "output_epoch", true, true, true)
			}
			return nil
		}
		worker := NewPublicationAutoAlbumWorker(repository, admitter)
		exerciseAlbumRetry(t, job.JobRow, retry, func(ctx context.Context) error {
			return worker.Work(ctx, job)
		}, func() {
			if len(repository.completions) != 0 || repository.reads != 1 || admitter.calls != 1 {
				t.Fatalf("premature settlement or inline retry: %+v", repository)
			}
		})
		if repository.reads != 2 || admitter.calls != 2 || admitter.request.OutputEpoch != current.OutputEpoch ||
			len(repository.completions) != 1 || repository.completions[0] ||
			repository.completedID != job.Args.ApplyOperationID || repository.completedDelivery != job.Args.Delivery {
			t.Fatalf("redelivery after %+v: %+v", retry, repository)
		}
	}
}

func TestPublicationAutoAlbumWorkerSettlesRealArtworkFailureAtFinalAttempt(t *testing.T) {
	repository := &publicationAutoAlbumPlannerRepository{publicationAutoAlbumWorkerRepository: &publicationAutoAlbumWorkerRepository{
		read: func(int) (*persistence.PublicationAutoAlbumRequest, error) {
			return &persistence.PublicationAutoAlbumRequest{}, nil
		},
	}}
	admitter := &publicationAutoAlbumWorkerAdmitter{admit: func(int) error {
		return fmt.Errorf("%w: provider returned an invalid original", service.ErrPublicationArtwork)
	}}
	worker := NewPublicationAutoAlbumWorker(repository, admitter)

	err := worker.Work(context.Background(), publicationAutoAlbumTestJob(5, 5))
	if !errors.Is(err, service.ErrPublicationArtwork) {
		t.Fatalf("Work() error = %v, want explicit artwork failure", err)
	}
	var snooze *river.JobSnoozeError
	if errors.As(err, &snooze) {
		t.Fatal("terminal artwork failure must not snooze")
	}
	if len(repository.completions) != 1 || !repository.completions[0] {
		t.Fatalf("completions = %v, want one failed settlement", repository.completions)
	}
	if repository.diagnostic == nil || repository.diagnostic.Impact != deliverydiagnostic.ImpactFailed {
		t.Fatalf("expected a safe terminal diagnostic, got %+v", repository.diagnostic)
	}
}

func TestPublicationAutoAlbumWorkerKeepsDurableRequestOnSoftCancellation(t *testing.T) {
	repository := &publicationAutoAlbumWorkerRepository{read: func(int) (*persistence.PublicationAutoAlbumRequest, error) {
		return nil, context.Canceled
	}}
	worker := NewPublicationAutoAlbumWorker(repository, &publicationAutoAlbumWorkerAdmitter{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := worker.Work(ctx, publicationAutoAlbumTestJob(5, 5))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Work() error = %v, want context cancellation", err)
	}
	if len(repository.completions) != 0 {
		t.Fatalf("soft cancellation settled the durable request: %v", repository.completions)
	}
}

func TestPublicationAutoAlbumWorkerAdmitsCurrentDelivery(t *testing.T) {
	job := publicationAutoAlbumTestJob(3, 3)
	repository := &publicationAutoAlbumWorkerRepository{read: func(int) (*persistence.PublicationAutoAlbumRequest, error) {
		return &persistence.PublicationAutoAlbumRequest{
			ApplyOperationID: job.Args.ApplyOperationID, Delivery: job.Args.Delivery,
		}, nil
	}}
	admitter := &publicationAutoAlbumWorkerAdmitter{}
	worker := NewPublicationAutoAlbumWorker(repository, admitter)
	if err := worker.Work(context.Background(), job); err != nil {
		t.Fatalf("Work() error = %v", err)
	}
	if admitter.calls != 1 || len(repository.completions) != 1 || repository.completions[0] {
		t.Fatalf("admissions = %d, completions = %v, want successful admission", admitter.calls, repository.completions)
	}
	if admitter.request.ApplyOperationID != job.Args.ApplyOperationID || admitter.request.Delivery != job.Args.Delivery ||
		repository.completedID != job.Args.ApplyOperationID || repository.completedDelivery != job.Args.Delivery {
		t.Fatal("admission and settlement must use the current album delivery")
	}
}

func TestPublicationAutoAlbumWorkerSettlesExactNilRead(t *testing.T) {
	repository := &publicationAutoAlbumWorkerRepository{read: func(int) (*persistence.PublicationAutoAlbumRequest, error) {
		return nil, nil
	}}
	worker := NewPublicationAutoAlbumWorker(repository, &publicationAutoAlbumWorkerAdmitter{})
	if err := worker.Work(context.Background(), publicationAutoAlbumTestJob(1, 3)); err != nil {
		t.Fatal(err)
	}
	if len(repository.completions) != 1 || repository.completions[0] {
		t.Fatalf("exact nil read completions = %v, want one successful settlement", repository.completions)
	}
}

func TestPublicationAutoAlbumWorkerDoesNotSettleStaleDelivery(t *testing.T) {
	repository := &publicationAutoAlbumWorkerRepository{read: func(int) (*persistence.PublicationAutoAlbumRequest, error) {
		return nil, persistence.ErrPublicationAlbumDeliveryStale
	}}
	worker := NewPublicationAutoAlbumWorker(repository, &publicationAutoAlbumWorkerAdmitter{})
	if err := worker.Work(context.Background(), publicationAutoAlbumTestJob(1, 3)); err != nil {
		t.Fatalf("Work() error = %v", err)
	}
	if len(repository.completions) != 0 {
		t.Fatalf("stale delivery settled the album: %v", repository.completions)
	}
}

func TestPublicationAutoAlbumWorkerSettlesNonTransientFailureAtFinalAttempt(t *testing.T) {
	repository := &publicationAutoAlbumWorkerRepository{read: func(int) (*persistence.PublicationAutoAlbumRequest, error) {
		return &persistence.PublicationAutoAlbumRequest{}, nil
	}}
	admitter := &publicationAutoAlbumWorkerAdmitter{admit: func(int) error {
		return errors.New("admission failed")
	}}
	worker := NewPublicationAutoAlbumWorker(repository, admitter)

	err := worker.Work(context.Background(), publicationAutoAlbumTestJob(5, 5))
	if err == nil {
		t.Fatal("Work() error = nil, want failure")
	}
	if len(repository.completions) != 1 || !repository.completions[0] {
		t.Fatalf("completions = %v, want one failed settlement", repository.completions)
	}
}

func TestPublicationAutoAlbumWorkerRefreshFailureStaysTransient(t *testing.T) {
	repository := &publicationAutoAlbumWorkerRepository{read: func(int) (*persistence.PublicationAutoAlbumRequest, error) {
		return nil, persistence.ErrMatchingTargetNeedsRefresh
	}}
	groups := &publicationAutoAlbumWorkerGroups{err: errors.New("refresh database unavailable")}
	worker := NewPublicationAutoAlbumWorker(repository, &publicationAutoAlbumWorkerAdmitter{})
	worker.SetIncomingGroupsRefresher(groups)

	err := worker.Work(context.Background(), publicationAutoAlbumTestJob(5, 5))
	var snooze *river.JobSnoozeError
	if !errors.As(err, &snooze) || snooze.Duration != publicationAutoAlbumTransientSnooze {
		t.Fatalf("Work() error = %v, want short transient snooze for a failed refresh", err)
	}
	if len(repository.completions) != 0 {
		t.Fatalf("refresh failure settled the durable request: %v", repository.completions)
	}
}

func TestPublicationAutoAlbumWorkerNextRetryStaysShortAndPositive(t *testing.T) {
	worker := &PublicationAutoAlbumWorker{}
	for _, attempt := range []int{1, 3, 100} {
		before := time.Now()
		retry := worker.NextRetry(publicationAutoAlbumTestJob(attempt, 5))
		delay := retry.Sub(before)
		if delay <= 0 {
			t.Fatalf("attempt %d retry delay = %v, want positive", attempt, delay)
		}
		if delay > publicationAutoAlbumRetryMax+publicationAutoAlbumRetryEpsilon+time.Second {
			t.Fatalf("attempt %d retry delay = %v, want capped", attempt, delay)
		}
	}
}

func TestTransientPublicationAutoAlbumClassification(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "dirty grouping", err: persistence.ErrMatchingTargetNeedsRefresh, want: true},
		{name: "provider pending", err: fmt.Errorf("%w: %w", service.ErrPublicationArtwork, service.ErrProviderArtworkPending), want: true},
		{name: "selected cover changed", err: persistence.ErrPublicationAlbumArtworkChanged, want: true},
		{name: "real artwork failure", err: fmt.Errorf("%w: invalid original", service.ErrPublicationArtwork), want: false},
		{name: "ordinary admission failure", err: errors.New("admission failed"), want: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := transientPublicationAutoAlbum(test.err); got != test.want {
				t.Fatalf("transientPublicationAutoAlbum(%v) = %t, want %t", test.err, got, test.want)
			}
		})
	}
}
