package service

import (
	"context"
	"errors"
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/acoustid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

var ErrIdentificationPending = errors.New("matching is waiting for fingerprint identification")

func (evaluator *MatchingEvaluationService) loadMatchingIdentification(ctx context.Context, selected []persistence.IncomingGroupingCapture) error {
	reader, ok := evaluator.captures.(interface {
		LoadMatchingIdentification(context.Context, []persistence.IncomingGroupingCapture) error
	})
	if !ok {
		return nil
	}
	return reader.LoadMatchingIdentification(ctx, selected)
}

func matchingAcoustIDScores(captures []persistence.IncomingGroupingCapture) map[MatchingAcoustIDKey]float64 {
	scores := make(map[MatchingAcoustIDKey]float64)
	for _, capture := range captures {
		if capture.VariantID == nil {
			continue
		}
		for recording, score := range capture.AcoustIDScores {
			key := MatchingAcoustIDKey{FileID: *capture.VariantID, RecordingID: recording}
			scores[key] = max(scores[key], score)
		}
	}
	return scores
}

// The discovery plan uses only IDs. Calculations read confidence afresh under
// their own snapshot and compare it again under the write fence.
func identifyMatchingGroup(ctx context.Context, provider any, captures []persistence.IncomingGroupingCapture, wait persistence.IdentificationWait) (map[domain.MediaVariantID]domain.MusicBrainzIDs, error) {
	fetch, ok := provider.(*ProviderFetchService)
	if !ok || fetch == nil || fetch.operations == nil {
		return nil, nil
	}
	var files []domain.IdentificationFile
	keys := make(map[domain.MediaVariantID]string)
	for _, c := range captures {
		if c.VariantID == nil || c.FingerprintDuration == nil || c.ProbeWinner == nil {
			continue
		}
		if _, usable := acoustid.LookupDuration(*c.FingerprintDuration); !usable {
			continue
		}
		key, err := persistence.AcoustIDRequestCacheKeyForCapture(c)
		if err != nil {
			continue
		}
		id := *c.VariantID
		if _, found := keys[id]; found {
			// Use the same representative as MatchingMembersFromCaptures.
			// The layout validator rejects conflicting location observations.
			continue
		}
		keys[id] = key
		files = append(files, domain.IdentificationFile{FileID: id.String(), VariantID: id, WorkID: c.WorkID})
	}
	if len(files) == 0 {
		return nil, nil
	}
	results, err := fetch.identifyGroup(ctx, files, nil, &wait)
	if err != nil {
		return nil, err
	}
	identified := make(map[domain.MediaVariantID]domain.MusicBrainzIDs)
	for _, result := range results {
		if result.CacheKey != keys[result.VariantID] {
			return nil, persistence.ErrSourceAnalysisStale
		}
		if result.State == domain.IdentificationPending {
			return nil, ErrIdentificationPending
		}
		ids := identified[result.VariantID]
		for _, hit := range result.Candidates {
			ids.Recordings = appendMusicBrainzIDs(ids.Recordings, hit.RecordingIDs)
			ids.Releases = appendMusicBrainzIDs(ids.Releases, hit.ReleaseIDs)
		}
		identified[result.VariantID] = ids
	}
	return identified, nil
}

func appendMusicBrainzIDs(ids []string, values []domain.ExternalID) []string {
	for _, value := range values {
		if value.Namespace == "musicbrainz" {
			ids = append(ids, strings.ToLower(value.ID))
		}
	}
	return ids
}
