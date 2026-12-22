package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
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
	if job == nil {
		return publicationAutoAlbumRetryAt(1)
	}
	return publicationAutoAlbumRetryAt(job.Attempt)
}

func publicationAutoAlbumRetryAt(attempt int) time.Time {
	delay := time.Duration(max(1, attempt)) * publicationAutoAlbumRetryBase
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
	err := worker.deliver(ctx, id, job.Args.Delivery)
	if err == nil {
		// A nil exact delivery read is either already settled or no longer
		// eligible. Settling is idempotent and closes the scan attribution.
		return worker.settle(ctx, id, job.Args.Delivery, nil)
	}
	if errors.Is(err, service.ErrAutomaticAlbumPrerequisitesPending) {
		return nil
	}
	if errors.Is(err, persistence.ErrAutomaticAlbumFirstLyricsUnavailable) || errors.Is(err, persistence.ErrAutomaticAlbumFirstCoverUnavailable) {
		// The dispatcher already durably settled this logical demand.
		return river.JobCancel(err)
	}
	if errors.Is(err, service.ErrAutomaticAlbumCurrentSourcePending) || errors.Is(err, service.ErrAutomaticAlbumCurrentPositionBusy) {
		return snoozeDelivery(publicationAutoAlbumTransientSnooze, err)
	}
	if errors.Is(err, service.ErrAutomaticAlbumCurrentManualSourceRequired) || errors.Is(err, service.ErrAutomaticAlbumCurrentManualLyricsRequired) {
		var decision *service.AutomaticAlbumManualDecision
		settler, ok := worker.service.(interface {
			SettleAutomaticAlbumManualDecision(context.Context, *service.AutomaticAlbumManualDecision) (bool, error)
		})
		if !ok || !errors.As(err, &decision) || decision == nil || decision.Request.ApplyOperationID != id || decision.Request.Delivery != job.Args.Delivery {
			// A bare reason has no authority to settle an exact position.
			return snoozeDelivery(publicationAutoAlbumTransientSnooze, err)
		}
		settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		settled, settleErr := settler.SettleAutomaticAlbumManualDecision(settleCtx, decision)
		if settleErr != nil {
			return snoozeDelivery(publicationAutoAlbumTransientSnooze, settleErr)
		}
		if !settled {
			return nil
		}
		return river.JobCancel(err)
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
	logAutomaticAlbumDispatcherConflict(ctx, job, err)
	finalAttempt := job.MaxAttempts > 0 && job.Attempt >= job.MaxAttempts
	if finalAttempt && transientPublicationAutoAlbum(err) {
		slog.WarnContext(ctx, "automatic album publication deferred for a transient dependency",
			"apply_operation_id", id, "attempt", job.Attempt, "reason", classifyBackgroundError(err))
		return snoozeDelivery(publicationAutoAlbumTransientSnooze, err)
	}
	if !finalAttempt || job.MaxAttempts < 1 {
		return err
	}
	// Exhausted attempts are an explicit failure, including real artwork or
	// provider errors. This is never converted into a coverless success.
	facts, _ := safeDeliveryError(ctx, err)
	return errors.Join(err, worker.settle(ctx, id, job.Args.Delivery, &facts))
}

func logAutomaticAlbumDispatcherConflict(ctx context.Context, job *river.Job[persistence.PublicationAutoAlbumArgs], err error) {
	reason := persistence.AutomaticAlbumDispatchConflictReason(err)
	if reason == "" {
		reason = service.AutomaticAlbumInputChangeReason(err)
	}
	if reason == "" {
		reason = persistence.PublicationAdmissionConflictReason(err)
	}
	if reason == "" {
		switch {
		case errors.Is(err, persistence.ErrPublicationAlbumEditionChanged):
			reason = "artwork_edition_changed"
		case errors.Is(err, persistence.ErrPublicationAlbumArtworkChanged):
			reason = "artwork_witness_changed"
		case errors.Is(err, persistence.ErrMatchingTargetNeedsRefresh):
			reason = "matching_target_needs_refresh"
		case errors.Is(err, persistence.ErrPublicationAdmissionConflict):
			reason = "unattributed_admission_conflict"
		default:
			return
		}
	}
	attrs := []slog.Attr{
		slog.String("job_kind", job.Args.Kind()),
		slog.String("apply_operation_id", job.Args.ApplyOperationID.String()),
		slog.String("album_delivery", job.Args.Delivery.String()),
		slog.String("reason", reason),
	}
	if job.JobRow != nil {
		attrs = append(attrs, slog.Int64("river_job_id", job.ID), slog.Int("river_attempt", job.Attempt))
		if job.AttemptedAt != nil {
			attrs = append(attrs, slog.Time("attempted_at", *job.AttemptedAt))
		}
	}
	if state := deliverydiagnostic.SQLStateOf(err); state != "" {
		attrs = append(attrs, slog.String("sqlstate", state))
	}
	slog.LogAttrs(ctx, slog.LevelInfo, "automatic album dispatcher conflict", attrs...)
}

func (worker *PublicationAutoAlbumWorker) deliver(ctx context.Context, id, delivery uuid.UUID) error {
	if handoff, ok := worker.repository.(interface {
		AutomaticAlbumPositionsAlreadyDispatched(context.Context, uuid.UUID, uuid.UUID) (bool, error)
	}); ok {
		ready, err := handoff.AutomaticAlbumPositionsAlreadyDispatched(ctx, id, delivery)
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

func (worker *PublicationAutoAlbumWorker) settle(ctx context.Context, id, delivery uuid.UUID, diagnostic *deliverydiagnostic.Facts) error {
	settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if settler, ok := worker.repository.(interface {
		SettleAutomaticAlbumPlanner(context.Context, uuid.UUID, uuid.UUID, bool, *deliverydiagnostic.Facts) error
	}); ok {
		return settler.SettleAutomaticAlbumPlanner(settleCtx, id, delivery, diagnostic != nil, diagnostic)
	}
	return worker.repository.CompletePublicationAutoAlbumDelivery(settleCtx, id, delivery, diagnostic != nil)
}

func transientPublicationAutoAlbum(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, persistence.ErrMatchingTargetNeedsRefresh) || errors.Is(err, service.ErrProviderArtworkPending) ||
		errors.Is(err, persistence.ErrPublicationAlbumArtworkChanged) ||
		errors.Is(err, persistence.ErrPublicationAlbumEditionChanged) {
		return true
	}
	return false
}
