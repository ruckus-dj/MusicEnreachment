package persistence

import (
	"encoding/json"
	"fmt"
	"math"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
)

// MatchingFallbackUniverseVersion distinguishes universe hydration from legacy
// receipts whose lookup set was selected by search-header ranking.
const MatchingFallbackUniverseVersion = 1

// MatchingCanonicalFallbackMode identifies a canonical automatic fallback plan.
const MatchingCanonicalFallbackMode = "canonical_fallback_v1"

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

type fallbackReleaseLookupMiss struct {
	MBID    string `json:"mbid"`
	Outcome string `json:"lookup_outcome"`
}

// MatchingFallbackReleaseLookupMiss encodes the authoritative not-found
// outcome separately from a successful MusicBrainz release card.
func MatchingFallbackReleaseLookupMiss(mbid string) json.RawMessage {
	encoded, _ := json.Marshal(fallbackReleaseLookupMiss{MBID: mbid, Outcome: "not_found"})
	return encoded
}

// MatchingFallbackReleaseLookupIDs validates a direct response against the
// requested edition. A direct lookup never supplies a search score.
func MatchingFallbackReleaseLookupIDs(mbid string, payload json.RawMessage) ([]string, error) {
	if !validCanonicalID(mbid) {
		return nil, fmt.Errorf("fallback release lookup: invalid requested MBID")
	}
	if matchingJSONEqual(payload, MatchingFallbackReleaseLookupMiss(mbid)) {
		return []string{}, nil
	}
	if err := musicbrainz.ValidateLookupPayload("release", mbid, payload); err != nil {
		return nil, fmt.Errorf("fallback release lookup: %w", err)
	}
	return []string{mbid}, nil
}

func matchingFallbackUniverseFromPayload(kind string, payload json.RawMessage) (MatchingFallbackUniverse, error) {
	var result MatchingFallbackUniverse
	ids, err := FallbackSearchReleaseIDs(kind, payload)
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
