package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
)

// GetMatchingAcquisitionAdmissionMode reads the immutable initial phase, rather
// than a later cursor which may no longer carry the admission marker.
func (repository *SetupManagerRepository) GetMatchingAcquisitionAdmissionMode(ctx context.Context, runID uuid.UUID) (string, bool, error) {
	var mode string
	var hasRequests bool
	err := repository.db.NewRaw(`SELECT COALESCE(output->>'canonical_mode', ''),
		EXISTS (SELECT 1 FROM matching_provider_dependency WHERE parent_run_id=?)
		FROM matching_acquisition_phase WHERE run_id=? AND revision=0`, runID, runID).Scan(ctx, &mode, &hasRequests)
	if errors.Is(err, sql.ErrNoRows) {
		return "", true, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read matching acquisition admission mode: %w", err)
	}
	return mode, hasRequests, nil
}
