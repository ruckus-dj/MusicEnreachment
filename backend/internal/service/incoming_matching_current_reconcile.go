package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"

	"github.com/google/uuid"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type incomingMatchingCurrentRequestRepository interface {
	ReadPendingCurrentRequests(context.Context) ([]persistence.IncomingMatchingCurrentRequest, error)
	AcknowledgeCurrentRequest(context.Context, uuid.UUID, int64) error
	AcknowledgeRemovedCurrentGroup(context.Context, uuid.UUID, int64) (bool, error)
	CurrentGroupHasActiveMembership(context.Context, uuid.UUID) (bool, error)
	AcknowledgeRemovedActiveCurrentGroup(context.Context, uuid.UUID, int64) (bool, error)
}

type incomingMatchingGroupingPreparation interface {
	PrepareIncomingMatchingGrouping(context.Context, uuid.UUID, int64, int, int64) (persistence.IncomingMatchingGroupingDisposition, error)
}

// ErrIncomingMatchingDeliverySettled means that no worker completion or claim
// release is required: grouping coalesced the wake, or its delivery fence moved.
var ErrIncomingMatchingDeliverySettled = errors.New("incoming matching delivery already settled")

type incomingMatchingPipelineObserver interface {
	ObserveScanPipelineMatchingBlock(context.Context, uuid.UUID, int64) error
}

type incomingMatchingObsoleteQuiescer interface {
	QuiesceObsoleteAutomaticMatchingRunsForGroups(context.Context, []uuid.UUID) error
}

// quiesceObsoleteMatchingRunsForGroups is an opportunistic group-scoped pass
// after replacement admissions. It preserves the existing proof: an obsolete
// run with a live execution owner or a stale grouping is skipped, so a later
// owner release or concurrent refresh remains work for the hourly runtime
// recovery sweep rather than being reported as settled here. Callers treat
// this pass as best-effort and do not let its failure hold back acknowledgments.
func (service *IncomingMatchingReconciliation) quiesceObsoleteMatchingRunsForGroups(ctx context.Context, groupIDs []uuid.UUID) error {
	quiescer, ok := service.currentRequests.(incomingMatchingObsoleteQuiescer)
	if !ok {
		return nil
	}
	if err := quiescer.QuiesceObsoleteAutomaticMatchingRunsForGroups(ctx, groupIDs); err != nil {
		return fmt.Errorf("quiesce obsolete matching runs: %w", err)
	}
	return nil
}

// acknowledgeInactiveCurrentTarget settles the observed generation when the
// exact automatic target no longer has an active ready member. Only the
// coalesced generation changes: the raw group and revision, publication album
// receipts, and every queued run targeting a disjoint group survive unchanged.
// A false result keeps the generation pending instead of inventing an ACK.
func (service *IncomingMatchingReconciliation) acknowledgeInactiveCurrentTarget(ctx context.Context, groupID uuid.UUID, observedGeneration int64) (bool, error) {
	acknowledged, err := service.currentRequests.AcknowledgeRemovedActiveCurrentGroup(ctx, groupID, observedGeneration)
	if err != nil {
		return false, fmt.Errorf("acknowledge removed active current incoming group %s: %w", groupID, err)
	}
	return acknowledged, nil
}

