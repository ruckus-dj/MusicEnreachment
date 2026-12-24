package service

import (
	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

func experimentLayoutRelease(id string) catalogdb.MatchingRelease {
	return catalogdb.MatchingRelease{
		ProviderKey: id,
		Tracks: []catalogdb.MatchingReleaseTrack{
			{ID: uuid.New(), Medium: 0, Position: 0},
			{ID: uuid.New(), Medium: 0, Position: 1},
		},
	}
}

func experimentLayoutEdge(file domain.MediaVariantID, release string, medium, position int, releaseConfidence, assignmentConfidence float64) MatchingInput {
	return MatchingInput{
		FileID: file, ReleaseID: release, Medium: medium, Track: position,
		ReleaseScore:    matching.MatchingScore{Profile: matching.ReleaseMatchingProfile, Confidence: releaseConfidence},
		AssignmentScore: matching.MatchingScore{Profile: matching.RecordingReleaseMatchingProfile, Confidence: assignmentConfidence},
	}
}
