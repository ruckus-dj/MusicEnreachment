package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

const (
	publicationAutoAlbumRetryBase    = time.Second
	publicationAutoAlbumRetryMax     = 4 * time.Second
	publicationAutoAlbumRetryEpsilon = 100 * time.Millisecond
	// Keep known-transient dependencies alive without consuming the bounded
	// attempt budget. Six seconds is just above River's scheduler interval, so
	// the delivery is re-queued instead of hot-looping as immediately available.
	publicationAutoAlbumTransientSnooze = 6 * time.Second
)

type publicationAutoAlbumRepository interface {
	ReadPublicationAutoAlbum(context.Context, uuid.UUID) (*persistence.PublicationAutoAlbumRequest, error)
	CompletePublicationAutoAlbum(context.Context, uuid.UUID, bool) error
}

type publicationAutoAlbumAdmitter interface {
	AdmitAutomaticAlbum(context.Context, persistence.PublicationAutoAlbumRequest) error
}

type incomingGroupsRefresher interface {
	RefreshIfNeeded(context.Context) error
}

type PublicationAutoAlbumWorker struct {
	river.WorkerDefaults[persistence.PublicationAutoAlbumArgs]
	repository publicationAutoAlbumRepository
	service    publicationAutoAlbumAdmitter
	groups     incomingGroupsRefresher
}

func NewPublicationAutoAlbumWorker(repository publicationAutoAlbumRepository, publications publicationAutoAlbumAdmitter) *PublicationAutoAlbumWorker {
	return &PublicationAutoAlbumWorker{repository: repository, service: publications}
}

func (worker *PublicationAutoAlbumWorker) SetIncomingGroupsRefresher(groups incomingGroupsRefresher) {
	worker.groups = groups
}

func (*PublicationAutoAlbumWorker) Timeout(*river.Job[persistence.PublicationAutoAlbumArgs]) time.Duration {
	return 10 * time.Minute
}

// NextRetry keeps ordinary delivery retries on a seconds-scale cadence. A
// positive offset avoids River treating the timestamp as past and falling back
// to its quartic default policy. The cap stays inside River's scheduler
// interval so retries become available immediately instead of waiting for a
// scheduler tick.
func (*PublicationAutoAlbumWorker) NextRetry(job *river.Job[persistence.PublicationAutoAlbumArgs]) time.Time {
	attempt := 1
	if job != nil && job.Attempt > 1 {
		attempt = job.Attempt
	}
	delay := time.Duration(attempt) * publicationAutoAlbumRetryBase
	if delay > publicationAutoAlbumRetryMax {
		delay = publicationAutoAlbumRetryMax
	}
	return time.Now().Add(delay + publicationAutoAlbumRetryEpsilon)
}

func (worker *PublicationAutoAlbumWorker) Work(ctx context.Context, job *river.Job[persistence.PublicationAutoAlbumArgs]) error {
	if worker == nil || worker.repository == nil || job == nil || job.Args.ApplyOperationID == uuid.Nil {
		return nil
	}
	id := job.Args.ApplyOperationID
	err := worker.deliver(ctx, id)
	if err == nil {
		return worker.settle(ctx, id, false)
	}
	// A soft interruption is not a settlement decision. Leave the durable
	// request in place for the next delivery.
	if errors.Is(ctx.Err(), context.Canceled) {
		return ctx.Err()
	}
	finalAttempt := job.MaxAttempts > 0 && job.Attempt >= job.MaxAttempts
	if finalAttempt && transientPublicationAutoAlbum(err) {
		slog.WarnContext(ctx, "automatic album publication deferred for a transient dependency",
			"apply_operation_id", id, "attempt", job.Attempt, "error", err)
		return river.JobSnooze(publicationAutoAlbumTransientSnooze)
	}
	if !finalAttempt || job.MaxAttempts < 1 {
		return err
	}
	// Exhausted attempts are an explicit failure, including real artwork or
	// provider errors. This is never converted into a coverless success.
	return errors.Join(err, worker.settle(ctx, id, true))
}

func (worker *PublicationAutoAlbumWorker) deliver(ctx context.Context, id uuid.UUID) error {
	request, err := worker.repository.ReadPublicationAutoAlbum(ctx, id)
	if errors.Is(err, persistence.ErrMatchingTargetNeedsRefresh) {
		if err := worker.refreshGroups(ctx); err != nil {
			return err
		}
		request, err = worker.repository.ReadPublicationAutoAlbum(ctx, id)
	}
	if err != nil || request == nil {
		return err
	}
	if worker.service == nil {
		return errors.New("automatic album publication service is unavailable")
	}
	err = worker.service.AdmitAutomaticAlbum(ctx, *request)
	if !errors.Is(err, persistence.ErrMatchingTargetNeedsRefresh) {
		return err
	}
	// A matching target that became dirty during admission is a temporary
	// deferral. Refresh the existing projection and revalidate once in this
	// delivery instead of waiting for a snooze.
	if err := worker.refreshGroups(ctx); err != nil {
		return err
	}
	request, err = worker.repository.ReadPublicationAutoAlbum(ctx, id)
	if err != nil || request == nil {
		return err
	}
	return worker.service.AdmitAutomaticAlbum(ctx, *request)
}

func (worker *PublicationAutoAlbumWorker) refreshGroups(ctx context.Context) error {
	if worker.groups == nil {
		return persistence.ErrMatchingTargetNeedsRefresh
	}
	if err := worker.groups.RefreshIfNeeded(ctx); err != nil {
		// Keep a failed inline refresh on the same transient path as a dirty
		// projection: the durable album request must not be settled as failed.
		return fmt.Errorf("%w: %w", persistence.ErrMatchingTargetNeedsRefresh, err)
	}
	return nil
}

func (worker *PublicationAutoAlbumWorker) settle(ctx context.Context, id uuid.UUID, failed bool) error {
	settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return worker.repository.CompletePublicationAutoAlbum(settleCtx, id, failed)
}

func transientPublicationAutoAlbum(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, persistence.ErrMatchingTargetNeedsRefresh) || errors.Is(err, service.ErrProviderArtworkPending) {
		return true
	}
	return errors.Is(err, service.ErrPublicationArtistDiscography) && errors.Is(err, musicbrainz.ErrTemporarilyUnavailable)
}
