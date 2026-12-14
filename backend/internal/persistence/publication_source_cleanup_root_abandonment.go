package persistence

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type sourceCleanupRootAbandonmentEvidence struct {
	Items          []json.RawMessage `json:"items"`
	Owners         []json.RawMessage `json:"owners"`
	RetryGrant     json.RawMessage   `json:"retry_grant"`
	RetryOperation *struct {
		ID uuid.UUID `json:"id"`
	} `json:"retry_operation"`
	RetryClaim       json.RawMessage   `json:"retry_claim"`
	RetryItems       []json.RawMessage `json:"retry_items"`
	RetryResolutions []json.RawMessage `json:"retry_resolutions"`
	RecoveryState    json.RawMessage   `json:"recovery_state"`
	RecoveryItems    []json.RawMessage `json:"recovery_items"`
	OriginalClaim    json.RawMessage   `json:"original_claim"`
	RiverJobs        []struct {
		ID    int64  `json:"id"`
		State string `json:"state"`
	} `json:"river_jobs"`
}

// abandonFailedSourceCleanupForRoot retires cleanup-recovery graphs that own
// any source in rootID. Capture and validate the complete graph before
// any evidence is removed; a graph may own sources in other roots as well.
func abandonFailedSourceCleanupForRoot(ctx context.Context, tx bun.Tx, rootID uuid.UUID, confirmedPath string, confirmedLocations int64) error {
	var operations []uuid.UUID
	if err := tx.NewRaw(`SELECT DISTINCT operation_id FROM source_cleanup_owner
		WHERE source_root_id=? ORDER BY operation_id`, rootID).Scan(ctx, &operations); err != nil {
		return fmt.Errorf("list root cleanup owners: %w", err)
	}
	if len(operations) == 0 {
		return nil
	}

	for _, operationID := range operations {
		if err := captureSourceCleanupAbandonment(ctx, tx, rootID, operationID, confirmedPath, confirmedLocations); err != nil {
			return fmt.Errorf("capture cleanup abandonment for operation %s: %w", operationID, err)
		}
	}

	for _, operationID := range operations {
		var rawEvidence []byte
		if err := tx.NewRaw(`SELECT evidence FROM source_cleanup_root_abandonment
			WHERE original_operation_id=? AND root_id=? AND transaction_id=pg_current_xact_id()`, operationID, rootID).Scan(ctx, &rawEvidence); err != nil {
			return fmt.Errorf("read canonical cleanup abandonment evidence for operation %s: %w", operationID, err)
		}
		var evidence sourceCleanupRootAbandonmentEvidence
		if err := json.Unmarshal(rawEvidence, &evidence); err != nil {
			return fmt.Errorf("decode canonical cleanup abandonment evidence for operation %s: %w", operationID, err)
		}
		if len(evidence.Items) == 0 || len(evidence.Owners) != len(evidence.Items) || len(evidence.OriginalClaim) == 0 {
			return fmt.Errorf("cleanup abandonment evidence for operation %s is incomplete", operationID)
		}

		var retryOperationIDs []uuid.UUID
		var recoveryClaims int64
		if evidence.RetryOperation != nil {
			if evidence.RetryOperation.ID == uuid.Nil || len(evidence.RetryGrant) == 0 || string(evidence.RetryGrant) == "null" {
				return fmt.Errorf("cleanup abandonment retry evidence for operation %s is incomplete", operationID)
			}
			retryOperationIDs = append(retryOperationIDs, evidence.RetryOperation.ID)
			if len(evidence.RetryClaim) != 0 && string(evidence.RetryClaim) != "null" {
				recoveryClaims = 1
			}
		}

		for _, job := range evidence.RiverJobs {
			// River does not take the root gates. Guard each captured state
			// and identity with a write, including jobs already terminal.
			result, err := tx.NewRaw(`UPDATE river_job j SET
                state=CASE WHEN j.state IN ('available','pending','retryable','scheduled') THEN 'cancelled'::river_job_state ELSE j.state END,
                finalized_at=CASE WHEN j.state IN ('available','pending','retryable','scheduled') THEN now() ELSE j.finalized_at END
                FROM source_cleanup_root_abandonment receipt,
                     LATERAL jsonb_array_elements(receipt.evidence->'river_jobs') captured(value)
                WHERE receipt.original_operation_id=? AND receipt.root_id=? AND receipt.transaction_id=pg_current_xact_id()
                  AND j.id=? AND j.id=(value->>'id')::bigint AND j.kind=value->>'kind' AND j.args=value->'args'
                  AND j.state::text=value->>'state' AND j.state<>'running'`, operationID, rootID, job.ID).Exec(ctx)
			if err != nil {
				return fmt.Errorf("fence captured cleanup delivery: %w", err)
			}
			if err := requireRowsAffected(result, 1, "fence captured cleanup delivery"); err != nil {
				return err
			}
		}

		deletions := []struct {
			query    string
			label    string
			args     []any
			expected int64
		}{
			{`DELETE FROM source_cleanup_explicit_retry_resolution resolution
				USING source_cleanup_root_abandonment receipt, source_cleanup_explicit_retry grant_row
				WHERE receipt.original_operation_id=? AND receipt.root_id=?
				  AND receipt.transaction_id=pg_current_xact_id()
				  AND grant_row.original_operation_id=receipt.original_operation_id AND grant_row.id=resolution.retry_id
				  AND to_jsonb(grant_row)=receipt.evidence->'retry_grant'
				  AND to_jsonb(resolution) IN (SELECT value FROM jsonb_array_elements(receipt.evidence->'retry_resolutions'))`,
				"delete captured retry resolutions", []any{operationID, rootID}, int64(len(evidence.RetryResolutions))},
			{`DELETE FROM source_cleanup_explicit_retry_item i WHERE original_operation_id=? AND to_jsonb(i) IN
				(SELECT value FROM jsonb_array_elements(?::jsonb->'retry_items'))`, "delete retry item bindings", []any{operationID, string(rawEvidence)}, int64(len(evidence.RetryItems))},
			{`DELETE FROM source_cleanup_explicit_retry g WHERE original_operation_id=? AND to_jsonb(g)=?::jsonb->'retry_grant'`,
				"delete retry grant", []any{operationID, string(rawEvidence)}, boolCount(evidence.RetryOperation != nil)},
			{`DELETE FROM source_cleanup_owner o WHERE operation_id=? AND to_jsonb(o) IN
				(SELECT value FROM jsonb_array_elements(?::jsonb->'owners'))`, "delete cleanup owners", []any{operationID, string(rawEvidence)}, int64(len(evidence.Owners))},
			{`DELETE FROM source_cleanup_recovery_item i WHERE original_operation_id=? AND to_jsonb(i) IN
				(SELECT value FROM jsonb_array_elements(?::jsonb->'recovery_items'))`, "delete recovery frontier items", []any{operationID, string(rawEvidence)}, int64(len(evidence.RecoveryItems))},
			{`DELETE FROM source_cleanup_recovery_state s WHERE original_operation_id=? AND to_jsonb(s)=?::jsonb->'recovery_state'`,
				"delete recovery frontier state", []any{operationID, string(rawEvidence)}, boolCount(len(evidence.RecoveryState) != 0 && string(evidence.RecoveryState) != "null")},
			{`DELETE FROM source_cleanup_item i WHERE operation_id=? AND to_jsonb(i) IN
				(SELECT value FROM jsonb_array_elements(?::jsonb->'items'))`, "delete cleanup items", []any{operationID, string(rawEvidence)}, int64(len(evidence.Items))},
			{`DELETE FROM publication_execution_claim c WHERE operation_id=? AND to_jsonb(c)=?::jsonb->'original_claim'`,
				"delete original recovery claim", []any{operationID, string(rawEvidence)}, 1},
		}
		if evidence.RetryOperation != nil {
			deletions = append(deletions, struct {
				query    string
				label    string
				args     []any
				expected int64
			}{`DELETE FROM publication_execution_claim c WHERE operation_id=? AND to_jsonb(c)=?::jsonb->'retry_claim'`,
				"delete retry recovery claim", []any{evidence.RetryOperation.ID, string(rawEvidence)}, recoveryClaims})
		}
		for _, deletion := range deletions {
			result, err := tx.NewRaw(deletion.query, deletion.args...).Exec(ctx)
			if err != nil {
				return fmt.Errorf("%s for cleanup operation %s: %w", deletion.label, operationID, err)
			}
			if err := requireRowsAffected(result, deletion.expected, deletion.label); err != nil {
				return err
			}
		}

		result, err := tx.NewRaw(operationWriteSQL(`DELETE FROM operation o WHERE id=? AND to_jsonb(o)=?::jsonb->'original_operation'`), operationID, string(rawEvidence)).Exec(ctx)
		if err != nil {
			return fmt.Errorf("delete failed cleanup operation %s: %w", operationID, err)
		}
		if err := requireRowsAffected(result, 1, "delete failed cleanup operation"); err != nil {
			return err
		}
		for _, retryID := range retryOperationIDs {
			result, err := tx.NewRaw(operationWriteSQL(`DELETE FROM operation o WHERE id=? AND to_jsonb(o)=?::jsonb->'retry_operation'`), retryID, string(rawEvidence)).Exec(ctx)
			if err != nil {
				return fmt.Errorf("delete failed cleanup retry operation %s: %w", retryID, err)
			}
			if err := requireRowsAffected(result, 1, "delete failed cleanup retry operation"); err != nil {
				return err
			}
		}
	}
	return nil
}

func boolCount(value bool) int64 {
	if value {
		return 1
	}
	return 0
}
