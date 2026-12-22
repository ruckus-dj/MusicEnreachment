package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
	"github.com/uptrace/bun"
)

// MatchingFallbackStageFact is the accepted retrieval result for one logical
// stage of a run. A missing fact is not an authoritative empty result. An
// accepted empty result has non-nil, empty universe lists. Neither transport identifiers
// nor release and recording card fields belong to the result.
type MatchingFallbackStageFact struct {
	Stage  policy.TypedFallbackQueryStage `json:"stage"`
	Result MatchingFallbackUniverse       `json:"result"`
}

func matchingFallbackStageFact(stage policy.TypedFallbackQueryStage, payload json.RawMessage) (MatchingFallbackStageFact, error) {
	kind, _, ok := policy.ProviderKindForFallbackStage(stage.Kind)
	if !ok || strings.TrimSpace(stage.Query) == "" || stage.Offset != 0 || stage.Limit != 10 {
		return MatchingFallbackStageFact{}, fmt.Errorf("fallback stage fact: invalid logical query")
	}
	if kind == "provider_release_lookup" {
		ids, err := MatchingFallbackReleaseLookupIDs(stage.Query, payload)
		if err != nil {
			return MatchingFallbackStageFact{}, err
		}
		result := MatchingFallbackUniverse{
			Version: MatchingFallbackUniverseVersion, Kind: kind, ReleaseIDs: ids,
			Hits: []MatchingFallbackUniverseHit{},
		}
		for _, id := range ids {
			result.Hits = append(result.Hits, MatchingFallbackUniverseHit{ID: id, ReleaseIDs: []string{}})
		}
		return MatchingFallbackStageFact{Stage: stage, Result: result}, nil
	}
	result, err := matchingFallbackUniverseFromPayload(kind, payload)
	if err != nil {
		return MatchingFallbackStageFact{}, err
	}
	for i := range result.Hits {
		associations := result.Hits[i].ReleaseIDs
		slices.Sort(associations)
		result.Hits[i].ReleaseIDs = slices.Compact(associations)
	}
	return MatchingFallbackStageFact{Stage: stage, Result: result}, nil
}

func insertMatchingFallbackStageFact(ctx context.Context, tx bun.Tx, runID uuid.UUID, stageIndex int, fact MatchingFallbackStageFact) error {
	raw, err := json.Marshal(fact)
	if err != nil {
		return fmt.Errorf("encode fallback stage fact: %w", err)
	}
	inserted, err := tx.NewRaw(`INSERT INTO matching_fallback_stage_fact (run_id,stage_index,fact)
		VALUES (?,?,?::jsonb) ON CONFLICT (run_id,stage_index) DO NOTHING`, runID, stageIndex, string(raw)).Exec(ctx)
	if err != nil {
		return fmt.Errorf("store fallback stage fact: %w", err)
	}
	count, err := inserted.RowsAffected()
	if err != nil {
		return fmt.Errorf("check fallback stage fact insertion: %w", err)
	}
	if count == 1 {
		return nil
	}
	var saved string
	if err := tx.NewRaw(`SELECT fact::text FROM matching_fallback_stage_fact WHERE run_id=? AND stage_index=?`,
		runID, stageIndex).Scan(ctx, &saved); err != nil {
		return fmt.Errorf("verify fallback stage fact: %w", err)
	}
	if !matchingJSONEqual(json.RawMessage(saved), raw) {
		return errors.New("conflicting fallback stage fact")
	}
	return nil
}

func matchingFallbackStageFactEqual(left, right MatchingFallbackStageFact) bool {
	leftJSON, leftErr := json.Marshal(left)
	rightJSON, rightErr := json.Marshal(right)
	return leftErr == nil && rightErr == nil && matchingJSONEqual(leftJSON, rightJSON)
}

// GetMatchingFallbackStageFact reads the accepted logical result without a
// provider request, response receipt, or child delivery status.
func (repository *ProviderCacheRepository) GetMatchingFallbackStageFact(ctx context.Context, runID uuid.UUID, stageIndex int) (*MatchingFallbackStageFact, error) {
	return readMatchingFallbackStageFact(ctx, repository.db, runID, stageIndex)
}

func readMatchingFallbackStageFact(ctx context.Context, db bun.IDB, runID uuid.UUID, stageIndex int) (*MatchingFallbackStageFact, error) {
	var raw string
	err := db.NewRaw(`SELECT fact::text FROM matching_fallback_stage_fact WHERE run_id=? AND stage_index=?`,
		runID, stageIndex).Scan(ctx, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read fallback stage fact: %w", err)
	}
	var fact MatchingFallbackStageFact
	if err := json.Unmarshal([]byte(raw), &fact); err != nil {
		return nil, fmt.Errorf("decode fallback stage fact: %w", err)
	}
	kind, _, known := policy.ProviderKindForFallbackStage(fact.Stage.Kind)
	if !known || kind != fact.Result.Kind || fact.Result.Version != MatchingFallbackUniverseVersion || fact.Result.ReleaseIDs == nil || fact.Result.Hits == nil {
		return nil, errors.New("invalid saved fallback stage fact")
	}
	if kind == "provider_release_lookup" {
		ids, hits := fact.Result.ReleaseIDs, fact.Result.Hits
		if !validCanonicalID(fact.Stage.Query) || len(ids) != len(hits) || len(ids) > 1 {
			return nil, errors.New("invalid saved fallback release lookup fact")
		}
		if len(ids) == 1 && (ids[0] != fact.Stage.Query || hits[0].ID != ids[0] ||
			hits[0].Score != nil || hits[0].ReleaseIDs == nil || len(hits[0].ReleaseIDs) != 0) {
			return nil, errors.New("invalid saved fallback release lookup hit")
		}
	}
	return &fact, nil
}
