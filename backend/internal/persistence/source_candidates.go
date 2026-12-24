package persistence

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/uptrace/bun"
)

// The caller holds the current scan delivery lock.
func storeSourceScanCandidates(ctx context.Context, tx bun.Tx, operationID uuid.UUID, candidates []SourceScanCandidateInput) error {
	if len(candidates) == 0 {
		return nil
	}
	batch := make([]SourceScanCandidateInput, len(candidates))
	for i, candidate := range candidates {
		candidate.Mtime = fileversion.NormalizeMTime(candidate.Mtime)
		if candidate.SizeBytes < 0 || candidate.Mtime.IsZero() {
			return fmt.Errorf("prepare scan candidate %q: file version is unavailable", candidate.RelativePath)
		}
		batch[i] = candidate
	}
	payload, err := json.Marshal(batch)
	if err != nil {
		return fmt.Errorf("marshal scan candidate batch: %w", err)
	}
	if _, err := tx.NewRaw(`INSERT INTO source_scan_candidate (id, operation_id, relative_path, size_bytes, mtime)
		SELECT gen_random_uuid(), ?::uuid, relative_path, size_bytes, mtime
		FROM jsonb_to_recordset(?::jsonb) AS batch(relative_path text, size_bytes bigint, mtime timestamptz)`,
		operationID, json.RawMessage(payload)).Exec(ctx); err != nil {
		return fmt.Errorf("store scan candidates: %w", err)
	}
	return nil
}

func loadSourceScanCandidates(ctx context.Context, tx bun.Tx, operationID uuid.UUID) ([]SourceScanCandidateInput, error) {
	var candidates []SourceScanCandidateInput
	if err := tx.NewRaw(`SELECT relative_path, size_bytes, mtime
		FROM source_scan_candidate WHERE operation_id=? ORDER BY relative_path, id`, operationID).Scan(ctx, &candidates); err != nil {
		return nil, fmt.Errorf("load scan candidates: %w", err)
	}
	return candidates, nil
}
