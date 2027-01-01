package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// IncomingMatchingCurrentRequest is a coalesced obligation to reconcile the
// current projection for one group. Generations are independent of run
// high-water marks and immutable source-event history.
type IncomingMatchingCurrentRequest struct {
	ResumeScheduledLocal bool      `bun:"resume_scheduled_local"`
	ScheduledSearchID    uuid.UUID `bun:"scheduled_search_id"`
	ScheduledCatalog     string    `bun:"scheduled_catalog"`
	LocalOnly            bool      `bun:"local_only"`
	ResumeLocal          bool      `bun:"resume_local"`
	GroupID              uuid.UUID `bun:"group_id"`
	RequestedGeneration  int64     `bun:"requested_generation"`
	ReconciledGeneration int64     `bun:"reconciled_generation"`
}

type IncomingMatchingGroupingDisposition string

const (
	IncomingMatchingGroupingReady     IncomingMatchingGroupingDisposition = "ready"
	IncomingMatchingGroupingRefresh   IncomingMatchingGroupingDisposition = "refresh"
	IncomingMatchingGroupingCoalesced IncomingMatchingGroupingDisposition = "coalesced"
	IncomingMatchingGroupingStale     IncomingMatchingGroupingDisposition = "stale"
)

var ErrIncomingMatchingAdmissionInputsChanged = fmt.Errorf("automatic matching admission inputs changed: %w", ErrIncomingMatchConflict)

// ErrIncomingMatchingGroupingDirty identifies the admission's explicit dirty
// marker check, as distinct from revision, generation and other match fences.
var ErrIncomingMatchingGroupingDirty = fmt.Errorf("matching grouping is dirty: %w", ErrIncomingMatchConflict)

// Producers may share an existing wake, but dispatch takes FOR UPDATE before
// registering its job. Keep that boundary until our new inputs are visible.
// If the pending row appeared after the statement snapshot, ON CONFLICT still
// locks it (the false predicate avoids a rewrite). If dispatch won instead,
// the row has left the partial index and we insert a successor.
const currentWakeSQL = `INSERT INTO incoming_matching_reconcile_event (id,reason)
	SELECT ?, 'current' FROM wake
	WHERE NOT EXISTS (SELECT FROM incoming_matching_reconcile_event e
		WHERE e.reason='current' AND e.state='pending' AND e.id IS DISTINCT FROM wake.owner_id
		FOR KEY SHARE)
	ON CONFLICT (reason) WHERE reason='current' AND state='pending'
	DO UPDATE SET reason=excluded.reason WHERE false`

