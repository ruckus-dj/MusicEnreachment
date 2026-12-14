package persistence

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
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
	return recordPublicationReconciliationBatch(ctx, tx, epoch, positions, nil, scopes)
}

const absentPublicationRequestGeneration int64 = -1

// recordObservedPublicationReconciliationRequests records demand only for the
// observed request generations (-1 means no request row). The caller must roll
// back the entire transaction on error, including on a partial match.
func recordObservedPublicationReconciliationRequests(ctx context.Context, tx bun.Tx, epoch uuid.UUID, observed map[uuid.UUID]int64, scopes []string) ([]uuid.UUID, error) {
	positions := make([]uuid.UUID, 0, len(observed))
	for position, generation := range observed {
		if generation < absentPublicationRequestGeneration {
			return nil, fmt.Errorf("request publication reconciliation: invalid observed generation %d", generation)
		}
		positions = append(positions, position)
	}
	slices.SortFunc(positions, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	generations := make([]int64, len(positions))
	for i, position := range positions {
		generations[i] = observed[position]
	}
	return recordPublicationReconciliationBatch(ctx, tx, epoch, positions, generations, scopes)
}

func recordPublicationReconciliationBatch(ctx context.Context, tx bun.Tx, epoch uuid.UUID, positions []uuid.UUID, generations []int64, scopes []string) ([]uuid.UUID, error) {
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
	if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
		return nil, fmt.Errorf("request publication reconciliation: acquire output admission gate: %w", err)
	}
	var currentEpoch uuid.UUID
	if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &currentEpoch); err != nil {
		return nil, fmt.Errorf("request publication reconciliation: read current output epoch: %w", err)
	}
	if currentEpoch != epoch {
		if generations != nil {
			return nil, fmt.Errorf("request publication reconciliation: supplied output epoch is stale: %w", ErrPublicationAdmissionConflict)
		}
		return nil, fmt.Errorf("request publication reconciliation: supplied output epoch is stale")
	}
	var requests []struct {
		PositionID           uuid.UUID `bun:"position_id"`
		EventRequiresCurrent bool      `bun:"event_requires_current"`
		DirtyScopeCount      int64     `bun:"dirty_scope_count"`
	}
	// Classify both kinds of ownership in one snapshot, including queued or
	// failed first attempts. A latent event cannot hide ordinary demand that
	// is still outstanding when we win the row.
	const eligibility = `NOT EXISTS (SELECT 1 FROM track_publication p WHERE p.position_id=rt.id AND p.epoch=?)
			AND NOT EXISTS (SELECT 1 FROM track_publication_attempt a
				WHERE a.position_id=rt.id AND a.epoch=? AND a.expected_generation IS NULL) AS event_requires_current`
	const dirtyScopes = `, dirty_scopes AS (
		INSERT INTO publication_reconciliation_dirty_scope(output_epoch,position_id,scope,generation)
		SELECT output_epoch,position_id,scope,requested_generation
		FROM requests CROSS JOIN unnest(ARRAY[?]::text[]) AS scopes(scope)
		ORDER BY position_id,scope COLLATE "C"
		ON CONFLICT (output_epoch,position_id,scope) DO UPDATE SET generation=EXCLUDED.generation
		RETURNING 1
	)
	SELECT position_id,event_requires_current,(SELECT count(*) FROM dirty_scopes) AS dirty_scope_count FROM requests
	JOIN targets USING(position_id) ORDER BY position_id`

	var err error
	if generations == nil {
		err = tx.NewRaw(`WITH targets AS (
			SELECT rt.id AS position_id,`+eligibility+`
			FROM release_track rt WHERE rt.id IN (?)
		), requests AS (
			INSERT INTO publication_reconciliation_request AS r(output_epoch,position_id,requested_generation,requires_current)
			SELECT ?::uuid,position_id,1,event_requires_current FROM targets ORDER BY position_id
			ON CONFLICT (output_epoch,position_id) DO UPDATE
			SET requested_generation=r.requested_generation+1,
				requires_current=EXCLUDED.requires_current AND
					(r.requires_current OR r.reconciled_generation=r.requested_generation)
			RETURNING output_epoch,position_id,requested_generation
		)`+dirtyScopes, epoch, epoch, bun.List(positions), epoch, bun.List(scopes)).Scan(ctx, &requests)
	} else {
		// A generation observation can only update the observed row, never
		// insert if it was concurrently removed. For absence, the snapshot
		// excludes existing rows and the unique index catches racing inserts.
		err = tx.NewRaw(`WITH targets AS (
			SELECT rt.id AS position_id,observed.generation,`+eligibility+`
			FROM unnest(ARRAY[?]::uuid[], ARRAY[?]::bigint[]) AS observed(position_id,generation)
			JOIN release_track rt ON rt.id=observed.position_id
		), updated AS (
			UPDATE publication_reconciliation_request AS r
			SET requested_generation=r.requested_generation+1,
				requires_current=t.event_requires_current AND
					(r.requires_current OR r.reconciled_generation=r.requested_generation)
			FROM targets t
			WHERE r.output_epoch=? AND r.position_id=t.position_id
				AND t.generation>=0 AND r.requested_generation=t.generation
			RETURNING r.output_epoch,r.position_id,r.requested_generation
		), inserted AS (
			INSERT INTO publication_reconciliation_request(output_epoch,position_id,requested_generation,requires_current)
			SELECT ?::uuid,t.position_id,1,t.event_requires_current FROM targets t
			WHERE t.generation=? AND NOT EXISTS (
				SELECT 1 FROM publication_reconciliation_request r WHERE r.output_epoch=? AND r.position_id=t.position_id
			)
			ORDER BY t.position_id
			ON CONFLICT (output_epoch,position_id) DO NOTHING
			RETURNING output_epoch,position_id,requested_generation
		), requests AS (
			SELECT * FROM updated UNION ALL SELECT * FROM inserted
		)`+dirtyScopes, epoch, epoch, bun.List(positions), bun.List(generations),
			epoch, epoch, absentPublicationRequestGeneration, epoch, bun.List(scopes)).Scan(ctx, &requests)
	}
	if err != nil {
		var pgErr *pgconn.PgError
		if generations != nil && errors.As(err, &pgErr) {
			// The UPDATE can visit rows in planner order despite sorted
			// inputs. Treat competing writers as a retry of the whole tx.
			switch pgErr.Code {
			case "40P01", "40001":
				return nil, fmt.Errorf("request publication reconciliation: %w: %w", ErrPublicationAdmissionConflict, err)
			case "23503":
				if pgErr.ConstraintName == "publication_reconciliation_request_position_id_fkey" {
					return nil, fmt.Errorf("request publication reconciliation: position was deleted: %w", ErrPublicationAdmissionConflict)
				}
			}
		}
		return nil, fmt.Errorf("request publication reconciliation generation and dirty scopes: %w", err)
	}
	// Both observed mutation branches return disjoint subsets of the unique
	// observed positions. Count every returned row, including latent targets.
	if generations != nil && len(requests) != len(positions) {
		return nil, fmt.Errorf("request publication reconciliation: matched %d of %d observed positions: %w",
			len(requests), len(positions), ErrPublicationAdmissionConflict)
	}
	visible := make([]uuid.UUID, 0, len(requests))
	if len(requests) == 0 {
		return visible, nil
	}
	if count, expected := requests[0].DirtyScopeCount, int64(len(requests))*int64(len(scopes)); count != expected {
		return nil, fmt.Errorf("mark publication reconciliation scope dirty affected %d rows, expected %d", count, expected)
	}
	wakePositions := make([]uuid.UUID, 0, len(requests))
	for _, request := range requests {
		wakePositions = append(wakePositions, request.PositionID)
		// Attribute only this event's visible targets to the scan, not
		// latent events merged into already ordinary demand.
		if !request.EventRequiresCurrent {
			visible = append(visible, request.PositionID)
		}
	}
	// Keep pg_notify in the result projection so it runs for every target,
	// including latent ones. Like the writes, these wakeups depend on commit.
	if _, err := tx.NewRaw(`SELECT pg_notify(?, ? || position_id::text)
		FROM unnest(ARRAY[?]::uuid[]) AS targets(position_id) ORDER BY position_id`,
		PublicationReconciliationWakeChannel, epoch.String()+":", bun.List(wakePositions)).Exec(ctx); err != nil {
		return nil, fmt.Errorf("notify publication reconciliation: %w", err)
	}
	return visible, nil
}
