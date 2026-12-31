package service

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/catalog"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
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

	// Only the parent's own cancellation check inside PreviewTrial
	// interrupts an admitted comparison without a terminal result.
	parent, interrupt := context.WithCancel(t.Context())
	defer interrupt()
	interrupted := album
	interrupted.AdmitEdition = func(string) error {
		interrupt()
		return nil
	}
	if _, _, err := comparePublishedEditions(parent, interrupted); err != persistence.ErrEditionInterrupted {
		t.Fatalf("parent interruption = %v", err)
	}

	// Local changes can arrive before the first track, with or without a binding.
	expired, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()
	for _, key := range []string{"", current.ProviderKey} {
		input := album
		input.CurrentKey = key
		complete := matchingLayoutIncomingRelease("new", 1, "{}")
		empty := complete
		empty.Tracks = nil
		var admitted string
		input.AdmitEdition = func(digest string) error {
			if digest == admitted {
				return persistence.ErrEditionScoreBlocked
			}
			admitted = digest
			return nil
		}
		review := func(ctx context.Context, want error, rows ...catalogdb.MatchingRelease) {
			t.Helper()
			input.Snapshot.Releases = rows
			if _, err := scorePublishedChanges(ctx, "local", input); !errors.Is(err, want) {
				t.Fatalf("Local incumbent %q, %d editions: got %v, want %v", key, len(rows), err, want)
			}
		}
		review(expired, context.DeadlineExceeded, current)
		review(t.Context(), persistence.ErrEditionScoreBlocked, empty, current)
		review(t.Context(), persistence.ErrEditionScoreBlocked, current)
		if key != "" {
			review(t.Context(), catalog.ErrIncomplete, candidate)
			blank := current
			blank.Tracks = nil
			review(t.Context(), catalog.ErrIncomplete, blank, candidate)
		}
		before := admitted
		review(t.Context(), nil, complete, current)
		if admitted == before {
			t.Fatal("first Local track did not reopen scoring")
		}
	}

	// Both production callbacks must stop before PreviewTrial on the same
	// projection. A cover or a more precise date within a year is immaterial.
	digest := func(input persistence.PublishedAlbum) string {
		t.Helper()
		var value string
		input.AdmitEdition = func(key string) error {
			value = key
			return persistence.ErrEditionScoreBlocked
		}
		_, _, err := comparePublishedEditions(t.Context(), input)
		if !errors.Is(err, persistence.ErrEditionScoreBlocked) || value == "" {
			t.Fatalf("comparison admission = %q, %v", value, err)
		}
		want := value
		value = ""
		if _, err := scorePublishedChanges(t.Context(), "musicbrainz", input); !errors.Is(err, persistence.ErrEditionScoreBlocked) || value != want {
			t.Fatalf("artist admission = %q, %v", value, err)
		}
		return want
	}
	probe := album
	probe.Snapshot.Releases = slices.Clone(album.Snapshot.Releases)
	row := &probe.Snapshot.Releases[0]
	row.Fields = []byte(`{"date":"2001"}`)
	original := digest(probe)
	row.Fields = []byte(`{"date":"2001-02","cover-art-archive":{"front":true}}`)
	if digest(probe) != original {
		t.Fatal("non-scoring fields reopened a failure")
	}
	row.Fields = []byte(`{"date":"2002"}`)
	if digest(probe) == original {
		t.Fatal("new release year did not reopen scoring")
	}
	beforeThreshold := digest(probe)
	probe.Threshold = .8
	if digest(probe) == beforeThreshold {
		t.Fatal("changed scoring inputs ignored")
	}

	tags := map[string][]string{"DISCNUMBER": {"1"}}
	sources := []matching.TrialSource{{ID: "file", File: matching.ExperimentFile{Tags: tags}}}
	cards := []matching.TrialRelease{{ID: "edition", Positions: []matching.TrialPosition{{Medium: 1}, {Medium: 2}}}}
	position := &cards[0].Positions[0]
	position.Track.Duration = new(3.0)
	position.Track.Credits = []domain.ArtistCredit{{Name: "display", EmbeddedName: "embedded"}}
	key := func() string {
		t.Helper()
		value, err := editionScoreDigest("", .7, sources, cards)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	last := key()
	position.AcousticByFile = map[string]float64{"unrelated": .9}
	position.Track.RecordingDuration = new(7.0)
	if key() != last {
		t.Fatal("empty acoustics or shadowed duration reopened scoring")
	}
	changed := func(field string) {
		t.Helper()
		next := key()
		if next == last {
			t.Fatalf("ignored %s", field)
		}
		last = next
	}
	tags["DISCNUMBER"] = []string{"1", "2"}
	changed("ambiguous disc")
	position.AcousticByFile["file"] = 0
	changed("measured zero")
	sources[0].Folders = []string{"original"}
	sources = append(sources, matching.TrialSource{ID: "other", Folders: []string{"original"}})
	last = key()
	sources[0].Folders, sources[1].Folders = []string{"renamed"}, []string{"renamed"}
	if key() != last {
		t.Fatal("folder rename changed the overlap graph")
	}
	sources[1].Folders = nil
	changed("removed overlap")
	position.Track.Credits[0].EmbeddedName = "new embedded"
	changed("canonical artist candidate")
	position.Track.Credits[0].Name = "new display"
	changed("display artist candidate")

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
