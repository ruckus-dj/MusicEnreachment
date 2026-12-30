package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/uptrace/bun"
)

const IncomingMatchingReconcileJobKind = "incoming_matching_reconcile_v1"

// IncomingMatchingWakeChannel carries commit notifications, not work. The
// grouping marker and reconciliation outbox remain the durable source of truth.
const IncomingMatchingWakeChannel = "melotrove_incoming_matching"

func notifyIncomingMatchingOnCommit(ctx context.Context, tx bun.IDB) error {
	if _, err := tx.NewRaw(`SELECT pg_notify(?, '')`, IncomingMatchingWakeChannel).Exec(ctx); err != nil {
		return fmt.Errorf("notify incoming matching handoff: %w", err)
	}
	return nil
}

type IncomingMatchingReconciliationClaimOutcome int

const (
	IncomingMatchingReconciliationNotClaimed IncomingMatchingReconciliationClaimOutcome = iota
	IncomingMatchingReconciliationClaimed
	IncomingMatchingReconciliationBusy
)

// IncomingMatchingReconcileJobArgs carries only the durable event identity.
type IncomingMatchingReconcileJobArgs struct {
	EventID uuid.UUID `json:"event_id"`
}

func (IncomingMatchingReconcileJobArgs) Kind() string { return IncomingMatchingReconcileJobKind }

// InsertOpts routes event deliveries to the local matching pool. Its worker
// performs the current-generation reconcile, fallback calculation, layout
// apply, and settlement; that substantive matching must not occupy a
// lightweight dispatch slot.
func (IncomingMatchingReconcileJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: MatchingLocalQueue}
}

type IncomingMatchingReconcileEvent struct {
	bun.BaseModel          `bun:"table:incoming_matching_reconcile_event"`
	ID                     uuid.UUID  `bun:"id,pk,type:uuid"`
	SourceOperationID      *uuid.UUID `bun:"source_operation_id,type:uuid,nullzero"`
	OriginalAttempt        *int       `bun:"source_attempt,nullzero"`
	Reason                 string     `bun:"reason"`
	State                  string     `bun:"state"`
	RegisteredJobID        *int64     `bun:"registered_job_id,nullzero"`
	DeliveryEpoch          int64      `bun:"delivery_epoch"`
	HighestDeliveryAttempt int        `bun:"highest_delivery_attempt"`
	DeliveryClaimed        bool       `bun:"delivery_claimed"`
	CreatedAt              time.Time  `bun:"created_at"`
	DispatchedAt           *time.Time `bun:"dispatched_at,nullzero"`
	CompletedAt            *time.Time `bun:"completed_at,nullzero"`
}

// GetIncomingMatchingReconciliationEvent returns the event and its delivery state.
func (repository *SourceInventoryRepository) GetIncomingMatchingReconciliationEvent(ctx context.Context, eventID uuid.UUID) (*IncomingMatchingReconcileEvent, error) {
	if eventID == uuid.Nil {
		return nil, fmt.Errorf("get incoming matching reconciliation event: event identity is required")
	}
	event := new(IncomingMatchingReconcileEvent)
	if err := repository.db.NewSelect().Model(event).Where("id = ?", eventID).Scan(ctx); err != nil {
		return nil, fmt.Errorf("get incoming matching reconciliation event: %w", err)
	}
	return event, nil
}

// DispatchPendingMatchingReconciliations registers each event and records its
// exact River job identity in the same transaction. A terminal or missing River
// delivery is replaced while preserving the event and fencing prior claims.
func (repository *SourceInventoryRepository) DispatchPendingMatchingReconciliations(ctx context.Context, client RiverInserter, loggers ...*slog.Logger) error {
	logger := slog.Default()
	if len(loggers) > 0 && loggers[0] != nil {
		logger = loggers[0]
	}
	return repository.dispatchMatchingReconciliations(ctx, client, logger, true, 0, 0)
}

