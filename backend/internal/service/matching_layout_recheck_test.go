package service

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/catalog"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

func TestMatchingLayoutRecheckPolicy(t *testing.T) {
	first, second := domain.MediaVariantID{1}, domain.MediaVariantID{2}
	root := uuid.New()
	firstLocal, secondLocal := uuid.New(), uuid.New()
	firstMusicBrainz, secondMusicBrainz := uuid.New(), uuid.New()
	captures := []persistence.IncomingGroupingCapture{
		matchingLayoutRecheckCapture(first, root, "One", 1),
		matchingLayoutRecheckCapture(second, root, "Two", 2),
	}
	localAssignments := []MatchingLayoutAssignment{
		{FileMemberID: first, ProviderTrackID: firstLocal},
		{FileMemberID: second, ProviderTrackID: secondLocal},
	}
	input := MatchingLayoutRecheckInput{
		AuthorityMode: "automatic",
		Captures:      captures,
		MusicBrainz: catalog.Candidates{Shortlist: []string{"musicbrainz-edition"},
			Layouts: []catalogdb.MatchingRelease{
				matchingLayoutRecheckRelease("musicbrainz-edition", firstMusicBrainz, secondMusicBrainz, "One", "Two"),
			}},
		CurrentLocal:            matchingLayoutRecheckRelease("local-edition", firstLocal, secondLocal, "One", "Two"),
		CurrentLocalAssignments: localAssignments,
		Threshold:               0.70,
	}

	var err error
	input.MusicBrainz, err = input.MusicBrainz.Prepare(mbcatalog.Catalog{}, uuid.Nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("equal exact sums retain Local", func(t *testing.T) {
		got, err := RecheckMatchingLayout(t.Context(), input)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != MatchingLayoutRecheckRetained {
			t.Fatalf("status = %q, want retained: %+v", got.Status, got)
		}
		if got.CurrentLocalScore == "" || got.CurrentLocalScore != got.MusicBrainzScore {
			t.Fatalf("equal layouts must report equal exact sums: %q / %q", got.CurrentLocalScore, got.MusicBrainzScore)
		}
	})

	t.Run("published album follows catalog priority despite equal sums", func(t *testing.T) {
		published := input
		published.Published = true
		got, err := RecheckMatchingLayout(t.Context(), published)
		if err != nil || got.Status != MatchingLayoutRecheckMusicBrainz {
			t.Fatalf("published album = %+v, %v", got, err)
		}
	})

	t.Run("strict win with the same provider positions", func(t *testing.T) {
		win := input
		win.CurrentLocal = matchingLayoutRecheckRelease(
			"local-edition", firstLocal, secondLocal, "Wrong One", "Wrong Two",
		)
		got, err := RecheckMatchingLayout(t.Context(), win)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != MatchingLayoutRecheckMusicBrainz {
			t.Fatalf("status = %q, want musicbrainz: %+v", got.Status, got)
		}
		if got.CurrentLocalScore == "" || got.MusicBrainzScore == "" ||
			got.CurrentLocalScore == got.MusicBrainzScore {
			t.Fatalf("strict win must report distinct exact sums: %q / %q", got.CurrentLocalScore, got.MusicBrainzScore)
		}
		localCoordinates := matchingLayoutRecheckCoordinates(input.CurrentLocal, localAssignments)
		musicBrainzCoordinates := matchingLayoutRecheckCoordinates(
			input.MusicBrainz.Layouts[0], got.MusicBrainz.Assignments,
		)
		if !maps.Equal(localCoordinates, musicBrainzCoordinates) {
			t.Fatalf("win changed provider coordinates: local=%v musicbrainz=%v", localCoordinates, musicBrainzCoordinates)
		}
	})

	t.Run("different file set is not a win", func(t *testing.T) {
		mismatch := input
		mismatch.CurrentLocalAssignments = []MatchingLayoutAssignment{
			{FileMemberID: first, ProviderTrackID: firstLocal},
		}
		got, err := RecheckMatchingLayout(t.Context(), mismatch)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != MatchingLayoutRecheckIneligible || got.Reason == "" {
			t.Fatalf("partial baseline must be ineligible: %+v", got)
		}
	})

	t.Run("manual authority is never overridden", func(t *testing.T) {
		manual := input
		manual.AuthorityMode = "manual"
		got, err := RecheckMatchingLayout(t.Context(), manual)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != MatchingLayoutRecheckIneligible {
			t.Fatalf("manual authority status = %q, want ineligible", got.Status)
		}
	})
}

func TestMatchingLayoutRecheckExactSumIsNotRounded(t *testing.T) {
	nearOne := math.Nextafter(1, 0)
	var localEdges []MatchingInput
	for _, confidence := range []float64{nearOne, nearOne, 0.75} {
		localEdges = append(localEdges, MatchingInput{AssignmentScore: matching.MatchingScore{Confidence: confidence}})
	}
	localScore, err := matchingLayoutRecheckScore(localEdges)
	if err != nil {
		t.Fatal(err)
	}
	localEdges[0].AssignmentScore.Confidence = 1
	candidate, err := matchingLayoutRecheckScore(localEdges)
	if err != nil || !matchingLayoutRecheckStrictlyBetter(candidate, localScore) {
		t.Fatalf("exact sum did not prefer the strictly higher layout: %v / %v", localScore, candidate)
	}
	localRounded, _ := localScore.Float64()
	rounded, _ := candidate.Float64()
	if localRounded != rounded {
		t.Fatalf("fixture must round equal: %v / %v", localRounded, rounded)
	}
}

func matchingLayoutRecheckCapture(
	fileID domain.MediaVariantID, root uuid.UUID, title string, position int,
) persistence.IncomingGroupingCapture {
	analysisID := uuid.New()
	return persistence.IncomingGroupingCapture{
		VariantID: &fileID, WorkID: uuid.New(), LocationID: uuid.New(), RootID: root,
		CaptureAnalysisID: &analysisID, Ready: true, Fingerprint: new("fp"),
		RelativePath: fmt.Sprintf("%s.flac", fileID), ConfiguredPath: "/music", InventoryPath: "/music",
		Mtime: time.Unix(1, 0),
		Tags: json.RawMessage(fmt.Sprintf(
			`{"ALBUM":["Album"],"ALBUMARTIST":["Artist"],"ARTIST":["Artist"],"TITLE":[%q],"TRACKNUMBER":["%d"]}`,
			title, position,
		)),
		ProbeResult: json.RawMessage(`{"format":{"duration":"200"},"streams":[{"codec_type":"audio","duration":"200"}]}`),
	}
}

func matchingLayoutRecheckRelease(
	key string, firstTrack, secondTrack uuid.UUID, firstTitle, secondTitle string,
) catalogdb.MatchingRelease {
	return catalogdb.MatchingRelease{
		ID: uuid.New(), ProviderKey: key, Name: "Album", Complete: true,
		Credits: []catalogdb.MatchingReleaseCredit{{Position: 0, Name: "Artist"}},
		Tracks: []catalogdb.MatchingReleaseTrack{
			{
				ID: firstTrack, Medium: 0, Position: 0, DisplayedNumber: "1",
				RecordingProviderKey: key + "-recording-1", RecordingTitle: firstTitle,
				RecordingArtists: []string{"Artist"}, RecordingLengthMS: matchingLayoutRecheckDuration(200000),
				ReleaseLengthMS: matchingLayoutRecheckDuration(200000),
			},
			{
				ID: secondTrack, Medium: 0, Position: 1, DisplayedNumber: "2",
				RecordingProviderKey: key + "-recording-2", RecordingTitle: secondTitle,
				RecordingArtists: []string{"Artist"}, RecordingLengthMS: matchingLayoutRecheckDuration(200000),
				ReleaseLengthMS: matchingLayoutRecheckDuration(200000),
			},
		},
	}
}

func matchingLayoutRecheckDuration(value int64) *int64 { return &value }

func matchingLayoutRecheckCoordinates(
	release catalogdb.MatchingRelease, assignments []MatchingLayoutAssignment,
) map[string][2]int {
	tracks := make(map[uuid.UUID]catalogdb.MatchingReleaseTrack, len(release.Tracks))
	for _, track := range release.Tracks {
		tracks[track.ID] = track
	}
	coordinates := make(map[string][2]int, len(assignments))
	for _, assignment := range assignments {
		track := tracks[assignment.ProviderTrackID]
		coordinates[assignment.FileMemberID.String()] = [2]int{track.Medium, track.Position}
	}
	return coordinates
}
