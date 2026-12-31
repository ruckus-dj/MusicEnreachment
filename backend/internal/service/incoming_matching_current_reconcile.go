package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/google/uuid"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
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
	PrepareIncomingMatchingGrouping(context.Context, uuid.UUID, int64, int, int64, *time.Time) (persistence.IncomingMatchingGroupingDisposition, error)
	CoalesceReadyMatchingWakes(context.Context, uuid.UUID, int64, int, int64, time.Time) error
}

// ErrIncomingMatchingDeliverySettled means that no worker completion or claim
// release is required: grouping coalesced the wake, or its delivery fence moved.
var ErrIncomingMatchingDeliverySettled = errors.New("incoming matching delivery already settled")

// Keep only the last conflict in the error chain. Earlier groups must not
// affect the dirty-grouping recheck or the worker's retry decision.
type mixedMatchingConflicts struct{ error }

func (e mixedMatchingConflicts) Unwrap() error { return e.error }

func IncomingMatchingConflictReason(err error) string {
	var mixed mixedMatchingConflicts
	switch {
	case errors.As(err, &mixed):
		return "reason_unknown"
	case errors.Is(err, ErrIncomingMatchingSearchBusy), errors.Is(err, persistence.ErrSecondaryCatalogBusy):
		return "resource_busy"
	case deliverydiagnostic.HasInputChange(err):
		return "inputs_changed"
	case errors.Is(err, persistence.ErrIncomingGroupingConflict), errors.Is(err, persistence.ErrIncomingMatchConflict):
		return "reason_unknown"
	default:
		return ""
	}
}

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
	// Only independent dirty deliveries still need to wait in this worker.
	if disposition == persistence.IncomingMatchingGroupingRefresh {
		return service.reconcileCurrent(ctx, delivery, true)
	}
	err = service.reconcileCurrent(ctx, delivery, false)
	var mixed mixedMatchingConflicts
	if errors.Is(err, persistence.ErrIncomingMatchingGroupingDirty) && !errors.As(err, &mixed) &&
		deliverydiagnostic.SQLStateOf(err) == "" && deliverydiagnostic.FactsOf(err).SQLState == "" {
		// Invalidation won after the clean preflight. Recheck only this
		// explicit fence result, never a generic matching conflict.
		if _, prepareErr := prepareIncomingMatchingGrouping(ctx, preparation, delivery); prepareErr != nil {
			return prepareErr
		}
	}
	return err
}

