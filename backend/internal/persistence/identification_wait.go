package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
)

// Only delivery identities belong to the waiting owner. Accepted responses
// stay in the shared fingerprint cache, independently of operation history.
type IdentificationWait struct {
	ID         uuid.UUID
	Generation int64
	Due        time.Time
}

type identificationAttempts struct {
	Generation int64
	Due        time.Time
	Operations map[string]uuid.UUID
}

func (g *IdentificationGroup) Resume(ctx context.Context, wait IdentificationWait, keys map[domain.MediaVariantID]string, source uuid.UUID) ([]domain.IdentificationResult, error) {
	// A concurrent admission may already own the generation and need the
	// fingerprint locks held here. Let the next wake reread it instead.
	var raw string
	var err error
	if wait.Due.IsZero() {
		err = g.tx.NewRaw(`SELECT COALESCE(identification_pending::text,'') FROM incoming_matching_generation
			WHERE group_id=? AND requested_generation=? AND reconciled_generation<requested_generation FOR UPDATE SKIP LOCKED`,
			wait.ID, wait.Generation).Scan(ctx, &raw)
	} else {
		err = g.tx.NewRaw(`SELECT COALESCE(identification_pending::text,'') FROM matching_local_recheck
			WHERE id=? AND next_recheck_at=? AND state='waiting' FOR UPDATE SKIP LOCKED`, wait.ID, wait.Due).Scan(ctx, &raw)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrSourceAnalysisStale
	}
	if err != nil || len(raw) == 0 {
		return nil, err
	}
	var saved identificationAttempts
	if err := json.Unmarshal([]byte(raw), &saved); err != nil {
		return nil, err
	}
	if saved.Generation != wait.Generation || !saved.Due.Equal(wait.Due) {
		return nil, nil
	}
	var previous []domain.IdentificationResult
	for variant, key := range keys {
		if op := saved.Operations[key]; op != uuid.Nil {
			previous = append(previous, domain.IdentificationResult{
				VariantID: variant, Code: acoustIDProviderCode, ProviderSourceID: source,
				State: domain.IdentificationPending, OperationID: op, CacheKey: key,
			})
		}
	}
	return previous, nil
}

func (g *IdentificationGroup) SaveWait(ctx context.Context, wait IdentificationWait, previous, results []domain.IdentificationResult) error {
	operations := func(items []domain.IdentificationResult) map[string]uuid.UUID {
		ids := make(map[string]uuid.UUID)
		for _, item := range items {
			if item.Code == acoustIDProviderCode && item.OperationID != uuid.Nil {
				ids[item.CacheKey] = item.OperationID
			}
		}
		return ids
	}
	ids := operations(results)
	if maps.Equal(ids, operations(previous)) {
		return nil
	}
	raw, err := json.Marshal(identificationAttempts{wait.Generation, wait.Due, ids})
	if err != nil {
		return err
	}
	var result sql.Result
	if wait.Due.IsZero() {
		result, err = g.tx.ExecContext(ctx, `UPDATE incoming_matching_generation SET identification_pending=?::jsonb
			WHERE group_id=? AND requested_generation=? AND reconciled_generation<requested_generation`,
			string(raw), wait.ID, wait.Generation)
	} else {
		result, err = g.tx.ExecContext(ctx, `UPDATE matching_local_recheck SET identification_pending=?::jsonb
			WHERE id=? AND next_recheck_at=? AND state='waiting'`, string(raw), wait.ID, wait.Due)
	}
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrSourceAnalysisStale
	}
	return nil
}
