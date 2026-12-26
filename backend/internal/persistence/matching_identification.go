package persistence

import (
	"context"
	"encoding/json"
	"maps"
	"slices"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/acoustid"
	"github.com/uptrace/bun"
)

// A score belongs only to recordings on its own hit. Release-only hits and
// recordings without confidence still expand the search.
func projectAcoustID(response acoustid.LookupResult) (domain.MusicBrainzIDs, map[string]float64) {
	recordings, releases := make(map[string]bool), make(map[string]bool)
	var scores map[string]float64
	for _, hit := range response.Matches {
		for _, raw := range hit.ReleaseIDs {
			if id, err := uuid.Parse(raw); err == nil && id != uuid.Nil {
				releases[id.String()] = true
			}
		}
		for _, raw := range hit.RecordingIDs {
			id, err := uuid.Parse(raw)
			if err != nil || id == uuid.Nil {
				continue
			}
			key := id.String()
			recordings[key] = true
			if hit.Score != nil && *hit.Score >= 0 && *hit.Score <= 1 {
				if scores == nil {
					scores = make(map[string]float64)
				}
				scores[key] = max(scores[key], *hit.Score)
			}
		}
	}
	return domain.MusicBrainzIDs{
		Recordings: slices.Sorted(maps.Keys(recordings)),
		Releases:   slices.Sorted(maps.Keys(releases)),
	}, scores
}

func (repository *IncomingGroupingRepository) LoadMatchingIdentification(ctx context.Context, selected []IncomingGroupingCapture) error {
	return loadMatchingIdentification(ctx, repository.db, selected, false)
}

// Read only accepted results for the selected fingerprint. This is also the
// write-side reread, so an absent response must be fenced like a present one.
func loadMatchingIdentification(ctx context.Context, tx bun.IDB, captures []IncomingGroupingCapture, lock bool) error {
	byKey := make(map[string][]int)
	for i, capture := range captures {
		if capture.VariantID == nil || !capture.Ready {
			continue
		}
		if key, err := AcoustIDRequestCacheKeyForCapture(capture); err == nil {
			byKey[key] = append(byKey[key], i)
		}
	}
	if len(byKey) == 0 {
		return nil
	}
	keys := slices.Collect(maps.Keys(byKey))
	source := officialAcoustIDSourceID()
	if lock {
		if err := lockAcoustIDCacheKeys(ctx, tx, source, keys, true); err != nil {
			return err
		}
	}
	var rows []struct {
		CacheKey string
		Payload  json.RawMessage
	}
	if err := tx.NewRaw(`SELECT c.cache_key,c.payload FROM provider_response_cache c
		JOIN provider_source s ON s.id=c.provider_source_id AND s.provider_id=c.provider_id
		JOIN provider p ON p.id=s.provider_id
		WHERE s.id=? AND s.configuration_identity=? AND p.code=? AND c.cache_key IN (?) AND c.payload IS NOT NULL`,
		source, acoustIDSourceIdentity, acoustIDProviderCode, bun.List(keys)).Scan(ctx, &rows); err != nil {
		return err
	}
	for _, row := range rows {
		var response acoustid.LookupResult
		if json.Unmarshal(row.Payload, &response) != nil || !response.Available {
			continue
		}
		ids, scores := projectAcoustID(response)
		for _, i := range byKey[row.CacheKey] {
			captures[i].Identification, captures[i].AcoustIDScores = ids, scores
		}
	}
	return nil
}
