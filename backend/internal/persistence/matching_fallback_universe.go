package persistence

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"

	"github.com/google/uuid"
)

// MatchingFallbackUniverseVersion distinguishes universe hydration from legacy
// receipts whose lookup set was selected by search-header ranking.
const MatchingFallbackUniverseVersion = 1

// MatchingCanonicalFallbackMode is the canonical_mode value in a fallback
// hydration (or empty-universe applicability) phase output. For this mode,
// phase input search_manifest is a MatchingFallbackUniverse object and
// release_ids is its complete, sorted release union. Output lookups and
// registered children must match that union exactly. Without canonical_mode,
// the legacy accepted_shortlist and full-payload manifest contract applies.
const MatchingCanonicalFallbackMode = "canonical_fallback_v1"

// MatchingFallbackCanonicalStageOutput is the persisted fallback search
// handoff output; Lookups are in the same canonical order as input release_ids.
type MatchingFallbackCanonicalStageOutput struct {
	CanonicalMode           string                            `json:"canonical_mode"`
	StageIndex              int                               `json:"stage_index"`
	SearchRequestID         uuid.UUID                         `json:"search_request_id"`
	OriginHydrationRevision int64                             `json:"origin_hydration_revision"`
	Lookups                 []MatchingFallbackCanonicalLookup `json:"lookups"`
}

type MatchingFallbackCanonicalLookup struct {
	ReleaseID string    `json:"release_id"`
	RequestID uuid.UUID `json:"request_id"`
	CacheKey  string    `json:"cache_key"`
}

type MatchingFallbackUniverseHit struct {
	ID         string   `json:"id"`
	Score      *float64 `json:"score"`
	ReleaseIDs []string `json:"release_ids"`
}

type MatchingFallbackUniverse struct {
	Version    int                           `json:"version"`
	Kind       string                        `json:"kind"`
	ReleaseIDs []string                      `json:"release_ids"`
	Hits       []MatchingFallbackUniverseHit `json:"hits"`
}

// MatchingFallbackUniverseFromReceipt constructs a header-free stage manifest.
// The receipt remains the historical proof; this manifest is not a canonical
// release snapshot and cannot authorize a ranked shortlist.
func MatchingFallbackUniverseFromReceipt(kind string, receipt MatchingFallbackSearchReceipt) (MatchingFallbackUniverse, error) {
	var result MatchingFallbackUniverse
	if receipt.PayloadDigestVersion != 2 || receipt.RequestID == uuid.Nil {
		return result, fmt.Errorf("fallback universe: unsupported receipt")
	}
	payload, err := canonicalMatchingJSON(receipt.Payload)
	if err != nil {
		return result, fmt.Errorf("fallback universe: invalid receipt payload")
	}
	digest := sha256.Sum256(payload)
	if hex.EncodeToString(digest[:]) != receipt.PayloadSHA256 {
		return result, fmt.Errorf("fallback universe: receipt digest mismatch")
	}
	ids, err := fallbackReceiptReleaseIDs(kind, payload)
	if err != nil {
		return result, fmt.Errorf("fallback universe: invalid search: %w", err)
	}
	var envelope struct {
		Releases []struct {
			ID    string   `json:"id"`
			Score *float64 `json:"score"`
		} `json:"releases"`
		Recordings []struct {
			ID       string   `json:"id"`
			Score    *float64 `json:"score"`
			Releases []struct {
				ID string `json:"id"`
			} `json:"releases"`
		} `json:"recordings"`
	}
	if err := json.Unmarshal(payload, &envelope); err != nil {
		return result, fmt.Errorf("fallback universe: invalid score: %w", err)
	}
	result = MatchingFallbackUniverse{
		Version: MatchingFallbackUniverseVersion, Kind: kind, ReleaseIDs: ids,
		Hits: []MatchingFallbackUniverseHit{},
	}
	add := func(rawID string, score *float64, releases []string) error {
		id, err := uuid.Parse(rawID)
		if err != nil || id == uuid.Nil {
			return fmt.Errorf("fallback universe: invalid hit identity")
		}
		if score != nil && (math.IsNaN(*score) || math.IsInf(*score, 0) || *score < 0 || *score > 100) {
			return fmt.Errorf("fallback universe: invalid hit score")
		}
		result.Hits = append(result.Hits, MatchingFallbackUniverseHit{ID: id.String(), Score: score, ReleaseIDs: releases})
		return nil
	}
	if kind == "provider_release_search" {
		for _, hit := range envelope.Releases {
			if err := add(hit.ID, hit.Score, []string{}); err != nil {
				return MatchingFallbackUniverse{}, err
			}
		}
	} else {
		for _, hit := range envelope.Recordings {
			releases := make([]string, 0, len(hit.Releases))
			for _, release := range hit.Releases {
				id, err := uuid.Parse(release.ID)
				if err != nil || id == uuid.Nil {
					return MatchingFallbackUniverse{}, fmt.Errorf("fallback universe: invalid release identity")
				}
				releases = append(releases, id.String())
			}
			if err := add(hit.ID, hit.Score, releases); err != nil {
				return MatchingFallbackUniverse{}, err
			}
		}
	}
	return result, nil
}

