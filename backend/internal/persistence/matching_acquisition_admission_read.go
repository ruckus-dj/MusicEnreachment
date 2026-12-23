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
func (repository *SetupManagerRepository) GetMatchingAcquisitionAdmissionMode(ctx context.Context, runID uuid.UUID) (string, error) {
	var mode string
	err := repository.db.NewRaw(`SELECT COALESCE(output->>'canonical_mode', '')
		FROM matching_acquisition_phase WHERE run_id=? AND revision=0`, runID).Scan(ctx, &mode)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read matching acquisition admission mode: %w", err)
	}
	return mode, nil
}