// ReconcileCurrent consumes coalesced generations from the persisted current
// projection. It never reads a source-event snapshot.
func (service *IncomingMatchingReconciliation) ReconcileCurrent(ctx context.Context, delivery IncomingMatchingReconcileDelivery) error {
	if service == nil || service.groups == nil || service.snapshots == nil || service.providers == nil || service.admissions == nil || service.river == nil || service.currentRequests == nil ||
		delivery.EventID == uuid.Nil || delivery.RiverJobID < 1 || delivery.RiverAttempt < 1 || delivery.Epoch < 1 {
		return fmt.Errorf("current incoming matching reconciliation service or delivery is incomplete")
	}
	groups, scheduled := service.groups.(*IncomingGroups)
	preparation, canPrepare := service.currentRequests.(incomingMatchingGroupingPreparation)
	if !scheduled || groups == nil || groups.store == nil || groups.scheduledRefresh == nil || !canPrepare {
		return service.reconcileCurrent(ctx, delivery, true)
	}
	disposition, err := prepareIncomingMatchingGrouping(ctx, preparation, delivery)
	if err != nil {
		return err
	}
	// Aggregate deliveries still wait for the scheduled grouping pass. A
	// source delivery that sees a clean projection can proceed without
	// requesting a successor pass for every analysis completion.
	if disposition == persistence.IncomingMatchingGroupingRefresh {
		return service.reconcileCurrent(ctx, delivery, true)
	}
	err = service.reconcileCurrent(ctx, delivery, false)
	if errors.Is(err, persistence.ErrIncomingMatchingGroupingDirty) {
		// Invalidation won after the clean preflight. Recheck only this
		// explicit fence result, never a generic matching conflict.
		if _, prepareErr := prepareIncomingMatchingGrouping(ctx, preparation, delivery); prepareErr != nil {
			return prepareErr
		}
	}
	return err
}

func prepareIncomingMatchingGrouping(ctx context.Context, repository incomingMatchingGroupingPreparation, delivery IncomingMatchingReconcileDelivery) (persistence.IncomingMatchingGroupingDisposition, error) {
	outcome, err := repository.PrepareIncomingMatchingGrouping(ctx, delivery.EventID, delivery.RiverJobID, delivery.RiverAttempt, delivery.Epoch)
	if err != nil {
		return "", err
	}
	switch outcome {
	case persistence.IncomingMatchingGroupingReady, persistence.IncomingMatchingGroupingRefresh:
		return outcome, nil
	case persistence.IncomingMatchingGroupingCoalesced, persistence.IncomingMatchingGroupingStale:
		slog.DebugContext(ctx, "settle incoming matching delivery before refresh", "stage", "matching", "reason", string(outcome))
		return outcome, ErrIncomingMatchingDeliverySettled
	default:
		return "", fmt.Errorf("prepare matching grouping: invalid disposition")
	}
}

