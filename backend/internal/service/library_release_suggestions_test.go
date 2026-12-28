package service

import (
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

func TestRematchSuggestions(t *testing.T) {
	target, position, other := uuid.New(), uuid.New(), uuid.New()
	row := matchingLayoutIncomingRelease(target.String(), 2, "{}")
	row.Name = "Unrelated album"
	file := domain.MediaVariantID{1}
	capture := matchingLayoutIncomingCapture(file, uuid.New(), 1)
	album := &persistence.PublishedAlbum{
		Positions: map[uuid.UUID]domain.MediaVariantID{position: file},
		Captures:  []persistence.IncomingGroupingCapture{capture},
		Threshold: 1,
		Snapshot: persistence.ProviderMatchingSnapshot{
			Source:   persistence.ProviderSource{ID: uuid.New(), ProviderID: uuid.New()},
			Releases: []catalogdb.MatchingRelease{row},
		},
	}
	track := row.Tracks[0].ID
	candidate := persistence.LibraryReleaseRematchCandidate{
		TargetMBID: target, Matching: album,
		Positions: []persistence.LibraryReleaseRematchPosition{{PositionID: position, CompatibleTargetTrackID: &track}},
	}
	pair := persistence.LibraryReleaseRematchAssignment{PositionID: position, TargetTrackID: track}
	expect := func(step string, want ...persistence.LibraryReleaseRematchAssignment) {
		t.Helper()
		if got := rematchSuggestions(candidate); !slices.Equal(got, want) {
			t.Fatalf("%s: got %v, want %v", step, got, want)
		}
	}
	// Catalog match retains scores for explicit corrections, including pairs
	// that the assignment cannot suggest automatically.
	catalogScores := func(wantScore, wantSuggestion bool) {
		t.Helper()
		for _, provider := range []string{"local", "musicbrainz"} {
			scores, err := scoreCatalogMatch(t.Context(), provider, *album)
			if err != nil {
				t.Fatal(err)
			}
			for id := range album.Positions {
				i := slices.IndexFunc(scores, func(s persistence.CatalogMatchScore) bool {
					return s.PositionID == id && s.ProviderTrackID == track
				})
				if i < 0 || (scores[i].Score == album.Threshold) != wantScore || scores[i].Suggested != wantSuggestion {
					t.Fatalf("%s position %s at threshold %g: %+v", provider, id, album.Threshold, scores)
				}
			}
		}
	}
	expect("exact threshold without album cutoff", pair)
	catalogScores(true, true)
	album.Captures[0].AcoustIDScores = map[string]float64{row.Tracks[1].RecordingProviderKey: 0}
	expect("another recording has no weight", pair)
	album.Captures[0].AcoustIDScores[row.Tracks[0].RecordingProviderKey] = 0
	expect("zero on this pair has weight")
	catalogScores(false, false)
	album.Captures[0].AcoustIDScores[row.Tracks[0].RecordingProviderKey] = 1
	expect("fresh acoustic evidence", pair)
	album.Positions[other] = file
	expect("duplicate file")
	catalogScores(true, false)
	delete(album.Positions, other)
	candidate.Positions = append(candidate.Positions, persistence.LibraryReleaseRematchPosition{PositionID: other, CompatibleTargetTrackID: &track})
	expect("duplicate target")
	candidate.Positions[0].CompatibleTargetTrackID = nil
	expect("incompatible or missing CURRENT")
}
