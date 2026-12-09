package persistence

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// freezeScansBeforeMatchingRetirement runs under the source mutation gate,
// which also protects matching admissions, followups and scan attribution.
// Follow only the generation ranges reachable from retained, unfrozen scans:
// admissions are indexed by (group_id, generation) and followups by parent run.
// This avoids walking the historical matching graph looking for reverse links.
func freezeScansBeforeMatchingRetirement(ctx context.Context, tx bun.Tx, runID uuid.UUID) (bool, error) {
	if _, err := tx.NewRaw("SET LOCAL jit = off").Exec(ctx); err != nil {
		return false, fmt.Errorf("disable jit for scan retirement references: %w", err)
	}
	var scans []struct {
		ScanOperationID uuid.UUID
		ScanAttempt     int
	}
	// Match the attribution in readScanPipelineSuccessors: a request covers
	// admissions up to and including its first acknowledgement, and can reach
	// other requests through followups from any admission in that range.
	// Keep the recursive lateral lookups local to that range and parent, rather
	// than allowing the planner to flatten them into joins on the history tables.
	if err := tx.NewRaw(`WITH RECURSIVE requests(scan_operation_id, scan_attempt, group_id, generation) AS (
		SELECT scan.scan_operation_id,scan.scan_attempt,link.group_id,link.generation
		FROM scan_pipeline_run scan
		JOIN scan_pipeline_match_request link USING(scan_operation_id,scan_attempt)
		WHERE scan.result IS NULL AND NOT link.manual
		UNION
		SELECT request.scan_operation_id,request.scan_attempt,followup.group_id,followup.generation
		FROM requests request
		`+scanPipelineRequestAckJoin+`
		CROSS JOIN LATERAL (
			SELECT a.run_id FROM scan_pipeline_match_admission a
			WHERE a.group_id=request.group_id
			  AND a.generation BETWEEN request.generation AND COALESCE(ack.generation,9223372036854775807)
			OFFSET 0
		) admitted
		CROSS JOIN LATERAL (
			SELECT f.group_id,f.generation FROM scan_pipeline_match_followup f
			WHERE f.parent_run_id=admitted.run_id
			OFFSET 0
		) followup
	), affected AS (
		SELECT DISTINCT request.scan_operation_id,request.scan_attempt
		FROM requests request
		`+scanPipelineRequestAckJoin+`
		CROSS JOIN LATERAL (
			SELECT 1 FROM scan_pipeline_match_admission a
			WHERE a.group_id=request.group_id AND a.run_id=?
			  AND a.generation BETWEEN request.generation AND COALESCE(ack.generation,9223372036854775807)
			LIMIT 1
		) attributed
	)
	SELECT scan.scan_operation_id,scan.scan_attempt
	FROM scan_pipeline_run scan JOIN affected USING(scan_operation_id,scan_attempt)
	WHERE scan.result IS NULL
	ORDER BY scan.scan_operation_id,scan.scan_attempt FOR UPDATE OF scan`, runID).Scan(ctx, &scans); err != nil {
		return false, fmt.Errorf("find scan references: %w", err)
	}
	for _, scan := range scans {
		status, err := readScanPipelineStatusTx(ctx, tx, scan.ScanOperationID, scan.ScanAttempt, true)
		if err != nil {
			return false, fmt.Errorf("settle scan %s attempt %d: %w", scan.ScanOperationID, scan.ScanAttempt, err)
		}
		if status.FinishedAt == nil {
			// Ordinary cleanup can retry once the scan settles or is pruned.
			return false, nil
		}
	}
	return true, nil
}
