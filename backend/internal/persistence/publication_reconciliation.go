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
// obligations for existing positions, even if CURRENT and a retained first
// attempt are not yet visible. This records demand, not authority to publish.
// Producers acquire the output gate before domain locks and mutations;
// replayed receipts must not request work.
func (repository *SetupManagerRepository) RequestPublicationReconciliationWith(ctx context.Context, tx bun.Tx, epoch uuid.UUID, positions []uuid.UUID, scopes []string) error {
	return requestPublicationReconciliationWith(ctx, tx, epoch, positions, scopes)
}

func requestPublicationReconciliationWith(ctx context.Context, tx bun.Tx, epoch uuid.UUID, positions []uuid.UUID, scopes []string) error {
	_, err := recordPublicationReconciliationRequests(ctx, tx, epoch, positions, scopes)
	return err
}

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
		PositionID           uuid.UUID `bun:"position_id"`
		Generation           int64     `bun:"requested_generation"`
		EventRequiresCurrent bool      `bun:"event_requires_current"`
	}
	// Classify both kinds of ownership in one snapshot, including queued or
	// failed first attempts. Upsert in position order; a latent event cannot
	// hide ordinary demand that is still outstanding when we win the row.
	if err := tx.NewRaw(`WITH targets AS (
		SELECT rt.id AS position_id,
			NOT EXISTS (SELECT 1 FROM track_publication p WHERE p.position_id=rt.id AND p.epoch=?)
			AND NOT EXISTS (SELECT 1 FROM track_publication_attempt a
				WHERE a.position_id=rt.id AND a.epoch=? AND a.expected_generation IS NULL) AS event_requires_current
		FROM release_track rt WHERE rt.id IN (?)
	), requests AS (
		INSERT INTO publication_reconciliation_request AS r(output_epoch,position_id,requested_generation,requires_current)
		SELECT ?::uuid,position_id,1,event_requires_current FROM targets ORDER BY position_id
		ON CONFLICT (output_epoch,position_id) DO UPDATE
		SET requested_generation=r.requested_generation+1,
			requires_current=EXCLUDED.requires_current AND
				(r.requires_current OR r.reconciled_generation=r.requested_generation)
		RETURNING position_id,requested_generation
	)
	SELECT position_id,requested_generation,event_requires_current FROM requests
	JOIN targets USING(position_id) ORDER BY position_id`,
		epoch, epoch, bun.List(positions), epoch).Scan(ctx, &requests); err != nil {
		return nil, fmt.Errorf("request publication reconciliation generation: %w", err)
	}
	visible := make([]uuid.UUID, 0, len(requests))
	for _, request := range requests {
		position, generation := request.PositionID, request.Generation
		for _, scope := range scopes {
			dirty, err := tx.NewRaw(`INSERT INTO publication_reconciliation_dirty_scope(output_epoch,position_id,scope,generation)
				VALUES (?,?,?,?) ON CONFLICT (output_epoch,position_id,scope) DO UPDATE SET generation=EXCLUDED.generation`, epoch, position, scope, generation).Exec(ctx)
			if err != nil {
				return nil, fmt.Errorf("mark publication reconciliation scope dirty: %w", err)
			}
			if err := requireRowsAffected(dirty, 1, "mark publication reconciliation scope dirty"); err != nil {
				return nil, err
			}
		}
		if err := NotifyPublicationReconciliationPosition(ctx, tx, epoch, position); err != nil {
			return nil, err
		}
		// Attribute only this event's visible targets to the scan, not
		// latent events merged into already ordinary demand.
		if !request.EventRequiresCurrent {
			visible = append(visible, position)
		}
	}
	return visible, nil
}
