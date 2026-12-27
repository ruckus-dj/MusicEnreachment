package service

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/catalog"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

// MatchingLayoutRecheckStatus reports whether a recovered layout may proceed
// to transactional validation against the current album.
type MatchingLayoutRecheckStatus string

const (
	// MatchingLayoutRecheckMusicBrainz still requires publication authorization.
	MatchingLayoutRecheckMusicBrainz MatchingLayoutRecheckStatus = "musicbrainz"
	// MatchingLayoutRecheckIneligible cannot compare safely and never authorizes
	// a replacement.
	MatchingLayoutRecheckIneligible MatchingLayoutRecheckStatus = "ineligible"
)

// MatchingLayoutRecheckInput freezes one Local-to-MusicBrainz recheck. Captures
// are the exact saved group members used for both providers. CurrentLocal is
// the complete Local edition behind the current automatic assignment.
// CurrentLocalAssignments names its exact per-file provider track IDs.
//
// The Local assignment establishes identity. Only MusicBrainz pairs are scored.
type MatchingLayoutRecheckInput struct {
	AuthorityMode string

	Captures []persistence.IncomingGroupingCapture

	MusicBrainz               catalog.Candidates
	MusicBrainzAcoustIDScores map[MatchingAcoustIDKey]float64

	CurrentLocal            catalogdb.MatchingRelease
	CurrentLocalAssignments []MatchingLayoutAssignment

	Threshold float64
}

// MatchingLayoutRecheck leaves CURRENT coverage to the locked transaction.
type MatchingLayoutRecheck struct {
	Status      MatchingLayoutRecheckStatus `json:"status"`
	Reason      string                      `json:"reason,omitempty"`
	MusicBrainz MatchingLayoutStage         `json:"music_brainz"`
}

// RecheckMatchingLayout checks the same saved files for both editions.
// Both published and unpublished albums have passed the catalog priority check.
func RecheckMatchingLayout(ctx context.Context, input MatchingLayoutRecheckInput) (MatchingLayoutRecheck, error) {
	if err := ctx.Err(); err != nil {
		return MatchingLayoutRecheck{}, err
	}
	if !validMatchingConfidence(input.Threshold) {
		return MatchingLayoutRecheck{}, fmt.Errorf("matching layout recheck threshold must be between 0 and 1")
	}
	return recheckLocalGlobal(ctx, input)
}

func ineligibleMatchingLayoutRecheck(reason string) MatchingLayoutRecheck {
	return MatchingLayoutRecheck{Status: MatchingLayoutRecheckIneligible, Reason: reason}
}

// Validate the recorded positions without re-solving the Local assignment.
func matchingLayoutRecheckLocalPairs(
	files []IncomingFile, release catalogdb.MatchingRelease, assignments []MatchingLayoutAssignment,
) string {
	if release.ID == uuid.Nil || !release.Complete || len(release.Tracks) == 0 {
		return "current Local baseline is missing or incomplete"
	}
	byID := make(map[uuid.UUID]bool, len(release.Tracks))
	coordinates := make(map[[2]int]bool, len(release.Tracks))
	for _, track := range release.Tracks {
		if track.ID == uuid.Nil {
			return "current Local baseline has a missing provider track identity"
		}
		if byID[track.ID] {
			return "current Local baseline repeats a provider track identity"
		}
		if track.Medium < 0 || track.Position < 0 {
			return "current Local baseline has an invalid provider coordinate"
		}
		coordinate := [2]int{track.Medium, track.Position}
		if coordinates[coordinate] {
			return "current Local baseline has duplicate provider coordinates"
		}
		byID[track.ID] = true
		coordinates[coordinate] = true
	}
	if len(assignments) != len(files) {
		return "current Local assignment does not cover the saved file set"
	}
	fileIDs := make(map[domain.MediaVariantID]bool, len(files))
	for _, file := range files {
		fileIDs[file.VariantID] = true
	}
	for _, assignment := range assignments {
		if !fileIDs[assignment.FileMemberID] {
			return "current Local assignment repeats a file or contains a foreign file"
		}
		delete(fileIDs, assignment.FileMemberID)
		if !byID[assignment.ProviderTrackID] {
			return "current Local assignment references a track outside the baseline edition"
		}
	}
	return ""
}
