package service

import (
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

func TestComparePublishedEditions(t *testing.T) {
	root := uuid.New()
	first, second := domain.MediaVariantID{1}, domain.MediaVariantID{2}
	current := matchingLayoutIncomingRelease("b", 2, "{}")
	candidate := matchingLayoutIncomingRelease("a", 2, "{}")
	current.ID, candidate.ID = uuid.UUID{2}, uuid.UUID{1}
	album := persistence.PublishedAlbum{
		CurrentKey: current.ProviderKey,
		Positions:  map[uuid.UUID]domain.MediaVariantID{uuid.New(): first, uuid.New(): second},
		Captures: []persistence.IncomingGroupingCapture{
			matchingLayoutIncomingCapture(first, root, 1),
			matchingLayoutIncomingCapture(second, root, 2),
		},
		Threshold: .7,
		Snapshot: persistence.ProviderMatchingSnapshot{
			Source:   persistence.ProviderSource{ID: uuid.New(), ProviderID: uuid.New()},
			Releases: []catalogdb.MatchingRelease{candidate, current},
		},
	}
	compare := func(step string, input persistence.PublishedAlbum, want uuid.UUID, assignments ...persistence.MatchingLayoutDecisionAssignment) {
		t.Helper()
		id, got, err := comparePublishedEditions(t.Context(), input)
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		for _, code := range []string{"local", "musicbrainz"} {
			result, err := scorePublishedChanges(t.Context(), code, input)
			if err != nil || result.Target != id || !slices.Equal(result.Pairs, got) {
				t.Fatalf("%s: %s secondary ranking = %+v, %v", step, code, result, err)
			}
		}
		if id != want || len(got) != len(assignments) {
			t.Fatalf("%s: got %s %v, want %s %v", step, id, got, want, assignments)
		}
		for _, assignment := range assignments {
			if !slices.Contains(got, assignment) {
				t.Fatalf("%s: missing %v in %v", step, assignment, got)
			}
		}
	}

	compare("smaller ID cannot break a tie with CURRENT", album, uuid.Nil)

	// Only the album title differs. Both editions still have perfect track pairs.
	album.Snapshot.Releases[1].Name = "ZZZZZZZ"
	one := persistence.MatchingLayoutDecisionAssignment{FileMemberID: first, ProviderTrackID: candidate.Tracks[0].ID}
	two := persistence.MatchingLayoutDecisionAssignment{FileMemberID: second, ProviderTrackID: candidate.Tracks[1].ID}
	compare("strictly better album", album, candidate.ID, one, two)

	replay := album
	replay.CurrentKey = candidate.ProviderKey
	compare("replay with weaker challenger", replay, uuid.Nil)

	// Coverage is checked by the caller after ranking the complete tracklists.
	album.Snapshot.Releases[0].Tracks[1].RecordingTitle = "ZZZZZZZ"
	compare("partial winner goes to coverage check", album, candidate.ID, one)
	album.Threshold = .95
	compare("neither album reaches threshold", album, uuid.Nil)
}