// PrepareIncomingMatchingGrouping transfers only the executing wake, never
// a generation or a future job. Keep independent Local and scheduled wakes.
// The event fence is checked again by UPDATE if a takeover wins the row.
func (repository *SourceInventoryRepository) PrepareIncomingMatchingGrouping(
	ctx context.Context, eventID uuid.UUID, jobID int64, attempt int, epoch int64, started *time.Time,
) (IncomingMatchingGroupingDisposition, error) {
	if eventID == uuid.Nil || jobID < 1 || attempt < 1 || epoch < 1 {
		return "", fmt.Errorf("prepare matching grouping: valid delivery fence is required")
	}
	// Signal every transfer, including an existing pending successor: refresh
	// can commit after the dirty read but before this statement commits.
	var outcome IncomingMatchingGroupingDisposition
	var notifications int
	err := repository.db.NewRaw(`WITH owned AS (
			SELECT id,reason FROM incoming_matching_reconcile_event
			WHERE id=? AND state='dispatched' AND registered_job_id=? AND highest_delivery_attempt=?
				AND delivery_claimed AND delivery_epoch=? FOR UPDATE
		), completed AS (
			UPDATE incoming_matching_reconcile_event
			SET state='done',completed_at=now(),delivery_claimed=false
			WHERE id=(SELECT id FROM owned) AND state='dispatched' AND registered_job_id=? AND highest_delivery_attempt=?
				AND delivery_claimed AND delivery_epoch=?
				AND (reason IN ('analysis_success','scan_success') OR (reason='current'
					AND EXISTS (SELECT FROM river_job j WHERE j.id=registered_job_id
						AND j.kind=? AND j.queue=? AND j.priority=1 AND j.state='running'
						AND j.attempt=highest_delivery_attempt AND j.attempted_at=?
						AND j.args=jsonb_build_object('event_id',incoming_matching_reconcile_event.id)
						AND NOT jsonb_exists(j.metadata,'cancel_attempted_at') AND COALESCE(cardinality(j.errors),0)=0)
					AND `+matchingWakeMergeAllowedSQL+`))
				AND (SELECT needs_refresh FROM incoming_grouping_state WHERE singleton=true)
			RETURNING id
		), wake AS (
			SELECT id AS owner_id FROM completed
		), successor AS (
			`+currentWakeSQL+`
		), notified AS MATERIALIZED (
			SELECT pg_notify(?, '') FROM completed
		)
		SELECT CASE
			WHEN EXISTS (SELECT 1 FROM completed) THEN 'coalesced'
			WHEN NOT EXISTS (SELECT 1 FROM owned) THEN 'stale'
			WHEN (SELECT reason FROM owned)='startup' THEN 'refresh'
			WHEN NOT grouping.needs_refresh THEN 'ready'
			WHEN (SELECT reason FROM owned)='current' THEN 'refresh'
			ELSE 'stale'
		END, (SELECT count(*) FROM notified)
		FROM incoming_grouping_state grouping WHERE singleton=true`,
		eventID, jobID, attempt, epoch, jobID, attempt, epoch,
		IncomingMatchingReconcileJobKind, MatchingLocalQueue, started, uuid.New(), IncomingMatchingWakeChannel).
		Scan(ctx, &outcome, &notifications)
	if err != nil {
		return "", fmt.Errorf("prepare matching grouping: %w", err)
	}
	return outcome, nil
}

// RequestIncomingMatchingReconciliationWith records current-state obligations
// and a durable aggregate wake in the caller's transaction.
func RequestIncomingMatchingReconciliationWith(ctx context.Context, tx bun.IDB, groupIDs []uuid.UUID) error {
	if tx == nil {
		return fmt.Errorf("request incoming matching reconciliation: transaction is required")
	}
	unique := make(map[uuid.UUID]struct{}, len(groupIDs))
	for _, id := range groupIDs {
		if id == uuid.Nil {
			return fmt.Errorf("request incoming matching reconciliation: group identity is required")
		}
		unique[id] = struct{}{}
	}
	ids := make([]uuid.UUID, 0, len(unique))
	for id := range unique {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i].String() < ids[j].String() })
	if len(ids) == 0 {
		return nil
	}
	if _, err := artistSearchWrite(tx, artistSearchGenerationMutation, `INSERT INTO incoming_matching_generation (group_id, requested_generation)
		SELECT id, 1 FROM unnest(?::uuid[]) AS groups(id) ORDER BY id
		ON CONFLICT (group_id) DO UPDATE
		SET requested_generation=incoming_matching_generation.requested_generation+1, updated_at=now()`, uuidArray(ids)).Exec(ctx); err != nil {
		return fmt.Errorf("request incoming matching reconciliation: %w", err)
	}
	return wakeCurrentIncomingMatchingReconciliationWith(ctx, tx)
}

