package persistence

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

func TestReviewedLocalOutput(t *testing.T) {
	artist := []librarymetadata.ArtistCredit{{ArtistName: "Artist"}}
	first := &LibraryFirstPublicationContext{
		MetadataEdition: "local", FirstPositionTitle: &FirstPublicationPositionTitle{Baseline: "Track"},
		Library: &LibraryPublicationContext{},
		Tags: publication.TagProjectionInput{
			Release:         publication.ReleaseTags{Artist: artist, Title: "Album"},
			Position:        publication.PositionTags{Artist: artist, Title: "Track"},
			OutputContainer: publication.AudioContainerFLAC,
		},
		TemplateTokens: map[string]string{"ALBUM_NAME": "Album", "TRACK_NAME": "Track"},
	}
	projection, err := publication.ProjectTags(first.Tags)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(PublicationCommitMetadata{Version: 1, Tags: projection.Tags})
	if err != nil {
		t.Fatal(err)
	}
	row := TrackPublication{RelativePath: "Album/Track.flac", ActualMetadata: raw,
		ActualAudio: json.RawMessage(`{"version":1,"facts":{"codec":"flac","lossless":true,"container":"flac"}}`)}
	check := func(want bool) {
		t.Helper()
		if reviewedLocalOutputMatches(first, row, "{ALBUM_NAME}/{TRACK_NAME}.{EXT}") != want {
			t.Fatalf("expected Local output match = %v", want)
		}
	}
	check(true)
	first.Tags.Release.Title = "Changed"
	check(false)
	first.Tags.Release.Title = "Album"
	first.TemplateTokens["TRACK_NAME"] = "Moved"
	check(false)
	first.TemplateTokens["TRACK_NAME"] = "Track"
	manual := librarymetadata.ManualFieldValue(librarymetadata.StateValue, "Edited", false)
	first.FirstPositionTitle.Desired = &manual
	check(false)
	setTitle := func(value string) {
		t.Helper()
		if value == "" {
			delete(projection.Tags, "TITLE")
		} else {
			projection.Tags["TITLE"] = []string{value}
		}
		row.ActualMetadata, err = json.Marshal(PublicationCommitMetadata{Version: 1, Tags: projection.Tags})
		if err != nil {
			t.Fatal(err)
		}
	}
	setTitle("Edited")
	check(true)
	clearTitle := librarymetadata.ManualFieldValue(librarymetadata.StateExplicitEmpty, nil, false)
	first.FirstPositionTitle.Desired = &clearTitle
	check(false)
	setTitle("")
	check(true)
	row.ActualAudio = nil
	check(false)
}

func TestMatchingAlbumPrefersMusicBrainz(t *testing.T) {
	t.Parallel()

	local := CatalogPolicy{Enabled: true, Priority: 20}
	for _, tc := range []struct {
		enabled  bool
		priority int
		want     bool
	}{
		{true, 10, true},
		{true, 20, true},
		{true, 30, false},
		{false, 10, false},
	} {
		mb := CatalogPolicy{Enabled: tc.enabled, Priority: tc.priority}
		if matchingAlbumPrefersMusicBrainz(mb, local) != tc.want {
			t.Errorf("unexpected preference for %+v", mb)
		}
	}
}

func TestMatchingReviewTrack(t *testing.T) {
	a, b := domain.MediaVariantID{1}, domain.MediaVariantID{2}
	local, track := uuid.New(), uuid.New()
	sources := []matchingLocalRecheckSnapshotSource{
		{LocalTrackID: local, Capture: IncomingGroupingCapture{VariantID: &a}},
		{LocalTrackID: uuid.New(), Capture: IncomingGroupingCapture{VariantID: &b}},
	}
	pairs := []MatchingLayoutDecisionAssignment{
		{FileMemberID: a, ProviderTrackID: track},
		{FileMemberID: b, ProviderTrackID: track},
	}
	if matchingReviewTracks(sources, pairs[:1])[track].LocalTrackID != local || matchingReviewTracks(sources, pairs)[track].LocalTrackID != uuid.Nil {
		t.Fatal("only a unique incumbent may acquire a track binding")
	}
}

func TestMatchingAlbumCoverage(t *testing.T) {
	t.Parallel()

	first, second := uuid.New(), uuid.New()
	a, b := domain.MediaVariantID{1}, domain.MediaVariantID{2}
	current := []matchingAlbumCurrent{{PositionID: first, Source: a}, {PositionID: second, Source: b}}
	sources := []matchingLocalRecheckSnapshotSource{
		{ReleaseTrackID: first, MediaVariantID: a, Capture: IncomingGroupingCapture{VariantID: &a}},
		{ReleaseTrackID: second, MediaVariantID: b, Capture: IncomingGroupingCapture{VariantID: &b}},
	}
	left, right := uuid.New(), uuid.New()
	assignments := []MatchingLayoutDecisionAssignment{
		{FileMemberID: a, ProviderTrackID: left},
		{FileMemberID: b, ProviderTrackID: right},
	}
	slots := map[uuid.UUID]MatchingRecheckSlot{left: {}, right: {Medium: 1}}
	existing := map[MatchingRecheckSlot]uuid.UUID{}
	check := func(want error) {
		t.Helper()
		if err := validateMatchingAlbumCoverage(current, sources, assignments, slots, existing); !errors.Is(err, want) {
			t.Fatalf("coverage error = %v, want %v", err, want)
		}
	}
	check(nil)
	current[0].Manual = true
	check(ErrMatchingAlbumReview)
	existing[slots[left]] = first
	check(nil)
	current[1].Source = a
	check(ErrMatchingAlbumReview)
	current[1].Source = b
	slots[right] = slots[left]
	check(ErrMatchingAlbumReview)
	slots[right] = MatchingRecheckSlot{Position: 1}
	current = append(current, matchingAlbumCurrent{PositionID: uuid.New(), Source: b})
	check(ErrMatchingAlbumReview)
}
