package persistence

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// PublicationReconciliationWakeChannel carries epoch:position wakeups after commit.
const PublicationReconciliationWakeChannel = "publication_reconciliation_wake"

// NotifyPublicationReconciliationPosition schedules a wakeup if tx commits.
func NotifyPublicationReconciliationPosition(ctx context.Context, tx bun.Tx, epoch, position uuid.UUID) error {
	if tx.Tx == nil || epoch == uuid.Nil || position == uuid.Nil {
		return fmt.Errorf("notify publication reconciliation: transaction, epoch, and position are required")
	}
	if _, err := tx.NewRaw(`SELECT pg_notify(?, ?)`, PublicationReconciliationWakeChannel, epoch.String()+":"+position.String()).Exec(ctx); err != nil {
		return fmt.Errorf("notify publication reconciliation: %w", err)
	}
	return nil
}

// RequestPublicationReconciliationWith records explicit event-driven
// obligations for positions with CURRENT or a retained first attempt. This
// records demand, not authority to publish. Producers acquire the output gate
// before domain locks and mutations; replayed receipts must not request work.
func (repository *SetupManagerRepository) RequestPublicationReconciliationWith(ctx context.Context, tx bun.Tx, epoch uuid.UUID, positions []uuid.UUID, scopes []string) error {
	return requestPublicationReconciliationWith(ctx, tx, epoch, positions, scopes)
}

func requestPublicationReconciliationWith(ctx context.Context, tx bun.Tx, epoch uuid.UUID, positions []uuid.UUID, scopes []string) error {
	_, err := recordPublicationReconciliationRequests(ctx, tx, epoch, positions, scopes)
	return err
}

// publicationReconciliationTargets includes a first attempt even if it is
// queued, failed, or awaiting recovery: it still owns the position. Read this
// set in one snapshot so first settlement cannot leave a gap between the
// attempt disappearing and CURRENT becoming visible.
const publicationReconciliationTargets = `
	SELECT position_id FROM track_publication WHERE epoch=?
	UNION ALL
	SELECT position_id FROM track_publication_attempt WHERE epoch=? AND expected_generation IS NULL`

func recordPublicationReconciliationRequests(ctx context.Context, tx bun.Tx, epoch uuid.UUID, positions []uuid.UUID, scopes []string) ([]uuid.UUID, error) {
	if tx.Tx == nil || epoch == uuid.Nil || len(positions) == 0 || len(scopes) == 0 {
		return nil, fmt.Errorf("request publication reconciliation: epoch, positions, and scopes are required")
	}
	for _, position := range positions {
		if position == uuid.Nil {
			return nil, fmt.Errorf("request publication reconciliation: position is required")
		}
	}
	scopeSet := make(map[string]struct{}, len(scopes))
	for _, scope := range scopes {
		if scope == "" || strings.TrimSpace(scope) != scope || strings.ContainsRune(scope, '\x00') {
			return nil, fmt.Errorf("request publication reconciliation: scope is required")
		}
		scopeSet[scope] = struct{}{}
	}
	scopes = make([]string, 0, len(scopeSet))
	for scope := range scopeSet {
		scopes = append(scopes, scope)
	}
	sort.Strings(scopes)
	if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
		return nil, fmt.Errorf("request publication reconciliation: acquire output admission gate: %w", err)
	}
	var currentEpoch uuid.UUID
	if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &currentEpoch); err != nil {
		return nil, fmt.Errorf("request publication reconciliation: read current output epoch: %w", err)
	}
	if currentEpoch != epoch {
		return nil, fmt.Errorf("request publication reconciliation: supplied output epoch is stale")
	}
	var requests []struct {
		PositionID uuid.UUID `bun:"position_id"`
		Generation int64     `bun:"requested_generation"`
	}
	// Acquire request rows in a consistent order when producers overlap.
	if err := tx.NewRaw(`INSERT INTO publication_reconciliation_request(output_epoch,position_id,requested_generation)
		SELECT ?::uuid, position_id, 1 FROM (`+publicationReconciliationTargets+`) target
		WHERE position_id IN (?) GROUP BY position_id ORDER BY position_id
		ON CONFLICT (output_epoch,position_id) DO UPDATE
		SET requested_generation=publication_reconciliation_request.requested_generation+1
		RETURNING position_id,requested_generation`, epoch, epoch, epoch, bun.List(positions)).Scan(ctx, &requests); err != nil {
		return nil, fmt.Errorf("request publication reconciliation generation: %w", err)
	}
	requested := make([]uuid.UUID, 0, len(requests))
	for _, request := range requests {
		position, generation := request.PositionID, request.Generation
		for _, scope := range scopes {
			if _, err := tx.NewRaw(`INSERT INTO publication_reconciliation_dirty_scope(output_epoch,position_id,scope,generation)
				VALUES (?,?,?,?) ON CONFLICT (output_epoch,position_id,scope) DO UPDATE SET generation=EXCLUDED.generation`, epoch, position, scope, generation).Exec(ctx); err != nil {
				return nil, fmt.Errorf("mark publication reconciliation scope dirty: %w", err)
			}
		}
		if err := NotifyPublicationReconciliationPosition(ctx, tx, epoch, position); err != nil {
			return nil, err
		}
		requested = append(requested, position)
	}
	return requested, nil
}
