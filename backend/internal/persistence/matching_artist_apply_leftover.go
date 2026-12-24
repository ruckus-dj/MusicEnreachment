package persistence

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

func matchingReleaseAllowsLeftovers(release catalogdb.MatchingRelease) bool {
	var fields struct {
		Group struct {
			PrimaryType string `json:"primary-type"`
		} `json:"release-group"`
	}
	return len(release.Tracks) > 1 &&
		json.Unmarshal(release.Fields, &fields) == nil &&
		strings.EqualFold(strings.TrimSpace(fields.Group.PrimaryType), "album")
}

func currentArtistLeftoverMembers(evaluated []domain.MediaVariantID, activeLocations []IncomingGroupingMemberLocation, unassigned map[domain.MediaVariantID]map[domain.MediaVariantID]uuid.UUID) ([]domain.MediaVariantID, []IncomingGroupingMemberLocation) {
	var members []domain.MediaVariantID
	for _, id := range evaluated {
		if _, omitted := unassigned[id]; omitted {
			members = append(members, id)
		}
	}
	var locations []IncomingGroupingMemberLocation
	for _, location := range activeLocations {
		mediaID, confirmed := location.VariantID.MediaID()
		if !confirmed {
			continue
		}
		if _, omitted := unassigned[mediaID]; omitted {
			locations = append(locations, location)
		}
	}
	return members, locations
}

// matchingDecisionCoversWholeSelectedTracklist proves that a leftover-bearing
// decision assigns every accepted track of the selected release exactly once.
// This distinguishes a complete edition plus extra files from a partial layout
// that must stay in review.
func matchingDecisionCoversWholeSelectedTracklist(decision persistedMatchingDecision, release catalogdb.MatchingRelease) error {
	if release.ID == uuid.Nil || release.ProviderKey == "" || !release.Complete || len(release.Tracks) == 0 {
		return fmt.Errorf("leftover-bearing decision requires a complete selected release tracklist")
	}
	tracks := make(map[uuid.UUID]struct{}, len(release.Tracks))
	for _, track := range release.Tracks {
		if track.ID == uuid.Nil || track.RecordingProviderKey == "" {
			return fmt.Errorf("leftover-bearing decision requires valid selected release tracks")
		}
		if _, duplicate := tracks[track.ID]; duplicate {
			return fmt.Errorf("leftover-bearing decision selected release has a duplicate track")
		}
		tracks[track.ID] = struct{}{}
	}
	assigned := make(map[uuid.UUID]struct{}, len(decision.Assignments))
	for _, assignment := range decision.Assignments {
		if _, ok := tracks[assignment.ProviderTrackID]; !ok {
			return fmt.Errorf("leftover-bearing decision assigns a track outside the selected release")
		}
		if _, duplicate := assigned[assignment.ProviderTrackID]; duplicate {
			return fmt.Errorf("leftover-bearing decision does not assign distinct provider track IDs")
		}
		assigned[assignment.ProviderTrackID] = struct{}{}
	}
	if len(assigned) != len(tracks) {
		return fmt.Errorf("leftover-bearing decision must assign every selected release track exactly once")
	}
	return nil
}