func requestAllAutomaticIncomingMatchingReconciliationWith(ctx context.Context, tx bun.IDB) error {
	result, err := artistSearchWrite(tx, artistSearchGenerationMutation, `INSERT INTO incoming_matching_generation (group_id, requested_generation)
		SELECT g.id, 1 FROM incoming_group g
		LEFT JOIN incoming_group_matching_authority a ON a.group_id=g.id
		WHERE `+automaticMatchingRequestSQL+`
		ORDER BY g.id
		ON CONFLICT (group_id) DO UPDATE
		SET requested_generation=incoming_matching_generation.requested_generation+1, updated_at=now()`).Exec(ctx)
	if err != nil {
		return fmt.Errorf("request automatic incoming matching reconciliation: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("count automatic incoming matching requests: %w", err)
	}
	if count == 0 {
		return nil
	}
	return wakeCurrentIncomingMatchingReconciliationWith(ctx, tx)
}

func wakeCurrentIncomingMatchingReconciliationWith(ctx context.Context, tx bun.IDB) error {
	if _, err := tx.NewRaw(`WITH wake AS (SELECT NULL::uuid AS owner_id) `+currentWakeSQL, uuid.New()).Exec(ctx); err != nil {
		return fmt.Errorf("wake current incoming matching reconciliation: %w", err)
	}
	// Even an existing pending event may now cover inputs committed after
	// the handoff's last grouping read. Signal that newer snapshot too.
	return notifyIncomingMatchingOnCommit(ctx, tx)
}

// A partial apply leaves its exact remainder visible to manual review only.
func (repository *SourceInventoryRepository) CurrentGroupHasActiveMembership(ctx context.Context, groupID uuid.UUID) (bool, error) {
	activity, err := ReadIncomingMembershipActivity(ctx, repository.db, groupID)
	if err != nil {
		return false, err
	}
	return len(activity.ActiveMembers) > 0 && !activity.ReviewOnly, nil
}

// An applied MB edition hides the group before a concurrent Local search
// can save its answer. Keep that search recoverable until ACK.
const pendingLocalSearchSQL = `COALESCE(catalog_apply_receipt->>'code'='musicbrainz'
	AND catalog_apply_receipt->>'generation'=requested_generation::text
	AND local_catalog_result->>'generation' IS DISTINCT FROM requested_generation::text
	AND NOT EXISTS (SELECT 1 FROM catalog_policy WHERE code='local' AND NOT enabled),false)`

// Only an actionable edit needs an independent wake. A manual decision
// retains the edit, and returning to automatic requests a new generation.
const pendingLocalEditionSQL = `pending_local_editions <> '{}'::jsonb AND requested_generation>0
	AND NOT EXISTS (SELECT FROM catalog_policy WHERE code='local' AND NOT enabled)
	AND catalog_apply_receipt->>'generation' IS DISTINCT FROM requested_generation::text
	AND EXISTS (SELECT FROM incoming_group g
		LEFT JOIN incoming_group_matching_authority a ON a.group_id=g.id
		WHERE g.id=incoming_matching_generation.group_id AND ` + automaticMatchingRequestSQL + `)`

// ReadPendingCurrentRequests returns the current obligations, never a frozen
// source-event snapshot.
func (repository *SourceInventoryRepository) ReadPendingCurrentRequests(ctx context.Context) ([]IncomingMatchingCurrentRequest, error) {
	requests := make([]IncomingMatchingCurrentRequest, 0)
	if err := repository.db.NewRaw(`SELECT group_id, requested_generation, reconciled_generation, `+pendingLocalSearchSQL+` AS resume_local
			, requested_generation=reconciled_generation AS local_only
		FROM incoming_matching_generation
		WHERE requested_generation > reconciled_generation OR (`+pendingLocalEditionSQL+`)
		ORDER BY group_id`).Scan(ctx, &requests); err != nil {
		return nil, fmt.Errorf("read pending current incoming matching requests: %w", err)
	}
	// Keep scheduled work behind interactive and first-pass work. A lost
	// wake is recoverable from the schedule even when no generation is open.
	var scheduled []IncomingMatchingCurrentRequest
	if err := repository.db.NewRaw(`SELECT s.group_id, m.requested_generation, m.reconciled_generation,
		s.delivery_id AS scheduled_search_id,s.code AS scheduled_catalog,true AS local_only,
		s.run_id IS NOT NULL AS resume_scheduled_local`+searchableIncomingSQL+`
		AND s.delivery_id IS NOT NULL AND s.generation=m.requested_generation AND s.retry_after>now()
		ORDER BY s.retry_after,s.group_id LIMIT 2`, bun.Safe("now()")).Scan(ctx, &scheduled); err != nil {
		return nil, fmt.Errorf("read scheduled catalog searches: %w", err)
	}
	// Merge only the ordinary Local edit, never another scheduled catalog.
	for _, next := range scheduled {
		if next.ScheduledCatalog != "local" {
			continue
		}
		for i, pending := range requests {
			if pending.GroupID == next.GroupID && pending.LocalOnly && pending.RequestedGeneration == next.RequestedGeneration {
				requests = append(requests[:i], requests[i+1:]...)
				break
			}
		}
	}
	return append(requests, scheduled...), nil
}

// AcknowledgeCurrentRequestWith acknowledges no more than the generation the
// consumer observed. A concurrent later request remains pending. Acknowledgment
// alone does not change mandatory artist search authority.
func (repository *SourceInventoryRepository) AcknowledgeCurrentRequestWith(ctx context.Context, tx bun.IDB, groupID uuid.UUID, observedGeneration int64) error {
	if tx == nil || groupID == uuid.Nil || observedGeneration < 1 {
		return fmt.Errorf("acknowledge current incoming matching request: valid transaction, group, and generation are required")
	}
	result, err := tx.NewRaw(`UPDATE incoming_matching_generation
		SET reconciled_generation=GREATEST(reconciled_generation, ?), updated_at=now()
		WHERE group_id=? AND requested_generation >= ? AND reconciled_generation < ?`,
		observedGeneration, groupID, observedGeneration, observedGeneration).Exec(ctx)
	if err != nil {
		return fmt.Errorf("acknowledge current incoming matching request for group %s: %w", groupID, err)
	}
	if count, err := result.RowsAffected(); err != nil {
		return err
	} else if count != 0 {
		if err := startCatalogClocksTx(ctx, tx, groupID); err != nil {
			return err
		}
		return acknowledgeScanPipelineMatching(ctx, tx, groupID, observedGeneration)
	}
	return nil
}

// AcknowledgeCurrentRequest commits only the observed obligation generation.
func (repository *SourceInventoryRepository) AcknowledgeCurrentRequest(ctx context.Context, groupID uuid.UUID, observedGeneration int64) error {
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return repository.AcknowledgeCurrentRequestWith(ctx, tx, groupID, observedGeneration)
	})
}

