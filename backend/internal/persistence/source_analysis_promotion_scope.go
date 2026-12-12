package persistence

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

var errSourcePromotionScopeChanged = errors.New("source fingerprint promotion scope changed")

// Discover the only cross-work write in SHA promotion: repointing the works
// that still select the same digest-less fingerprint. Rows selecting an
// already SHA-keyed fingerprint are read through the digest/result anchors.
func sourcePromotionScope(ctx context.Context, tx bun.Tx, workID uuid.UUID) ([]SourceAnalysisWork, error) {
	var works []SourceAnalysisWork
	err := tx.NewRaw(`SELECT work.id,work.source_root_id,work.location_id FROM source_analysis_work work
		WHERE work.id=? OR work.id IN (
			SELECT consumer.work_id FROM source_analysis_step selected
			JOIN media_fingerprint_result fingerprint ON fingerprint.id=selected.success_fingerprint_result_id
			JOIN source_analysis_step consumer ON consumer.success_fingerprint_result_id=fingerprint.id
			WHERE selected.work_id=? AND selected.step='fingerprint' AND fingerprint.source_sha256 IS NULL
		) ORDER BY work.id`, workID, workID).Scan(ctx, &works)
	return works, err
}

func lockSourcePromotionScope(ctx context.Context, tx bun.Tx, workID uuid.UUID) (map[uuid.UUID]struct{}, error) {
	scope, err := sourcePromotionScope(ctx, tx, workID)
	if err != nil {
		return nil, fmt.Errorf("discover source promotion scope: %w", err)
	}
	if len(scope) == 0 {
		return nil, ErrSourceAnalysisStale
	}
	roots, locations, works := make([]uuid.UUID, 0, len(scope)), make([]uuid.UUID, 0, len(scope)), make([]uuid.UUID, 0, len(scope))
	owned := make(map[uuid.UUID]struct{}, len(scope))
	for _, row := range scope {
		roots = append(roots, row.SourceRootID)
		locations = append(locations, row.LocationID)
		works = append(works, row.ID)
		owned[row.ID] = struct{}{}
	}
	for _, lock := range []struct {
		statement string
		ids       []uuid.UUID
	}{
		{`SELECT id FROM source_root WHERE id=ANY(?::uuid[]) ORDER BY id FOR SHARE`, roots},
		{`SELECT id FROM source_location WHERE id=ANY(?::uuid[]) ORDER BY id FOR UPDATE`, locations},
		{`SELECT id FROM source_analysis_work WHERE id=ANY(?::uuid[]) ORDER BY id FOR UPDATE`, works},
	} {
		if _, err := tx.NewRaw(lock.statement, uuidArray(lock.ids)).Exec(ctx); err != nil {
			return nil, fmt.Errorf("lock source promotion scope: %w", err)
		}
	}
	return owned, nil
}

func fenceSourcePromotionConsumers(ctx context.Context, tx bun.Tx, workID uuid.UUID, owned map[uuid.UUID]struct{}) error {
	// With the canonical variant already locked, acquire the old fingerprint's
	// FK anchor so a new selection cannot be published during the handoff.
	if _, err := tx.NewRaw(`SELECT result.id FROM media_fingerprint_result result
		JOIN source_analysis_step s ON s.success_fingerprint_result_id=result.id
		WHERE s.work_id=? AND s.step='fingerprint' AND result.source_sha256 IS NULL FOR UPDATE OF result`,
		workID).Exec(ctx); err != nil {
		return fmt.Errorf("lock digest-less promotion result: %w", err)
	}
	// A consumer may have changed before we locked it. Only retry if the new
	// scope grew; a removed consumer no longer needs to be touched.
	current, err := sourcePromotionScope(ctx, tx, workID)
	if err != nil {
		return fmt.Errorf("recheck source promotion scope: %w", err)
	}
	for _, row := range current {
		if _, ok := owned[row.ID]; !ok {
			return errSourcePromotionScopeChanged
		}
	}
	return nil
}
