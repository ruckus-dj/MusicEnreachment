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
	ReadPublicationAutoAlbumDelivery(context.Context, uuid.UUID, uuid.UUID) (*persistence.PublicationAutoAlbumRequest, error)
	CompletePublicationAutoAlbumDelivery(context.Context, uuid.UUID, uuid.UUID, bool) error
}

type publicationAutoAlbumAdmitter interface {
	AdmitAutomaticAlbum(context.Context, persistence.PublicationAutoAlbumRequest) error
}

type incomingGroupsRefresher interface {
	RefreshIfNeeded(context.Context) error
}

type publicationAlbumDiscographyDeferrer interface {
	DeferArtistDiscography(context.Context, uuid.UUID, uuid.UUID, string) error
}

type publicationAlbumArtworkDeferrer interface {
	DeferAutomaticAlbumArtwork(context.Context, uuid.UUID, uuid.UUID, string, persistence.RiverInserter) error
}

type PublicationAutoAlbumWorker struct {
	river.WorkerDefaults[persistence.PublicationAutoAlbumArgs]
	repository  publicationAutoAlbumRepository
	service     publicationAutoAlbumAdmitter
	groups      incomingGroupsRefresher
	discography publicationAlbumDiscographyDeferrer
	artwork     publicationAlbumArtworkDeferrer
	river       persistence.RiverInserter
}

func NewPublicationAutoAlbumWorker(repository publicationAutoAlbumRepository, publications publicationAutoAlbumAdmitter) *PublicationAutoAlbumWorker {
	return &PublicationAutoAlbumWorker{repository: repository, service: publications}
}

func (worker *PublicationAutoAlbumWorker) SetIncomingGroupsRefresher(groups incomingGroupsRefresher) {
	worker.groups = groups
}

func (worker *PublicationAutoAlbumWorker) SetDiscographyDeferrer(discography publicationAlbumDiscographyDeferrer) {
	worker.discography = discography
}

func (worker *PublicationAutoAlbumWorker) SetArtworkDeferrer(artwork publicationAlbumArtworkDeferrer, client persistence.RiverInserter) {
	worker.artwork = artwork
	worker.river = client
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
	if worker == nil || worker.repository == nil || job == nil {
		return nil
	}
	if job.Args.ApplyOperationID == uuid.Nil || job.Args.Delivery == uuid.Nil {
		return river.JobCancel(errors.New("automatic album delivery identity is incomplete"))
	}
	id := job.Args.ApplyOperationID
	var err error
	if job.Args.DiscographyFailure != "" {
		err = fmt.Errorf("%w: %s", service.ErrPublicationArtistDiscography, job.Args.DiscographyFailure)
	} else {
		err = worker.deliver(ctx, id, job.Args.Delivery)
	}
	if err == nil {
		// A nil exact delivery read is either already settled or no longer
		// eligible. Settling is idempotent and closes the scan attribution.
		return worker.settle(ctx, id, job.Args.Delivery, false)
	}
	if errors.Is(err, service.ErrAutomaticAlbumPrerequisitesPending) {
		return nil
	}
	var artworkRequired *service.PublicationAlbumArtworkRequiredError
	if errors.As(err, &artworkRequired) {
		if worker.artwork == nil {
			err = errors.New("automatic album artwork handoff is unavailable")
		} else {
			err = worker.artwork.DeferAutomaticAlbumArtwork(ctx, id, job.Args.Delivery, artworkRequired.ReleaseMBID, worker.river)
			if err == nil {
				return nil
			}
		}
	}
	// The dedicated provider worker owns the next durable wake. Keep the album
	// request and its scan pipeline attribution pending until then.
	var required *service.PublicationAlbumDiscographyRequiredError
	if errors.As(err, &required) {
		if worker.discography == nil {
			return err
		}
		if deferErr := worker.discography.DeferArtistDiscography(ctx, required.ApplyOperationID, job.Args.Delivery, required.ArtistMBID); deferErr == nil {
			return nil
		} else {
			// A failed handoff is ordinary album work: retry it on the normal
			// cadence and let the final attempt settle it explicitly.
			err = deferErr
		}
	}
	// A stale job belongs to a replaced album delivery. It must not admit,
	// defer, or settle the newer request.
	if errors.Is(err, persistence.ErrPublicationAlbumDeliveryStale) {
		return nil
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
	return errors.Join(err, worker.settle(ctx, id, job.Args.Delivery, true))
}

func (worker *PublicationAutoAlbumWorker) deliver(ctx context.Context, id, delivery uuid.UUID) error {
	if handoff, ok := worker.repository.(interface {
		AutomaticAlbumCoverAlreadyReleased(context.Context, uuid.UUID, uuid.UUID) (bool, error)
	}); ok {
		ready, err := handoff.AutomaticAlbumCoverAlreadyReleased(ctx, id, delivery)
		if err != nil {
			return err
		}
		if ready {
			return service.ErrAutomaticAlbumPrerequisitesPending
		}
	}
	request, err := worker.repository.ReadPublicationAutoAlbumDelivery(ctx, id, delivery)
	if errors.Is(err, persistence.ErrMatchingTargetNeedsRefresh) {
		if err := worker.refreshGroups(ctx); err != nil {
			return err
		}
		request, err = worker.repository.ReadPublicationAutoAlbumDelivery(ctx, id, delivery)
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
	request, err = worker.repository.ReadPublicationAutoAlbumDelivery(ctx, id, delivery)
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

func (worker *PublicationAutoAlbumWorker) settle(ctx context.Context, id, delivery uuid.UUID, failed bool) error {
	settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return worker.repository.CompletePublicationAutoAlbumDelivery(settleCtx, id, delivery, failed)
}

func transientPublicationAutoAlbum(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, persistence.ErrMatchingTargetNeedsRefresh) || errors.Is(err, service.ErrProviderArtworkPending) ||
		errors.Is(err, service.ErrPublicationAlbumCoverChanged) ||
		errors.Is(err, persistence.ErrPublicationAlbumDiscographyChanged) || errors.Is(err, persistence.ErrPublicationAlbumEditionChanged) {
		return true
	}
	return errors.Is(err, service.ErrPublicationArtistDiscography) && errors.Is(err, musicbrainz.ErrTemporarilyUnavailable)
}