// ValidateMatchingFallbackUniverse binds the marked manifest to the exact
// versioned search receipt; legacy full-payload manifests are not promoted.
func ValidateMatchingFallbackUniverse(manifest MatchingFallbackUniverse, receipt MatchingFallbackSearchReceipt) error {
	if manifest.Version != MatchingFallbackUniverseVersion {
		return fmt.Errorf("fallback universe: unsupported manifest version")
	}
	expected, err := MatchingFallbackUniverseFromReceipt(manifest.Kind, receipt)
	if err != nil {
		return err
	}
	actualJSON, err := json.Marshal(manifest)
	if err != nil {
		return fmt.Errorf("fallback universe: invalid manifest")
	}
	expectedJSON, _ := json.Marshal(expected)
	if !matchingJSONEqual(actualJSON, expectedJSON) {
		return fmt.Errorf("fallback universe: manifest differs from receipt")
	}
	return nil
}

// validateCanonicalFallbackSearchProof binds phases to the owned search receipt.
func validateCanonicalFallbackSearchProof(
	phase MatchingAcquisitionPhase, kind string, receipt MatchingFallbackSearchReceipt, childCount int,
) (bool, error) {
	var output map[string]json.RawMessage
	if err := json.Unmarshal(phase.Output, &output); err != nil || output == nil {
		return false, fmt.Errorf("advance matching acquisition: invalid fallback output")
	}
	mode, marked := output["canonical_mode"]
	if !marked {
		return false, fmt.Errorf("advance matching acquisition: fallback canonical mode is required")
	}
	var value string
	var typedOutput MatchingFallbackCanonicalStageOutput
	if err := json.Unmarshal(mode, &value); err != nil || value != MatchingCanonicalFallbackMode ||
		json.Unmarshal(phase.Output, &typedOutput) != nil || typedOutput.CanonicalMode != MatchingCanonicalFallbackMode {
		return true, fmt.Errorf("advance matching acquisition: unsupported fallback canonical mode")
	}
	var input struct {
		ReleaseIDs []string        `json:"release_ids"`
		Manifest   json.RawMessage `json:"search_manifest"`
	}
	var manifest MatchingFallbackUniverse
	if err := json.Unmarshal(phase.Input, &input); err != nil {
		return true, fmt.Errorf("advance matching acquisition: invalid fallback canonical input")
	}
	if err := json.Unmarshal(input.Manifest, &manifest); err != nil || manifest.Kind != kind {
		return true, fmt.Errorf("advance matching acquisition: invalid fallback canonical manifest")
	}
	if err := ValidateMatchingFallbackUniverse(manifest, receipt); err != nil {
		return true, fmt.Errorf("advance matching acquisition: invalid fallback canonical proof: %w", err)
	}
	encoded, err := json.Marshal(manifest)
	if err != nil || !matchingJSONEqual(input.Manifest, encoded) {
		return true, fmt.Errorf("advance matching acquisition: fallback canonical manifest contains unexpected fields")
	}
	if !equalStringSlices(input.ReleaseIDs, manifest.ReleaseIDs) || childCount != len(manifest.ReleaseIDs) {
		return true, fmt.Errorf("advance matching acquisition: fallback canonical lookup set differs from receipt")
	}
	return true, nil
}
