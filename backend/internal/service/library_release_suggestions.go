package service

import (
	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

// Scoring is optional. Only the repository can authorize a position and
// its exact target. Missing analysis must not disable explicit assignments.
func rematchSuggestions(candidate persistence.LibraryReleaseRematchCandidate) []persistence.LibraryReleaseRematchAssignment {
	empty := []persistence.LibraryReleaseRematchAssignment{}
	album := candidate.Matching
	if album == nil || len(album.Snapshot.Releases) != 1 {
		return empty
	}
	row := album.Snapshot.Releases[0]
	if !row.Complete || row.ProviderKey != candidate.TargetMBID.String() {
		return empty
	}
	reader := catalogdb.SnapshotReader{ProviderCode: "musicbrainz"}
	releases, err := reader.LoadReleases(album.Snapshot.Source.ProviderID, album.Snapshot.Releases, domain.ReleaseMatching())
	if err != nil || len(releases) != 1 {
		return empty
	}
	card, err := matchingEdition(releases[0], row, acousticByRecording(album.Captures, nil), nil)
	if err != nil {
		return empty
	}
	tracks := make(map[uuid.UUID]matching.TrialPosition, len(card.Positions))
	for i, position := range card.Positions {
		tracks[row.Tracks[i].ID] = position
	}
	view, err := incomingFilesFromCaptures(album.Captures)
	if err != nil {
		return empty
	}
	sources, err := matchingSources(view.Files, album.Captures, true)
	if err != nil {
		return empty
	}
	return compatibleRematchPairs(candidate, sources, tracks)
}

func compatibleRematchPairs(candidate persistence.LibraryReleaseRematchCandidate, sources []matching.TrialSource, tracks map[uuid.UUID]matching.TrialPosition) []persistence.LibraryReleaseRematchAssignment {
	album := candidate.Matching
	byFile := make(map[string]matching.TrialSource, len(sources))
	for _, source := range sources {
		byFile[source.ID] = source
	}
	files := make(map[domain.MediaVariantID]int)
	targets := make(map[uuid.UUID]int)
	for _, id := range album.Positions {
		files[id]++
	}
	for _, pos := range candidate.Positions {
		if id := pos.CompatibleTargetTrackID; id != nil {
			targets[*id]++
		}
	}
	pairs := make([]persistence.LibraryReleaseRematchAssignment, 0, len(candidate.Positions))
	for _, pos := range candidate.Positions {
		id := pos.CompatibleTargetTrackID
		file, ok := album.Positions[pos.PositionID]
		if !ok || files[file] != 1 || id == nil || targets[*id] != 1 {
			continue
		}
		source, found := byFile[file.String()]
		target, exists := tracks[*id]
		if !found || !exists {
			continue
		}
		score, err := matching.ScoreTrack(source.File, target.TrackFor(source.ID), nil)
		if err == nil && score.Weight > 0 && score.Value >= album.Threshold {
			pairs = append(pairs, persistence.LibraryReleaseRematchAssignment{PositionID: pos.PositionID, TargetTrackID: *id})
		}
	}
	return pairs
}
