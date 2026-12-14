package persistence

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/google/uuid"
)

const PublicationCleanupHoldWakeChannel = "publication_cleanup_hold_wake"

// RETURNING emits one transactional wake for each hold actually removed.
const holdReleaseWakeSQL = ` RETURNING pg_notify('` + PublicationCleanupHoldWakeChannel + `',
	source_location_id::text || ':' || work_id::text)`

const releasePublicationHoldSQL = `DELETE FROM publication_source_hold WHERE operation_id=?` + holdReleaseWakeSQL

// WakePublicationCleanupHold rechecks only waits associated with a committed
// hold mutation, or the exact origin of a newly registered wait.
func (repository *SetupManagerRepository) WakePublicationCleanupHold(ctx context.Context, origin, location, work uuid.UUID, client RiverInserter) error {
	var origins []uuid.UUID
	err := repository.db.NewRaw(`SELECT DISTINCT origin_id FROM publication_source_cleanup_hold_wait
		WHERE (?::uuid IS NOT NULL AND origin_id=?)
		   OR (?::uuid IS NOT NULL AND source_location_id=?)
		   OR (?::uuid IS NOT NULL AND work_id=?)`, nullableCleanupID(origin), nullableCleanupID(origin),
		nullableCleanupID(location), nullableCleanupID(location), nullableCleanupID(work), nullableCleanupID(work)).Scan(ctx, &origins)
	if err != nil {
		return fmt.Errorf("find publication cleanup hold waits: %w", err)
	}
	for _, id := range origins {
		if err := repository.releasePublicationCleanupHoldWait(ctx, id, client); err != nil {
			return err
		}
	}
	return nil
}

func nullableCleanupID(id uuid.UUID) any {
	if id == uuid.Nil {
		return nil
	}
	return id
}

// CatchUpPublicationCleanupHoldWaits runs after LISTEN, including reconnects.
// The bounded cursor pass excludes waits that remain protected.
func (repository *SetupManagerRepository) CatchUpPublicationCleanupHoldWaits(ctx context.Context, client RiverInserter) error {
	var upper uuid.UUID
	err := repository.db.NewRaw(`SELECT origin_id FROM publication_source_cleanup_hold_wait ORDER BY origin_id DESC LIMIT 1`).Scan(ctx, &upper)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return fmt.Errorf("bound publication cleanup hold catchup: %w", err)
	}
	cursor := uuid.Nil
	for {
		var origins []uuid.UUID
		err := repository.db.NewRaw(`SELECT DISTINCT w.origin_id FROM publication_source_cleanup_hold_wait w
			WHERE w.origin_id>? AND w.origin_id<=?
			AND NOT EXISTS (SELECT 1 FROM publication_source_cleanup_hold_wait other
				JOIN publication_source_hold h ON h.source_location_id=other.source_location_id OR h.work_id=other.work_id
				WHERE other.origin_id=w.origin_id)
			ORDER BY w.origin_id LIMIT 128`, cursor, upper).Scan(ctx, &origins)
		if err != nil {
			return fmt.Errorf("find released publication cleanup holds: %w", err)
		}
		for _, id := range origins {
			if err := repository.releasePublicationCleanupHoldWait(ctx, id, client); err != nil {
				return err
			}
		}
		if len(origins) < 128 {
			return nil
		}
		cursor = origins[len(origins)-1]
	}
}

func (repository *SetupManagerRepository) releasePublicationCleanupHoldWait(ctx context.Context, origin uuid.UUID, client RiverInserter) error {
	_, err := repository.consumePublicationSourceCleanupRequest(ctx, origin, client, false, 0, true)
	return err
}