// RecoverMatchingReconciliationBatch re-delivers at most one page of existing
// obligations when a notification is lost. Concurrent dispatchers own skipped rows.
func (repository *SourceInventoryRepository) RecoverMatchingReconciliationBatch(ctx context.Context, client RiverInserter, logger *slog.Logger) error {
	const batchSize = 128
	return repository.dispatchMatchingReconciliations(ctx, client, logger, true, 0, batchSize)
}

// RecoverMatchingReconciliationForTerminalJob replaces only the outbox
// delivery registered to this terminal River job.
func (repository *SourceInventoryRepository) RecoverMatchingReconciliationForTerminalJob(ctx context.Context, client RiverInserter, jobID int64) error {
	if jobID < 1 {
		return fmt.Errorf("recover matching reconciliation: invalid River job ID")
	}
	return repository.dispatchMatchingReconciliations(ctx, client, nil, true, jobID, 0)
}

// DispatchNewMatchingReconciliations dispatches new outbox events and
// releases obsolete Local waits. It does not replace existing deliveries.
func (repository *SourceInventoryRepository) DispatchNewMatchingReconciliations(ctx context.Context, client RiverInserter) error {
	return errors.Join(repository.dispatchMatchingReconciliations(ctx, client, nil, false, 0, 0),
		recoverReleasedLocalApplies(ctx, repository.db, client))
}

func (repository *SourceInventoryRepository) dispatchMatchingReconciliations(ctx context.Context, client RiverInserter, logger *slog.Logger, recoverDeliveries bool, jobID int64, limit int) error {
	if client == nil {
		return fmt.Errorf("dispatch matching reconciliations: River client is required")
	}
	// Keep the aggregate wake pending while grouping is dirty so subsequent
	// source deliveries have a single durable successor. Do not hold up
	// source events or exact replacement of previously registered deliveries.
	const pending = `(e.state='pending' AND (e.reason<>'current' OR NOT (
		SELECT needs_refresh FROM incoming_grouping_state WHERE singleton=true)))`
	query := `SELECT e.* FROM incoming_matching_reconcile_event AS e WHERE ` + pending
	var args []any
	if recoverDeliveries {
		query = `SELECT e.* FROM incoming_matching_reconcile_event AS e
			LEFT JOIN river_job AS r ON r.id=e.registered_job_id
			WHERE (? = 0 AND ` + pending + `) OR (e.state='dispatched'
				AND (? = 0 OR e.registered_job_id=?)
				AND (r.id IS NULL OR r.state IN ('cancelled','discarded','completed')))`
		args = []any{jobID, jobID, jobID}
	}
	query += ` ORDER BY e.created_at,e.id`
	if limit > 0 {
		query += ` LIMIT ? FOR UPDATE OF e SKIP LOCKED`
		args = append(args, limit)
	} else {
		query += ` FOR UPDATE OF e`
	}
	return repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		rows := make([]IncomingMatchingReconcileEvent, 0)
		if err := tx.NewRaw(query, args...).Scan(ctx, &rows); err != nil {
			return fmt.Errorf("dispatch matching reconciliations: lock eligible events: %w", err)
		}
		for _, event := range rows {
			replacement := event.State == "dispatched"
			if replacement {
				// The candidate query is only a scheduling hint. Lock and re-read the
				// exact registered delivery before replacing it, since River may have
				// advanced it since the candidate snapshot was read.
				var riverState string
				err := sql.ErrNoRows
				if event.RegisteredJobID != nil {
					err = tx.NewRaw(`SELECT state FROM river_job WHERE id=? FOR UPDATE`, *event.RegisteredJobID).Scan(ctx, &riverState)
				}
				if err != nil && err != sql.ErrNoRows {
					return fmt.Errorf("dispatch matching reconciliation event %s: read registered River job: %w", event.ID, err)
				}
				if err == nil && riverState != "cancelled" && riverState != "discarded" && riverState != "completed" {
					continue
				}
				if err == nil && riverState == "completed" && logger != nil {
					logger.WarnContext(ctx, "completed River delivery remains dispatched in matching reconciliation outbox",
						slog.String("event_id", event.ID.String()), slog.Int64("river_job_id", *event.RegisteredJobID))
				}
			}
			result, err := client.InsertTx(ctx, tx.Tx, IncomingMatchingReconcileJobArgs{EventID: event.ID}, &river.InsertOpts{MaxAttempts: 20})
			if err != nil {
				return fmt.Errorf("dispatch matching reconciliation event %s: %w", event.ID, err)
			}
			if result == nil || result.Job == nil || result.Job.ID < 1 {
				return fmt.Errorf("dispatch matching reconciliation event %s: River returned no registered job identity", event.ID)
			}
			query := `UPDATE incoming_matching_reconcile_event SET state='dispatched',registered_job_id=?,dispatched_at=now(),highest_delivery_attempt=0,delivery_claimed=false WHERE id=? AND state='pending'`
			if replacement {
				query = `UPDATE incoming_matching_reconcile_event SET state='dispatched',registered_job_id=?,dispatched_at=now(),delivery_epoch=delivery_epoch+1,highest_delivery_attempt=0,delivery_claimed=false WHERE id=? AND state='dispatched'`
			}
			if _, err := tx.NewRaw(query, result.Job.ID, event.ID).Exec(ctx); err != nil {
				return fmt.Errorf("dispatch matching reconciliation event %s: record job: %w", event.ID, err)
			}
		}
		return nil
	})
}

