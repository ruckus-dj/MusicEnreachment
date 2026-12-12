package persistence

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

// ResumePublicationSourceCleanupAfterAnalysis rechecks only retained requests
// associated with the work of the specified terminal River analysis delivery.
// The terminal listener should run analysis recovery before invoking this method.
func (repository *SetupManagerRepository) ResumePublicationSourceCleanupAfterAnalysis(ctx context.Context, jobID int64, client RiverInserter) error {
	if jobID <= 0 || client == nil {
		return fmt.Errorf("resume publication source cleanup: terminal job and River client are required")
	}
	var origins []uuid.UUID
	err := repository.db.NewRaw(`SELECT DISTINCT r.originating_operation_id
		FROM river_job j
		JOIN operation o ON o.kind='analyze_source'
			AND (o.river_job_id=j.id OR j.args->>'operation_id'=o.id::text)
		JOIN source_work_variant_identity swi ON
			(o.input_snapshot->'work_ids') @> jsonb_build_array(swi.work_id::text)
			OR EXISTS (SELECT 1 FROM source_analysis_step s WHERE s.work_id=swi.work_id
				AND (s.last_operation_id=o.id OR s.execution_operation_id=o.id))
		JOIN track_source ts ON ts.media_variant_id=swi.media_variant_id
		JOIN release_track rt ON rt.track_id=ts.track_id
		JOIN publication_source_cleanup_request r ON r.position_id=rt.id
		WHERE j.id=? AND j.kind='analyze_source_v1'
			AND j.state IN ('completed','cancelled','discarded')
			AND r.waiting_for_analysis
		ORDER BY r.originating_operation_id`, jobID).Scan(ctx, &origins)
	if err != nil {
		return fmt.Errorf("find analysis-blocked source cleanup requests: %w", err)
	}
	return repository.consumeAnalysisBlockedSourceCleanupRequests(ctx, origins, client)
}

// CatchUpPublicationSourceCleanupAfterAnalysis processes at most 256 ready
// retained requests. The caller should repeat while more is true, on startup,
// reconnect, or when a delivery disappears. Still-live analysis requests are
// excluded, not retried.
func (repository *SetupManagerRepository) CatchUpPublicationSourceCleanupAfterAnalysis(ctx context.Context, client RiverInserter) (more bool, err error) {
	if client == nil {
		return false, fmt.Errorf("catch up publication source cleanup: River client is required")
	}
	var origins []uuid.UUID
	err = repository.db.NewRaw(`SELECT r.originating_operation_id
		FROM publication_source_cleanup_request r
		WHERE r.waiting_for_analysis AND NOT EXISTS (
			SELECT 1 FROM release_track rt
			JOIN track_source ts ON ts.track_id=rt.track_id
			JOIN source_work_variant_identity swi ON swi.media_variant_id=ts.media_variant_id
			WHERE rt.id=r.position_id AND (
				EXISTS (SELECT 1 FROM operation_source_work_hold h WHERE h.work_id=swi.work_id)
				OR EXISTS (SELECT 1 FROM source_analysis_step s WHERE s.work_id=swi.work_id AND s.execution_operation_id IS NOT NULL)
				OR EXISTS (SELECT 1 FROM operation o JOIN river_job j
					ON j.id=o.river_job_id OR j.args->>'operation_id'=o.id::text
					WHERE o.kind='analyze_source' AND j.kind='analyze_source_v1'
					AND j.state IN ('available','pending','retryable','scheduled','running')
					AND (EXISTS (SELECT 1 FROM source_analysis_step s WHERE s.work_id=swi.work_id
						AND (s.last_operation_id=o.id OR s.execution_operation_id=o.id))
						OR (o.input_snapshot->'work_ids') @> jsonb_build_array(swi.work_id::text)))
			)
		) ORDER BY r.originating_operation_id LIMIT 257`).Scan(ctx, &origins)
	if err != nil {
		return false, fmt.Errorf("find quiescent analysis-blocked source cleanup requests: %w", err)
	}
	if len(origins) > 256 {
		more, origins = true, origins[:256]
	}
	if err := repository.consumeAnalysisBlockedSourceCleanupRequests(ctx, origins, client); err != nil {
		return false, err
	}
	return more, nil
}

func (repository *SetupManagerRepository) consumeAnalysisBlockedSourceCleanupRequests(ctx context.Context, origins []uuid.UUID, client RiverInserter) error {
	for _, origin := range origins {
		if _, err := repository.ConsumePublicationSourceCleanupRequest(ctx, origin, client); err != nil {
			return fmt.Errorf("resume publication source cleanup request %s: %w", origin, err)
		}
	}
	return nil
}