func prepareIncomingMatchingGrouping(ctx context.Context, repository incomingMatchingGroupingPreparation, delivery IncomingMatchingReconcileDelivery) (persistence.IncomingMatchingGroupingDisposition, error) {
	outcome, err := repository.PrepareIncomingMatchingGrouping(ctx, delivery.EventID, delivery.RiverJobID, delivery.RiverAttempt, delivery.Epoch, delivery.AttemptedAt)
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
	// Only this pre-read boundary covers every transferred wake. Later
	// arrivals must own a separate delivery even while this pass is running.
	if outbox, ok := service.currentRequests.(incomingMatchingGroupingPreparation); ok && delivery.AttemptedAt != nil {
		if err := outbox.CoalesceReadyMatchingWakes(ctx, delivery.EventID, delivery.RiverJobID, delivery.RiverAttempt, delivery.Epoch, *delivery.AttemptedAt); err != nil {
			return err
		}
	}
	requests, err := service.currentRequests.ReadPendingCurrentRequests(ctx)
	if err != nil {
		return fmt.Errorf("read current incoming matching requests: %w", err)
	}
	if len(requests) == 0 {
		return nil
	}
	// Scope only the read. A group can have distinct generations, Local
	// continuations and scheduled searches in the same delivery.
	ids := make([]uuid.UUID, 0, len(requests))
	seen := make(map[uuid.UUID]bool, len(requests))
	for _, request := range requests {
		if !seen[request.GroupID] {
			seen[request.GroupID] = true
			ids = append(ids, request.GroupID)
		}
	}
	snapshot, err := service.snapshots.MatchingReconcileSnapshot(ctx, ids...)
	if err != nil {
		return fmt.Errorf("read persisted incoming matching projection: %w", err)
	}
	// An edit and a scheduled MusicBrainz search for the same group are
	// distinct obligations. Keep primary work first without losing either.
	sort.SliceStable(requests, func(i, j int) bool {
		left, right := requests[i], requests[j]
		if (left.ScheduledCatalog == "") != (right.ScheduledCatalog == "") {
			return left.ScheduledCatalog == ""
		}
		if left.GroupID == right.GroupID {
			// Publish Local evidence before admitting the asynchronous MB branch.
			return left.ScheduledCatalog < right.ScheduledCatalog
		}
		return bytes.Compare(left.GroupID[:], right.GroupID[:]) < 0
	})
	groups := make(map[uuid.UUID]persistence.IncomingMatchingReconcileGroup, len(snapshot.Groups))
	for _, group := range snapshot.Groups {
		groups[group.Group.ID] = group
	}
	deferred := false
	var conflict error
	var conflictSQLState string
	var mixed bool
	for i, request := range requests {
		ctx := deliverydiagnostic.WithRequestOrdinal(ctx, i+1, request.RequestedGeneration)
		groupID := request.GroupID
		group, exists := groups[groupID]
		// Local edit and scheduled delivery have separate composition
		// guards. A return to automatic only restores ordinary requests.
		if exists && group.Group.Manual && (request.LocalOnly || request.ScheduledCatalog != "" || request.ResumeScheduledLocal) {
			continue
		}
		if request.LocalOnly && (!exists || !automaticMatchingRequested(group) || len(group.Group.UnreadyMembers) != 0) {
			continue
		}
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
		if !automaticMatchingRequested(group) {
			if observer, ok := service.currentRequests.(incomingMatchingPipelineObserver); ok {
				if err := observer.ObserveScanPipelineMatchingBlock(ctx, groupID, request.RequestedGeneration); err != nil {
					return err
				}
			}
			// Manual ownership is not an automatic admission and remains pending
			// until an explicit return-to-automatic action issues a new request.
			continue
		}
		if request.ResumeLocal && service.localFallback != nil && service.localCatalog != nil {
			// A previous delivery applied MB before Local finished. Never
			// readmit MB or change the winner while recovering that answer.
			_, _, err := service.searchLocalCatalog(ctx, groupID, request.RequestedGeneration, true)
			switch {
			case err == nil, errors.Is(err, persistence.ErrCatalogDisabled), errors.Is(err, persistence.ErrLateLocalTargetChanged):
				// Only this observed generation is settled. A changed target
				// cannot supply evidence for the original publication.
			case errors.Is(err, persistence.ErrMatchingTargetNeedsRefresh), errors.Is(err, persistence.ErrMatchingLocalCatalogLocked),
				errors.Is(err, persistence.ErrIncomingMatchingTargetInactive), errors.Is(err, persistence.ErrIncomingMatchConflict):
				deferred = true
				continue
			default:
				return err
			}
			if err := service.currentRequests.AcknowledgeCurrentRequest(ctx, groupID, request.RequestedGeneration); err != nil {
				return err
			}
			continue
		}
		active, err := service.currentRequests.CurrentGroupHasActiveMembership(ctx, groupID)
		if err != nil {
			return fmt.Errorf("check active current incoming membership for group %s: %w", groupID, err)
		}
		if !active && request.LocalOnly {
			continue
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
		captures := flattenReconcileCaptures(group)
		if request.LocalOnly && (len(captures) == 0 || !matchingGroupAudioReady(captures)) {
			continue
		}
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
		if request.ResumeScheduledLocal {
			err = service.localFallback.ResumeScheduledLocal(ctx, groupID, request.RequestedGeneration, request.ScheduledSearchID)
		} else if request.ScheduledCatalog == "musicbrainz" {
			scheduled := delivery
			scheduled.scheduledSearchID = request.ScheduledSearchID
			err = service.searchCurrentCatalogs(ctx, group, captures, scheduled, request.RequestedGeneration)
		} else if request.LocalOnly {
			// A Local write never reopens identification or external searches.
			err = service.reviewLocalEditions(ctx, groupID, request.RequestedGeneration)
		} else {
			err = service.searchCurrentCatalogs(ctx, group, captures, delivery, request.RequestedGeneration)
		}
		matchConflict := errors.Is(err, persistence.ErrIncomingMatchConflict)
		skipScheduled := request.ScheduledCatalog != "" && (matchConflict ||
			errors.Is(err, ErrIncomingMatchingReconciliationDeferred) || errors.Is(err, persistence.ErrMatchingLocalCatalogLocked))
		var state string
		if matchConflict || skipScheduled {
			state = deliverydiagnostic.SQLStateOf(err)
			if state == "" {
				state = deliverydiagnostic.FactsOf(err).SQLState
			}
			if state != "" {
				deliverydiagnostic.ReportConflictSQLState(ctx, state, false)
			}
		}
		if skipScheduled {
			continue
		}
		if request.LocalOnly && (errors.Is(err, persistence.ErrIncomingMatchingTargetInactive) ||
			errors.Is(err, persistence.ErrCatalogDisabled) || errors.Is(err, persistence.ErrMatchingTargetNeedsRefresh)) {
			continue
		}
		if matchConflict {
			// A competing delivery can finish immediately. Keep processing
			// other groups and preserve the worker's short conflict retry.
			if conflict != nil && (IncomingMatchingConflictReason(conflict) != IncomingMatchingConflictReason(err) ||
				errors.Is(conflict, persistence.ErrIncomingMatchingGroupingDirty) != errors.Is(err, persistence.ErrIncomingMatchingGroupingDirty)) {
				mixed = true
			}
			if state != "" {
				conflictSQLState = state
			}
			conflict = err
			continue
		}
		if errors.Is(err, persistence.ErrIncomingMatchingTargetInactive) {
			acknowledged, ackErr := service.acknowledgeInactiveCurrentTarget(ctx, groupID, request.RequestedGeneration)
			if ackErr != nil {
				return ackErr
			}
			if !acknowledged {
				deferred = true
			}
			continue
		}
		if errors.Is(err, ErrIdentificationPending) || errors.Is(err, persistence.ErrSourceAnalysisStale) ||
			errors.Is(err, ErrIncomingMatchingReconciliationDeferred) || errors.Is(err, persistence.ErrCatalogDisabled) ||
			errors.Is(err, persistence.ErrMatchingTargetNeedsRefresh) ||
			errors.Is(err, persistence.ErrMatchingLocalCatalogLocked) {
			deferred = true
			continue
		}
		if err != nil {
			return fmt.Errorf("search automatic catalogs for group %s: %w", groupID, err)
		}
		if !request.LocalOnly {
			quiescenceGroups[groupID] = struct{}{}
		}
	}
	if conflict != nil {
		if mixed {
			conflict = mixedMatchingConflicts{conflict}
		}
		// Retain the diagnostic without adding earlier errors to the retry decision.
		if conflictSQLState != "" && deliverydiagnostic.SQLStateOf(conflict) == "" {
			reason := "database_error"
			if deliverydiagnostic.IsContentionSQLState(conflictSQLState) {
				reason = "database_contention"
			}
			conflict = deliverydiagnostic.WithFacts(conflict, deliverydiagnostic.Facts{Reason: reason, SQLState: conflictSQLState})
		}
		return errors.Join(ErrIncomingMatchingReconciliationDeferred, conflict)
	}
	if deferred {
		return ErrIncomingMatchingReconciliationDeferred
	}
	return nil
}

// MusicBrainz acquisition continues in River. Admission is not a completed search.
func (service *IncomingMatchingReconciliation) admitCurrentMusicBrainz(ctx context.Context, group persistence.IncomingMatchingReconcileGroup, delivery IncomingMatchingReconcileDelivery, generation int64) error {
	groupID := group.Group.ID
	plan, err := PlanIncomingMatchingReconcile(persistence.IncomingMatchingReconcileSnapshot{
		Groups: []persistence.IncomingMatchingReconcileGroup{group},
	})
	if err != nil {
		return err
	}
	if len(plan.Fallbacks) != 0 {
		return service.admitFallback(ctx, plan.Fallbacks[0], delivery, generation)
	}
	if len(plan.Artists) == 0 {
		return ErrIncomingMatchingReconciliationDeferred
	}
	target := plan.Artists[0]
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
		RequestGeneration: generation, ScheduledSearchID: delivery.scheduledSearchID,
	}
	_, err = service.admissions.AdmitAutomaticArtistMatchingRun(ctx, service.river, admission)
	return err
}