// ClaimIncomingMatchingReconciliationDelivery fences any future consumer's
// work against stale River leases while leaving the original event identity intact.
func (repository *SourceInventoryRepository) ClaimIncomingMatchingReconciliationDelivery(ctx context.Context, eventID uuid.UUID, registeredJobID int64, riverAttempt int) (int64, bool, error) {
	epoch, outcome, err := repository.ClaimIncomingMatchingReconciliationDeliveryWithOutcome(ctx, eventID, registeredJobID, riverAttempt)
	return epoch, outcome == IncomingMatchingReconciliationClaimed, err
}

// ClaimIncomingMatchingReconciliationDeliveryWithOutcome distinguishes an
// active delivery from stale or completed work so consumers can snooze rather
// than exhaust River retries while another delivery owns the event.
func (repository *SourceInventoryRepository) ClaimIncomingMatchingReconciliationDeliveryWithOutcome(ctx context.Context, eventID uuid.UUID, registeredJobID int64, riverAttempt int) (int64, IncomingMatchingReconciliationClaimOutcome, error) {
	if eventID == uuid.Nil || registeredJobID < 1 || riverAttempt < 1 {
		return 0, IncomingMatchingReconciliationNotClaimed, fmt.Errorf("claim matching reconciliation delivery: valid event, job, and River attempt identities are required")
	}
	var epoch int64
	outcome := IncomingMatchingReconciliationNotClaimed
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var event struct {
			State                  string `bun:"state"`
			RegisteredJobID        *int64 `bun:"registered_job_id"`
			HighestDeliveryAttempt int    `bun:"highest_delivery_attempt"`
			DeliveryClaimed        bool   `bun:"delivery_claimed"`
		}
		if err := tx.NewRaw(`SELECT state,registered_job_id,highest_delivery_attempt,delivery_claimed FROM incoming_matching_reconcile_event WHERE id=? FOR UPDATE`, eventID).Scan(ctx, &event); err != nil {
			return fmt.Errorf("claim matching reconciliation delivery: read event: %w", err)
		}
		if event.State != "dispatched" || event.RegisteredJobID == nil || *event.RegisteredJobID != registeredJobID || event.HighestDeliveryAttempt > riverAttempt {
			return nil
		}
		if event.HighestDeliveryAttempt == riverAttempt && event.DeliveryClaimed {
			outcome = IncomingMatchingReconciliationBusy
			return nil
		}
		result, err := tx.NewRaw(`UPDATE incoming_matching_reconcile_event
			SET delivery_epoch=delivery_epoch+1, highest_delivery_attempt=?, delivery_claimed=true
			WHERE id=? AND state='dispatched' AND registered_job_id=?
			AND highest_delivery_attempt<=? AND (highest_delivery_attempt<? OR NOT delivery_claimed)
			RETURNING delivery_epoch`, riverAttempt, eventID, registeredJobID, riverAttempt, riverAttempt).Exec(ctx)
		if err != nil {
			return fmt.Errorf("claim matching reconciliation delivery: %w", err)
		}
		rows, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if rows == 1 {
			outcome = IncomingMatchingReconciliationClaimed
			if err := tx.NewRaw(`SELECT delivery_epoch FROM incoming_matching_reconcile_event WHERE id=?`, eventID).Scan(ctx, &epoch); err != nil {
				return err
			}
		}
		return nil
	})
	return epoch, outcome, err
}

