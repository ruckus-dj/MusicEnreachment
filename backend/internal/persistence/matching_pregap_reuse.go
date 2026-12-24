package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

func validatePregapReuseProjection(ctx context.Context, tx bun.Tx, source ProviderSource, cacheKey string, payload []byte) error {
	var raw pregapRelease
	if err := json.Unmarshal(payload, &raw); err != nil {
		return errors.New("cached release pregap projection is invalid")
	}
	hasPregap := false
	for _, medium := range raw.Media {
		hasPregap = hasPregap || medium.Pregap != nil
	}
	if !hasPregap {
		return nil
	}
	releaseKey := strings.TrimPrefix(cacheKey, "release-lookup:")
	snapshot, err := readMusicBrainzMatchingSnapshot(ctx, tx, source.Endpoint, source.ConfigurationIdentity, []string{releaseKey}, []string{cacheKey}, false)
	if err != nil {
		return fmt.Errorf("check cached pregap projection: %w", err)
	}
	if len(snapshot.Releases) != 1 || !snapshot.Releases[0].Complete {
		return errors.New("cached release pregap projection is invalid")
	}
	if !pregapProjectionMatches(raw, snapshot.Releases[0], releaseKey) {
		return errors.New("cached release pregap projection is invalid")
	}
	return nil
}

type pregapTrack struct {
	ID        string `json:"id"`
	Position  int    `json:"position"`
	Number    string `json:"number"`
	Recording struct {
		ID string `json:"id"`
	} `json:"recording"`
}

type pregapRelease struct {
	Media []struct {
		Pregap *pregapTrack  `json:"pregap"`
		Tracks []pregapTrack `json:"tracks"`
	} `json:"media"`
}

func pregapProjectionMatches(raw pregapRelease, release catalogdb.MatchingRelease, releaseKey string) bool {
	var fields struct {
		Tracks []ProviderNormalizedTrack `json:"normalized_tracks"`
	}
	if json.Unmarshal(release.Fields, &fields) != nil {
		return false
	}
	for mediumIndex, medium := range raw.Media {
		if medium.Pregap == nil {
			continue
		}
		sort.SliceStable(medium.Tracks, func(i, j int) bool {
			return medium.Tracks[i].Position < medium.Tracks[j].Position
		})
		tracks := append([]pregapTrack{*medium.Pregap}, medium.Tracks...)
		var normalized, edges int
		for _, t := range fields.Tracks {
			if t.Medium == mediumIndex {
				normalized++
			}
		}
		for _, t := range release.Tracks {
			if t.Medium == mediumIndex {
				edges++
			}
		}
		if normalized != len(tracks) || edges != len(tracks) {
			return false
		}
		for position, t := range tracks {
			recording := strings.ToLower(t.Recording.ID)
			key := fmt.Sprintf("musicbrainz:track:%s:%d:%d:%s", releaseKey, mediumIndex, position, recording)
			id := uuid.NewSHA1(uuid.NameSpaceURL, []byte(key))
			if nativeID, err := uuid.Parse(t.ID); err == nil && nativeID != uuid.Nil {
				id = musicbrainz.ReleaseTrackID(releaseKey, t.ID)
			}
			number := t.Number
			if number == "" {
				number = strconv.Itoa(position)
			}
			normalizedFound, edgeFound := false, false
			for _, n := range fields.Tracks {
				if n.Medium == mediumIndex && n.Position == position && n.ID == id &&
					n.RecordingID == uuid.NewSHA1(uuid.NameSpaceURL, []byte("musicbrainz:recording:"+recording)) &&
					n.RecordingProviderKey == recording && n.DisplayedNumber == number {
					normalizedFound = true
				}
			}
			for _, edge := range release.Tracks {
				if edge.Medium == mediumIndex && edge.Position == position && edge.ID == id &&
					edge.RecordingProviderKey == recording && edge.DisplayedNumber == number {
					edgeFound = true
				}
			}
			if !normalizedFound || !edgeFound {
				return false
			}
		}
	}
	return true
}