// AcknowledgeRemovedCurrentGroup acknowledges an observed request only when a
// fresh, locked grouping projection proves that its group was removed. A share
// lock on that projection prevents replacement or recreation until commit.
func (repository *SourceInventoryRepository) AcknowledgeRemovedCurrentGroup(ctx context.Context, groupID uuid.UUID, observedGeneration int64) (bool, error) {
	if repository == nil || groupID == uuid.Nil || observedGeneration < 1 {
		return false, fmt.Errorf("acknowledge removed current incoming group: valid group and generation are required")
	}
	var acknowledged bool
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("acknowledge removed current incoming group: lock output gate: %w", err)
		}
		var needsRefresh bool
		if err := tx.NewRaw(`SELECT needs_refresh FROM incoming_grouping_state WHERE singleton=true FOR SHARE`).Scan(ctx, &needsRefresh); err != nil {
			return fmt.Errorf("acknowledge removed current incoming group: lock grouping state: %w", err)
		}
		if needsRefresh {
			return nil
		}
		var exists bool
		if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM incoming_group WHERE id=?)`, groupID).Scan(ctx, &exists); err != nil {
			return fmt.Errorf("acknowledge removed current incoming group: check current grouping: %w", err)
		}
		if exists {
			return nil
		}
		// Unlike acknowledgment alone, this write can clear the current run.
		result, err := artistSearchWrite(tx, artistSearchGenerationMutation, `UPDATE incoming_matching_generation generation
				SET reconciled_generation=GREATEST(generation.reconciled_generation, ?),
					current_run_id=CASE WHEN EXISTS (
						SELECT 1 FROM matching_run run
						LEFT JOIN operation ON operation.id=run.operation_id
						LEFT JOIN matching_run_target target ON target.run_id=run.id AND target.group_id=generation.group_id
						WHERE run.id=generation.current_run_id
							AND run.state IN ('succeeded','failed')
							AND (operation.state IN ('succeeded','failed') OR (operation.id IS NULL AND run.state='succeeded'))
							AND (target.run_id IS NULL OR target.target_generation <= ?)
					) THEN NULL ELSE generation.current_run_id END,
					updated_at=now()
				WHERE generation.group_id=? AND generation.requested_generation >= ? AND generation.reconciled_generation < ?`,
			observedGeneration, observedGeneration, groupID, observedGeneration, observedGeneration).Exec(ctx)
		if err != nil {
			return fmt.Errorf("acknowledge removed current incoming group: %w", err)
		}
		count, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("acknowledge removed current incoming group: count acknowledged requests: %w", err)
		}
		acknowledged = count == 1
		if acknowledged {
			return acknowledgeScanPipelineMatching(ctx, tx, groupID, observedGeneration)
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return acknowledged, nil
}

// AcknowledgeRemovedActiveCurrentGroup acknowledges an observed request when a
// fresh, locked grouping projection still contains the raw group but none of its
// persisted membership remains eligible for automatic matching. It deliberately changes only the observed
// coalesced generation: the raw group and revision, publication album receipts,
// and every queued matching run or disjoint target survive unchanged.
func (repository *SourceInventoryRepository) AcknowledgeRemovedActiveCurrentGroup(ctx context.Context, groupID uuid.UUID, observedGeneration int64) (bool, error) {
	if repository == nil || groupID == uuid.Nil || observedGeneration < 1 {
		return false, fmt.Errorf("acknowledge removed active current incoming group: valid group and generation are required")
	}
	var acknowledged bool
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("acknowledge removed active current incoming group: lock output gate: %w", err)
		}
		if err := lockSourceMutationCompatibility(ctx, tx); err != nil {
			return fmt.Errorf("acknowledge removed active current incoming group: lock source mutation gate: %w", err)
		}
		if err := lockMatchingGroupSourceEvidence(ctx, tx, groupID); errors.Is(err, ErrMatchingTargetNeedsRefresh) {
			return nil
		} else if err != nil {
			return err
		}
		var needsRefresh bool
		if err := tx.NewRaw(`SELECT needs_refresh FROM incoming_grouping_state WHERE singleton=true`).Scan(ctx, &needsRefresh); err != nil {
			return fmt.Errorf("acknowledge removed active current incoming group: lock grouping state: %w", err)
		}
		if needsRefresh {
			return nil
		}
		var exists bool
		if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM incoming_group WHERE id=?)`, groupID).Scan(ctx, &exists); err != nil {
			return fmt.Errorf("acknowledge removed active current incoming group: check current grouping: %w", err)
		}
		if !exists {
			return nil
		}
		activity, err := ReadIncomingMembershipActivity(ctx, tx, groupID)
		if err != nil {
			return fmt.Errorf("acknowledge removed active current incoming group: read membership activity: %w", err)
		}
		if len(activity.ActiveMembers) > 0 && !activity.ReviewOnly {
			return nil
		}
		result, err := tx.NewRaw(`UPDATE incoming_matching_generation
				SET reconciled_generation=GREATEST(reconciled_generation, ?), updated_at=now()
				WHERE group_id=? AND requested_generation >= ? AND reconciled_generation < ?
				AND NOT (`+pendingLocalSearchSQL+`)`,
			observedGeneration, groupID, observedGeneration, observedGeneration).Exec(ctx)
		if err != nil {
			return fmt.Errorf("acknowledge removed active current incoming group: %w", err)
		}
		count, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("acknowledge removed active current incoming group: count acknowledged requests: %w", err)
		}
		acknowledged = count == 1
		if acknowledged {
			return acknowledgeScanPipelineMatching(ctx, tx, groupID, observedGeneration)
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return acknowledged, nil
}