// MarkIncomingMatchingReconciliationComplete is a fenced completion hook for
// the eventual consumer; only successful consumer work should call it.
func (repository *SourceInventoryRepository) MarkIncomingMatchingReconciliationComplete(ctx context.Context, eventID uuid.UUID, registeredJobID int64, riverAttempt int, epoch int64) (bool, error) {
	if eventID == uuid.Nil || registeredJobID < 1 || riverAttempt < 1 || epoch < 1 {
		return false, fmt.Errorf("complete matching reconciliation: valid delivery fence is required")
	}
	result, err := repository.db.NewRaw(`UPDATE incoming_matching_reconcile_event SET state='done',completed_at=now(),delivery_claimed=false WHERE id=? AND state='dispatched' AND registered_job_id=? AND highest_delivery_attempt=? AND delivery_claimed AND delivery_epoch=?`, eventID, registeredJobID, riverAttempt, epoch).Exec(ctx)
	if err != nil {
		return false, fmt.Errorf("complete matching reconciliation: %w", err)
	}
	rows, err := result.RowsAffected()
	return rows == 1, err
}

// ReleaseIncomingMatchingReconciliationClaim makes a failed River delivery
// claimable again without changing the registered job or highest attempt fence.
func (repository *SourceInventoryRepository) ReleaseIncomingMatchingReconciliationClaim(ctx context.Context, eventID uuid.UUID, registeredJobID int64, riverAttempt int, epoch int64) (bool, error) {
	if eventID == uuid.Nil || registeredJobID < 1 || riverAttempt < 1 || epoch < 1 {
		return false, fmt.Errorf("release matching reconciliation claim: valid delivery fence is required")
	}
	result, err := repository.db.NewRaw(`UPDATE incoming_matching_reconcile_event SET delivery_claimed=false
		WHERE id=? AND state='dispatched' AND registered_job_id=? AND highest_delivery_attempt=? AND delivery_claimed AND delivery_epoch=?`, eventID, registeredJobID, riverAttempt, epoch).Exec(ctx)
	if err != nil {
		return false, fmt.Errorf("release matching reconciliation claim: %w", err)
	}
	rows, err := result.RowsAffected()
	return rows == 1, err
}

func insertIncomingMatchingReconcileEvent(ctx context.Context, tx bun.IDB, operation *Operation, reason string) error {
	if operation == nil || operation.ID == uuid.Nil || operation.Attempt < 1 || (reason != "analysis_success" && reason != "scan_success") {
		return fmt.Errorf("insert matching reconciliation event: valid source identity and reason are required")
	}
	result, err := tx.NewRaw(`INSERT INTO incoming_matching_reconcile_event
		(id,source_operation_id,source_attempt,reason)
		VALUES (?,?,?,?) ON CONFLICT (source_operation_id,source_attempt,reason) WHERE reason IN ('analysis_success','scan_success') DO NOTHING`,
		uuid.New(), operation.ID, operation.Attempt, reason).Exec(ctx)
	if err != nil {
		return fmt.Errorf("insert matching reconciliation event: %w", err)
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("count inserted matching reconciliation events: %w", err)
	}
	if inserted == 0 {
		return nil
	}
	return notifyIncomingMatchingOnCommit(ctx, tx)
}
