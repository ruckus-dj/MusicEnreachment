package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
)

// RecoverTerminalPublicationSourceCleanupRequest consumes the still-current
// request of an exact terminal delivery. A duplicate active delivery wins.
func (repository *SetupManagerRepository) RecoverTerminalPublicationSourceCleanupRequest(ctx context.Context, jobID int64, client RiverInserter) error {
	if jobID <= 0 || client == nil {
		return errors.New("recover terminal source cleanup request: job and River client are required")
	}
	var origin uuid.UUID
	err := repository.db.NewRaw(`SELECT r.originating_operation_id
		FROM river_job j JOIN publication_source_cleanup_request r
		ON j.args=jsonb_build_object('origin_id', r.originating_operation_id::text)
		WHERE j.id=? AND j.kind=? AND j.queue=?
		AND j.state IN ('completed','cancelled','discarded')
		AND NOT r.waiting_for_analysis
		AND NOT EXISTS (SELECT 1 FROM publication_source_cleanup_hold_wait w WHERE w.origin_id=r.originating_operation_id)`, jobID, (PublicationSourceCleanupRequestArgs{}).Kind(), (PublicationSourceCleanupRequestArgs{}).InsertOpts().Queue).Scan(ctx, &origin)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("find terminal source cleanup request: %w", err)
	}
	if _, err := repository.consumePublicationSourceCleanupRequest(ctx, origin, client, true, jobID, false); err != nil {
		return fmt.Errorf("recover terminal source cleanup request %s: %w", origin, err)
	}
	return nil
}

// RecoverTerminalPublicationSourceCleanupRequests catches up once after LISTEN
// is established. An immutable upper bound and cursor bound the pass even when
// requests remain blocked or new requests arrive concurrently.
func (repository *SetupManagerRepository) RecoverTerminalPublicationSourceCleanupRequests(ctx context.Context, client RiverInserter) error {
	if client == nil {
		return errors.New("recover terminal source cleanup requests: River client is required")
	}
	var upper uuid.UUID
	err := repository.db.NewRaw(`SELECT originating_operation_id FROM publication_source_cleanup_request
		ORDER BY originating_operation_id DESC LIMIT 1`).Scan(ctx, &upper)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("bound source cleanup request catchup: %w", err)
	}
	cursor := uuid.Nil
	const batchSize = 128
	for {
		var origins []uuid.UUID
		err := repository.db.NewRaw(`SELECT r.originating_operation_id
			FROM publication_source_cleanup_request r
			JOIN publication_namespace_state n ON n.singleton AND n.output_epoch=r.output_epoch
			JOIN track_publication p ON p.position_id=r.position_id AND p.epoch=r.output_epoch
				AND p.generation=r.publication_generation
			WHERE NOT r.waiting_for_analysis AND r.originating_operation_id>? AND r.originating_operation_id<=?
			AND NOT EXISTS (SELECT 1 FROM publication_source_cleanup_hold_wait w WHERE w.origin_id=r.originating_operation_id)
			AND NOT EXISTS (SELECT 1 FROM river_job j WHERE j.kind=? AND j.queue=?
				AND j.args=jsonb_build_object('origin_id', r.originating_operation_id::text)
				AND j.state NOT IN ('completed','cancelled','discarded'))
			ORDER BY r.originating_operation_id LIMIT ?`, cursor, upper,
			(PublicationSourceCleanupRequestArgs{}).Kind(), (PublicationSourceCleanupRequestArgs{}).InsertOpts().Queue, batchSize).Scan(ctx, &origins)
		if err != nil {
			return fmt.Errorf("list source cleanup requests for catchup: %w", err)
		}
		for _, origin := range origins {
			if _, err := repository.consumePublicationSourceCleanupRequest(ctx, origin, client, true, 0, false); err != nil {
				return fmt.Errorf("catch up source cleanup request %s: %w", origin, err)
			}
		}
		if len(origins) < batchSize {
			return nil
		}
		cursor = origins[len(origins)-1]
	}
}
