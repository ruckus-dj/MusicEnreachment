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
	Artist *policy.ArtistCatalogEvidence  `json:"artist,omitempty"`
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
	return decodeMatchingFallbackStageFact(raw)
}

// Accepted stage facts are immutable within a run. Only prefetch their raw
// values: a later invalid fact must not mask an earlier missing input.
func readFallbackStageFacts(ctx context.Context, tx bun.Tx, runID uuid.UUID, last int) (map[int]string, error) {
	var rows []struct {
		StageIndex int
		Fact       string
	}
	if err := tx.NewRaw(`SELECT stage_index, fact::text AS fact FROM matching_fallback_stage_fact
		WHERE run_id=? AND stage_index<=?`, runID, last).Scan(ctx, &rows); err != nil {
		return nil, fmt.Errorf("read fallback stage facts: %w", err)
	}
	facts := make(map[int]string, len(rows))
	for _, row := range rows {
		facts[row.StageIndex] = row.Fact
	}
	return facts, nil
}

func decodeMatchingFallbackStageFact(raw string) (*MatchingFallbackStageFact, error) {
	var fact MatchingFallbackStageFact
	if err := json.Unmarshal([]byte(raw), &fact); err != nil {
		return nil, fmt.Errorf("decode fallback stage fact: %w", err)
	}
	if err := fact.validate(); err != nil {
		return nil, err
	}
	return &fact, nil
}

// validate checks the stored fact shape, including explicit empty result lists.
func (fact MatchingFallbackStageFact) validate() error {
	if fact.Stage.Kind == policy.ArtistCatalogStage {
		if fact.Artist == nil || fact.Artist.Key != "artist-search:0:1:"+fact.Stage.Query ||
			fact.Result.Kind != policy.ArtistCatalogStage || fact.Result.Version != MatchingFallbackUniverseVersion ||
			fact.Result.Hits == nil || len(fact.Result.Hits) != 0 || !ValidArtistCatalogEvidence(fact.Artist, fact.Result.ReleaseIDs) {
			return errors.New("invalid artist catalog discovery")
		}
		return nil
	}
	kind, _, known := policy.ProviderKindForFallbackStage(fact.Stage.Kind)
	if fact.Artist != nil || !known || kind != fact.Result.Kind || fact.Result.Version != MatchingFallbackUniverseVersion || fact.Result.ReleaseIDs == nil || fact.Result.Hits == nil {
		return errors.New("invalid saved fallback stage fact")
	}
	if kind == "provider_release_lookup" {
		ids, hits := fact.Result.ReleaseIDs, fact.Result.Hits
		if !validCanonicalID(fact.Stage.Query) || len(ids) != len(hits) || len(ids) > 1 {
			return errors.New("invalid saved fallback release lookup fact")
		}
		if len(ids) == 1 && (ids[0] != fact.Stage.Query || hits[0].ID != ids[0] ||
			hits[0].Score != nil || hits[0].ReleaseIDs == nil || len(hits[0].ReleaseIDs) != 0) {
			return errors.New("invalid saved fallback release lookup hit")
		}
	}
	return nil
}

// ValidArtistCatalogEvidence checks only the bounded artist contribution.
// The other stages can add any number of distinct releases.
func ValidArtistCatalogEvidence(a *policy.ArtistCatalogEvidence, ids []string) bool {
	if a == nil || !validSHA256(a.Digest) || !validMatchingReleaseIDs(ids) || len(ids) > MatchingReleaseShortlistLimit {
		return false
	}
	deps := a.Dependencies
	if deps != nil && !canonicalDependenciesValid(*deps) {
		return false
	}
	if d := a.Recovery; d != nil {
		if a.Reason != "artist_search_no_results" || deps == nil || d.Version != policy.RecoveryPlanVersion ||
			d.Truncated || !slices.Equal(d.Shortlist, ids) || len(d.Receipts) < 2 ||
			d.Receipts[0].Key != a.Key || d.Receipts[0].Digest != a.Digest {
			return false
		}
		for i, receipt := range d.Receipts {
			if !receipt.Valid(i == 0) {
				return false
			}
		}
		return true
	}
	if a.Reason == "artist_search_no_results" {
		return deps == nil && len(ids) == 0
	}
	if deps == nil || len(deps.Entities) == 0 || deps.Entities[0].Kind != "artist" || deps.Entities[0].Absent {
		return false
	}
	if a.Reason == "artist_not_fit" {
		return len(ids) == 0 && len(deps.Entities) == 1 && len(deps.Discographies) == 0
	}
	if len(deps.Discographies) != 1 || deps.Discographies[0].ArtistMBID != deps.Entities[0].MBID ||
		len(ids) != min(len(deps.Entities)-1, MatchingReleaseShortlistLimit) {
		return false
	}
	if len(ids) == 0 {
		return a.Reason == "catalog_no_results"
	}
	found := 0
	for _, ref := range deps.Entities[1:] {
		if ref.Kind != "release" {
			return false
		}
		if _, ok := slices.BinarySearch(ids, ref.MBID); ok {
			found++
		}
	}
	return a.Reason == "" && found == len(ids)
}

// Digest identifies the accepted logical result in the scored stage witness.
func (fact MatchingFallbackStageFact) Digest() (string, error) {
	return digestCurrentArtistValues("melo:matching:fallback:stage-fact:v1", fact)
}

// ConfirmedEmpty distinguishes an accepted empty stage from a missing result.
func (stage *CurrentFallbackStageInput) ConfirmedEmpty() bool {
	witness := stage.Witness
	if witness.StageIndex != stage.Index || !validSHA256(witness.StageFactSHA256) ||
		witness.RankedReleaseIDs == nil || len(witness.RankedReleaseIDs) != 0 || len(stage.Shortlist) != 0 {
		return false
	}

	// Apply rebuilds only the release IDs from the scored witness.
	fact := stage.Fact
	result := fact.Result
	if result.ReleaseIDs == nil || len(result.ReleaseIDs) != 0 {
		return false
	}
	if fact.Stage == (policy.TypedFallbackQueryStage{}) && result.Version == 0 && result.Kind == "" && result.Hits == nil {
		return true
	}
	if strings.TrimSpace(fact.Stage.Query) == "" || fact.Stage.Offset != 0 || fact.Stage.Limit != 10 || fact.validate() != nil {
		return false
	}
	// Recording searches can return hits without associated releases.
	for _, hit := range result.Hits {
		if result.Kind != "provider_recording_search" || len(hit.ReleaseIDs) != 0 {
			return false
		}
	}
	digest, err := fact.Digest()
	return err == nil && digest == witness.StageFactSHA256
}
