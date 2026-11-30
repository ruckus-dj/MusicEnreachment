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
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type publicationAutoAlbumWorkerRepository struct {
	reads       int
	read        func(call int) (*persistence.PublicationAutoAlbumRequest, error)
	completions []bool
	completeErr error
}

func (repository *publicationAutoAlbumWorkerRepository) ReadPublicationAutoAlbum(context.Context, uuid.UUID) (*persistence.PublicationAutoAlbumRequest, error) {
	repository.reads++
	if repository.read == nil {
		return nil, nil
	}
	return repository.read(repository.reads)
}

func (repository *publicationAutoAlbumWorkerRepository) CompletePublicationAutoAlbum(_ context.Context, _ uuid.UUID, failed bool) error {
	repository.completions = append(repository.completions, failed)
	return repository.completeErr
}

type publicationAutoAlbumWorkerAdmitter struct {
	calls int
	admit func(call int) error
}

func (admitter *publicationAutoAlbumWorkerAdmitter) AdmitAutomaticAlbum(context.Context, persistence.PublicationAutoAlbumRequest) error {
	admitter.calls++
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
		Args:   persistence.PublicationAutoAlbumArgs{ApplyOperationID: uuid.New()},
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
	repository := &publicationAutoAlbumWorkerRepository{read: func(int) (*persistence.PublicationAutoAlbumRequest, error) {
		return &persistence.PublicationAutoAlbumRequest{}, nil
	}}
	admitter := &publicationAutoAlbumWorkerAdmitter{admit: func(int) error {
		return fmt.Errorf("%w: %w", service.ErrPublicationArtwork, service.ErrProviderArtworkPending)
	}}
	worker := NewPublicationAutoAlbumWorker(repository, admitter)

	err := worker.Work(context.Background(), publicationAutoAlbumTestJob(5, 5))
	var snooze *river.JobSnoozeError
	if !errors.As(err, &snooze) || snooze.Duration != publicationAutoAlbumTransientSnooze {
		t.Fatalf("Work() error = %v, want short transient snooze", err)
	}
	if len(repository.completions) != 0 {
		t.Fatalf("transient dependency settled the durable request: %v", repository.completions)
	}
}

func TestPublicationAutoAlbumWorkerSettlesRealArtworkFailureAtFinalAttempt(t *testing.T) {
	repository := &publicationAutoAlbumWorkerRepository{read: func(int) (*persistence.PublicationAutoAlbumRequest, error) {
		return &persistence.PublicationAutoAlbumRequest{}, nil
	}}
	admitter := &publicationAutoAlbumWorkerAdmitter{admit: func(int) error {
		return fmt.Errorf("%w: provider returned an invalid original", service.ErrPublicationArtwork)
	}}
	worker := NewPublicationAutoAlbumWorker(repository, admitter)

	err := worker.Work(context.Background(), publicationAutoAlbumTestJob(5, 5))
	if err == nil {
		t.Fatal("Work() error = nil, want explicit artwork failure")
	}
	var snooze *river.JobSnoozeError
	if errors.As(err, &snooze) {
		t.Fatal("terminal artwork failure must not snooze")
	}
	if len(repository.completions) != 1 || !repository.completions[0] {
		t.Fatalf("completions = %v, want one failed settlement", repository.completions)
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
		{name: "temporary discography", err: fmt.Errorf("%w: %w", service.ErrPublicationArtistDiscography, musicbrainz.ErrTemporarilyUnavailable), want: true},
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