func (service *IncomingMatchingReconciliation) reconcileCurrent(ctx context.Context, delivery IncomingMatchingReconcileDelivery, refresh bool) error {
	quiescenceGroups := make(map[uuid.UUID]struct{})
	defer func() {
		if len(quiescenceGroups) == 0 {
			return
		}
		groupIDs := make([]uuid.UUID, 0, len(quiescenceGroups))
		for groupID := range quiescenceGroups {
			groupIDs = append(groupIDs, groupID)
		}
		if err := service.quiesceObsoleteMatchingRunsForGroups(ctx, groupIDs); err != nil {
			slog.WarnContext(ctx, "best-effort obsolete matching quiescence failed",
				"group_count", len(groupIDs), "stage", "matching", "reason", "quiescence_failed")
		}
	}()
	if refresh {
		if err := service.groups.RefreshIfNeeded(ctx); err != nil {
			return fmt.Errorf("refresh persisted incoming grouping: %w", err)
		}
	}
	requests, err := service.currentRequests.ReadPendingCurrentRequests(ctx)
	if err != nil {
		return fmt.Errorf("read current incoming matching requests: %w", err)
	}
	snapshot, err := service.snapshots.MatchingReconcileSnapshot(ctx)
	if err != nil {
		return fmt.Errorf("read persisted incoming matching projection: %w", err)
	}
	requested := make(map[uuid.UUID]persistence.IncomingMatchingCurrentRequest, len(requests))
	requestOrder := make([]uuid.UUID, 0, len(requests))
	for _, request := range requests {
		requested[request.GroupID] = request
		requestOrder = append(requestOrder, request.GroupID)
	}
	sort.Slice(requestOrder, func(i, j int) bool { return requestOrder[i].String() < requestOrder[j].String() })
	groups := make(map[uuid.UUID]persistence.IncomingMatchingReconcileGroup, len(snapshot.Groups))
	current := persistence.IncomingMatchingReconcileSnapshot{Groups: make([]persistence.IncomingMatchingReconcileGroup, 0, len(requests))}
	for _, group := range snapshot.Groups {
		groups[group.Group.ID] = group
		if _, ok := requested[group.Group.ID]; ok {
			current.Groups = append(current.Groups, group)
		}
	}
	plan, err := PlanIncomingMatchingReconcile(current)
	if err != nil {
		return fmt.Errorf("plan current incoming matching reconciliation: %w", err)
	}
	planned := make(map[uuid.UUID]IncomingMatchingReconcileTarget, len(plan.Artists))
	for _, target := range plan.Artists {
		planned[target.GroupID] = target
	}
	fallbacks := make(map[uuid.UUID]IncomingMatchingFallbackTarget, len(plan.Fallbacks))
	deferredGroups := make(map[uuid.UUID]struct{}, len(plan.Fallbacks))
	for _, target := range plan.Fallbacks {
		fallbacks[target.GroupID] = target
		deferredGroups[target.GroupID] = struct{}{}
	}
	deferred := false
	for _, groupID := range requestOrder {
		request := requested[groupID]
		group, exists := groups[groupID]
		if !exists {
			acknowledged, err := service.currentRequests.AcknowledgeRemovedCurrentGroup(ctx, groupID, request.RequestedGeneration)
			if err != nil {
				return fmt.Errorf("acknowledge removed current incoming group %s: %w", groupID, err)
			}
			if !acknowledged {
				deferred = true
			}
			continue
		}
		if group.Authority.Mode != "automatic" {
			if observer, ok := service.currentRequests.(incomingMatchingPipelineObserver); ok {
				if err := observer.ObserveScanPipelineMatchingBlock(ctx, groupID, request.RequestedGeneration); err != nil {
					return err
				}
			}
			// Manual ownership is not an automatic admission and remains pending
			// until an explicit return-to-automatic action issues a new request.
			continue
		}
		active, err := service.currentRequests.CurrentGroupHasActiveMembership(ctx, groupID)
		if err != nil {
			return fmt.Errorf("check active current incoming membership for group %s: %w", groupID, err)
		}
		if !active {
			// The raw group still exists but every persisted member already has a
			// live source link. Settle only the observed generation so a later
			// membership request is not hidden by this one.
			acknowledged, err := service.acknowledgeInactiveCurrentTarget(ctx, groupID, request.RequestedGeneration)
			if err != nil {
				return err
			}
			if acknowledged {
				delete(deferredGroups, groupID)
				continue
			}
			deferred = true
			continue
		}
		if len(group.Group.UnreadyMembers) > 0 {
			if observer, ok := service.currentRequests.(incomingMatchingPipelineObserver); ok {
				if err := observer.ObserveScanPipelineMatchingBlock(ctx, groupID, request.RequestedGeneration); err != nil {
					return err
				}
			}
			deferred = true
			continue
		}
		// An otherwise settled group can have no matching target (for example
		// a multi-stream probe). A later analysis requests its own generation.
		if _, artist := planned[groupID]; !artist {
			if _, fallback := fallbacks[groupID]; !fallback {
				captures := flattenReconcileCaptures(group)
				if len(captures) == 0 {
					deferred = true
					continue
				}
				if !matchingGroupAudioReady(captures) {
					if err := service.currentRequests.AcknowledgeCurrentRequest(ctx, groupID, request.RequestedGeneration); err != nil {
						return fmt.Errorf("acknowledge ineligible audio for group %s: %w", groupID, err)
					}
					continue
				}
			}
		}
		if handled, err := service.reconcileOutageFallback(ctx, groupID, request.RequestedGeneration); err != nil {
			if errors.Is(err, persistence.ErrCatalogDisabled) {
				deferred = true
				continue
			}
			return fmt.Errorf("reconcile automatic Local fallback for group %s: %w", groupID, err)
		} else if handled {
			delete(deferredGroups, groupID)
			continue
		}
		target, ok := planned[groupID]
		if !ok {
			fallback, hasFallback := fallbacks[groupID]
			if !hasFallback {
				continue
			}
			if err := service.admitFallback(ctx, fallback, delivery, request.RequestedGeneration); err != nil {
				if errors.Is(err, persistence.ErrCatalogDisabled) {
					deferred = true
					continue
				}
				if errors.Is(err, ErrIncomingMatchingReconciliationDeferred) {
					return err
				}
				if errors.Is(err, persistence.ErrIncomingMatchingTargetInactive) {
					acknowledged, ackErr := service.acknowledgeInactiveCurrentTarget(ctx, groupID, request.RequestedGeneration)
					if ackErr != nil {
						return ackErr
					}
					if acknowledged {
						delete(deferredGroups, groupID)
						continue
					}
					deferred = true
					continue
				}
				return fmt.Errorf("admit current automatic fallback matching for group %s: %w", groupID, err)
			}
			quiescenceGroups[groupID] = struct{}{}
			if err := service.currentRequests.AcknowledgeCurrentRequest(ctx, groupID, request.RequestedGeneration); err != nil {
				return fmt.Errorf("acknowledge current automatic fallback matching for group %s: %w", groupID, err)
			}
			delete(deferredGroups, groupID)
			continue
		}
		providerOperation, err := target.Prepare(ctx, service.providers)
		if errors.Is(err, ErrMusicBrainzConfigurationMissing) {
			return ErrIncomingMatchingReconciliationDeferred
		}
		if err != nil {
			return fmt.Errorf("prepare current automatic artist search for group %s: %w", groupID, err)
		}
		parent := &persistence.Operation{ID: uuid.New(), Kind: "matching_evaluation_v1", State: "queued", Stage: "waiting_provider"}
		admission := persistence.AutomaticArtistMatchingAdmission{
			Parent: parent, ParentArgs: MatchingEvaluationOperationArgs{OperationID: parent.ID},
			Provider: persistence.MatchingProviderRequest{Operation: providerOperation, Args: ProviderFetchOperationArgs{OperationID: providerOperation.ID}},
			GroupID:  groupID, ExpectedGroupRevision: target.GroupRevision,
			ArtistQueryPlanVersion: mbcatalog.ArtistQueryPlanVersion,
			QueryDescriptor:        append([]byte(nil), providerOperation.InputSnapshot...),
			EventID:                delivery.EventID, EventRiverJobID: delivery.RiverJobID,
			EventRiverAttempt: delivery.RiverAttempt, EventDeliveryEpoch: delivery.Epoch,
			RequestGeneration: request.RequestedGeneration,
		}
		if _, err := service.admissions.AdmitAutomaticArtistMatchingRun(ctx, service.river, admission); err != nil {
			if errors.Is(err, persistence.ErrIncomingMatchingTargetInactive) {
				acknowledged, ackErr := service.acknowledgeInactiveCurrentTarget(ctx, groupID, request.RequestedGeneration)
				if ackErr != nil {
					return ackErr
				}
				if acknowledged {
					delete(deferredGroups, groupID)
					continue
				}
				deferred = true
				continue
			}
			if errors.Is(err, persistence.ErrCatalogDisabled) {
				deferred = true
				continue
			}
			return fmt.Errorf("admit current automatic artist matching for group %s: %w", groupID, err)
		}
		quiescenceGroups[groupID] = struct{}{}
		if err := service.currentRequests.AcknowledgeCurrentRequest(ctx, groupID, request.RequestedGeneration); err != nil {
			return fmt.Errorf("acknowledge current automatic artist matching for group %s: %w", groupID, err)
		}
	}
	if deferred || len(deferredGroups) > 0 {
		return ErrIncomingMatchingReconciliationDeferred
	}
	return nil
}
