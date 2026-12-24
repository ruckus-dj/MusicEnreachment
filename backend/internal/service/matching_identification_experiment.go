package service

import (
	"context"
	"errors"
	"math"
	"reflect"
	"slices"
	"strings"

	"github.com/google/uuid"
	mb "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
)

// IdentificationTrial uses frozen inputs only. Additional holds the offline
// MusicBrainz search universe. Leave it empty to score known candidates alone.
type IdentificationTrial struct {
	Sources          []matching.TrialSource
	Text, Additional []matching.TrialRelease
	Threshold        float64
}

var errIdentificationTrial = errors.New("invalid identification trial")

// Advance returns the continuation to the caller. Pending deliveries leave
// the group without a winner and never hold a worker waiting for another job.
func (trial IdentificationTrial) Advance(ctx context.Context, fetch *ProviderFetchService, files []domain.IdentificationFile, previous []domain.IdentificationResult, additional ...FingerprintProvider) ([]domain.IdentificationResult, *matching.TrialResult, error) {
	if fetch == nil || len(files) == 0 || len(files) != len(trial.Sources) {
		return nil, nil, errIdentificationTrial
	}
	for i, file := range files {
		if file.FileID != trial.Sources[i].ID {
			return nil, nil, errIdentificationTrial
		}
	}
	results, err := fetch.IdentifyGroup(ctx, files, previous, additional...)
	if err != nil {
		return nil, nil, err
	}
	for _, result := range results {
		if result.State == domain.IdentificationPending {
			return results, nil, ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	winner, err := trial.Replay(results)
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	return results, winner, err
}

// Replay separates catalog hints from the per-file scoring signal. A release
// identifier never supplies confidence for any of its tracks.
func (trial IdentificationTrial) Replay(results []domain.IdentificationResult) (*matching.TrialResult, error) {
	if len(trial.Sources) == 0 || !(trial.Threshold >= 0 && trial.Threshold <= 1) || (len(trial.Additional) > 0 && results == nil) {
		return nil, errIdentificationTrial
	}
	var ids mb.TrialIDs
	scores := make(map[string]map[string]float64)
	files := make(map[string]bool)
	for _, src := range trial.Sources {
		if _, exists := files[src.ID]; src.ID == "" || exists {
			return nil, errIdentificationTrial
		}
		files[src.ID] = results == nil
	}
	type providerResult struct {
		file, code string
		source     uuid.UUID
	}
	seen := make(map[providerResult]bool)
	for _, result := range results {
		id := providerResult{result.FileID, result.Code, result.ProviderSourceID}
		if seen[id] {
			return nil, errIdentificationTrial
		}
		seen[id] = true
		if _, exists := files[result.FileID]; !exists || result.Code == "" {
			return nil, errIdentificationTrial
		}
		files[result.FileID] = true
		switch result.State {
		case domain.IdentificationSkipped, domain.IdentificationFailed, domain.IdentificationCancelled:
			if len(result.Candidates) != 0 {
				return nil, errIdentificationTrial
			}
			continue
		case domain.IdentificationReady:
		default:
			return nil, errIdentificationTrial
		}
		for _, hit := range result.Candidates {
			if err := ids.Add(hit.RecordingIDs, hit.ReleaseIDs); err != nil {
				return nil, err
			}
			if result.Code != "acoustid" || hit.Score == nil {
				continue
			}
			score := *hit.Score
			if math.IsNaN(score) || score < 0 || score > 1 {
				return nil, errIdentificationTrial
			}
			for _, recording := range hit.RecordingIDs {
				if recording.Namespace != "musicbrainz" {
					continue
				}
				key := strings.ToLower(recording.ID)
				if scores[key] == nil {
					scores[key] = make(map[string]float64)
				}
				scores[key][result.FileID] = max(scores[key][result.FileID], score)
			}
		}
	}
	for _, complete := range files {
		if !complete {
			return nil, errIdentificationTrial
		}
	}
	releases, err := trial.candidates(ids, scores, results != nil)
	if err != nil {
		return nil, err
	}
	// Limit branching search per edition. An incomplete search is an error.
	return matching.ChooseTrial(trial.Sources, releases, trial.Threshold, 1_000_000)
}

func (trial IdentificationTrial) candidates(ids mb.TrialIDs, scores map[string]map[string]float64, identified bool) ([]matching.TrialRelease, error) {
	seen := make(map[string]matching.TrialRelease)
	var releases []matching.TrialRelease
	for i, card := range slices.Concat(trial.Text, trial.Additional) {
		if identified {
			if !mb.ValidMBID(card.ID) || len(card.Positions) == 0 {
				return nil, errIdentificationTrial
			}
			card.ID = strings.ToLower(card.ID)
			card.Positions = slices.Clone(card.Positions)
			for j := range card.Positions {
				pos := &card.Positions[j]
				if len(pos.AcousticByFile) != 0 || !mb.ValidMBID(pos.RecordingMBID) {
					return nil, errIdentificationTrial
				}
				pos.RecordingMBID = strings.ToLower(pos.RecordingMBID)
				pos.AcousticByFile = scores[pos.RecordingMBID]
			}
			if i >= len(trial.Text) && !ids.Includes(card) {
				continue
			}
		}
		if previous, exists := seen[card.ID]; exists {
			if !reflect.DeepEqual(previous, card) {
				return nil, errIdentificationTrial
			}
			continue
		}
		seen[card.ID] = card
		releases = append(releases, card)
	}
	return releases, nil
}
