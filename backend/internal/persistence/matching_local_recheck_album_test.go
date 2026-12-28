package persistence

import (
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

func TestReviewedDiscNumber(t *testing.T) {
	live := map[string]string{"DISC_NUMBER": "1", "TRACK_NUMBER": "1", "TRACK_NAME": "Song"}
	tags := map[string][]string{"DISCNUMBER": {"2"}}
	old := reviewedPathTokens(live, tags, nil)
	if !maps.Equal(old, map[string]string{"DISC_NUMBER": "2", "TRACK_NUMBER": "1", "TRACK_NAME": "Song"}) || live["DISC_NUMBER"] != "1" {
		t.Fatalf("previous tokens = %v, live = %v", old, live)
	}
	if protected := reviewedPathTokens(live, tags, []string{"DISCNUMBER"}); !maps.Equal(protected, live) {
		t.Fatalf("protected disc changed: %v", protected)
	}
}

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
	first.MetadataProviderID, first.MetadataReleaseID, first.MetadataTrackID = localProviderID, uuid.New(), uuid.New()
	first.providerFacts = &firstPublicationProviderFacts{
		TrackNumber: firstPublicationIntPointer(1), LocalRecordingID: uuid.New(),
		PairRecording: &CatalogMatchRecording{Namespace: "local", ID: uuid.New()},
	}
	current := &LibraryPublicationCurrent{Record: TrackPublication{RelativePath: "Album/Track.flac"}}
	first.Library.Current = current
	lossless := true
	current.Audio.Facts = PersistedAudioFacts{Codec: "flac", Lossless: &lossless, Container: publication.AudioContainerFLAC}
	current.Metadata.Tags = maps.Clone(projection.Tags)
	current.Metadata.Tags["LYRICS"] = []string{"preserved"}
	const template = "{ALBUM_NAME}/{TRACK_NAME}.{EXT}"
	project := func() (PublicationProviderTagInput, map[string][]string) {
		t.Helper()
		input, desired, err := LocalReviewTagInput(first, template)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(desired["LYRICS"], current.Metadata.Tags["LYRICS"]) {
			t.Fatal("catalog changed lyrics")
		}
		return input, desired
	}
	initial, _ := project()
	if initial.MetadataSource != first.metadataSource() || len(initial.Patch) != 0 || initial.Refresh.TargetRelativePath != current.Record.RelativePath {
		t.Fatal("unchanged Local requires rewrite")
	}
	first.Metadata.Position.Revision++
	revised, _ := project()
	if revised.AuthorityRevision == initial.AuthorityRevision {
		t.Fatal("stale revision accepted")
	}
	first.providerFacts.BoundRecordingID = first.providerFacts.PairRecording.ID
	first.providerFacts.RecordingBound = true
	bound, _ := project()
	first.providerFacts.RecordingBound = false
	first.providerFacts.PairRecording.ID = uuid.New()
	unbound, _ := project()
	first.providerFacts.PairRecording.ID = uuid.New()
	other, _ := project()
	if bound.AuthorityRevision == unbound.AuthorityRevision || unbound.AuthorityRevision == other.AuthorityRevision {
		t.Fatal("unchanged tags concealed a change of recording authority")
	}
	current.Metadata.Tags["BARCODE"] = []string{"old"}
	current.Metadata.Tags["MUSICBRAINZ_ALBUMID"] = []string{uuid.NewString()}
	current.Metadata.Tags["X-USER"] = []string{"keep"}
	first.Tags.Release.CatalogNumbers = []string{"LOCAL-1"}
	first.Tags.Release.Title = "Changed"
	first.TemplateTokens["ALBUM_NAME"] = "Changed"
	first.TemplateTokens["TRACK_NAME"] = "Moved"
	manual := librarymetadata.ManualFieldValue(librarymetadata.StateValue, "Edited", false)
	first.FirstPositionTitle.Desired = &manual
	changed, desired := project()
	if changed.Refresh.TargetRelativePath != "Changed/Moved.flac" || !slices.Equal(desired["ALBUM"], []string{"Changed"}) ||
		!slices.Equal(desired["TITLE"], []string{"Edited"}) || len(desired["BARCODE"]) != 0 ||
		desired["MUSICBRAINZ_ALBUMID"] == nil || len(desired["MUSICBRAINZ_ALBUMID"]) != 0 ||
		!slices.Equal(desired["CATALOGNUMBER"], []string{"LOCAL-1"}) || !slices.Equal(desired["X-USER"], []string{"keep"}) {
		t.Fatalf("Local rewrite = %+v", changed)
	}
	clearTitle := librarymetadata.ManualFieldValue(librarymetadata.StateExplicitEmpty, nil, false)
	first.FirstPositionTitle.Desired = &clearTitle
	cleared, desired := project()
	if len(desired["TITLE"]) != 0 || cleared.Patch["TITLE"] == nil {
		t.Fatal("explicit title clear lost")
	}
	current.Metadata.Tags = desired
	current.Record.RelativePath = changed.Refresh.TargetRelativePath
	repeat, _ := project()
	if len(repeat.Patch) != 0 {
		t.Fatal("repeat rewrites tags")
	}
	first.providerFacts.TrackNumber = nil
	if _, _, err := LocalReviewTagInput(first, template); !errors.Is(err, ErrLocalOutputUnconfirmed) {
		t.Fatalf("missing Local position = %v", err)
	}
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
	published := map[uuid.UUID]domain.MediaVariantID{first: a, second: b}
	if _, lost := publishedTargets(published, assignments[:1]); !slices.Equal(lost, []uuid.UUID{second}) {
		t.Fatalf("missing position: %v", lost)
	}
	collapsed := slices.Clone(assignments)
	collapsed[1].ProviderTrackID = left
	if _, lost := publishedTargets(published, collapsed); len(lost) != 2 {
		t.Fatalf("collapsed positions: %v", lost)
	}
	if targets, lost := publishedTargets(published, assignments); len(lost) != 0 || targets[first] != left || targets[second] != right {
		t.Fatalf("covered positions: %v, lost %v", targets, lost)
	}
	slots := map[uuid.UUID]MatchingRecheckSlot{left: {}, right: {Medium: 1}}
	existing := map[MatchingRecheckSlot]uuid.UUID{}
	check := func(want error) {
		t.Helper()
		if err := validateMatchingAlbumCoverage(current, sources, assignments, slots, existing); !errors.Is(err, want) {
			t.Fatalf("coverage error = %v, want %v", err, want)
		}
	}
	third := domain.MediaVariantID{3}
	sources = append(sources, matchingLocalRecheckSnapshotSource{
		ReleaseTrackID: uuid.New(), MediaVariantID: third, Capture: IncomingGroupingCapture{VariantID: &third},
	})
	check(nil)
	assignments[1].FileMemberID = third
	check(ErrMatchingAlbumReview)
	assignments[1].FileMemberID = b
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

func TestPublishedAlbumDeferral(t *testing.T) {
	t.Parallel()
	failed := uuid.New()
	failure := errors.New("write failed")
	err := processPublishedAlbums(t.Context(), []uuid.UUID{uuid.New(), failed, uuid.New()}, func(id uuid.UUID) error {
		if id == failed {
			return errors.Join(ErrIncomingMatchConflict, failure)
		}
		return ErrMatchingRecordingCardsUnavailable
	})
	if PublishedEditionPending(err) || !errors.Is(err, failure) {
		t.Fatalf("waiting for Recording hid a failed album: %v", err)
	}
}

func TestPublishedProtectedTagsMatch(t *testing.T) {
	const key = "MUSICBRAINZ_ALBUMID"
	keys := []string{key}
	canonical := map[string][]string{key: {uuid.NewString()}}
	previous := map[string][]string{key: {uuid.NewString()}}
	clear := librarymetadata.FieldValue{Authority: librarymetadata.AuthorityManual, State: librarymetadata.StateExplicitEmpty}
	cleared := map[string][]string{key: {}}
	if !publishedProtectedTagsMatch(keys, nil, cleared, canonical, clear) ||
		publishedProtectedTagsMatch(keys, cleared, cleared, canonical, clear) ||
		publishedProtectedTagsMatch(keys, previous, nil, canonical, clear) ||
		publishedProtectedTagsMatch(keys, canonical, canonical, canonical, clear) ||
		publishedProtectedTagsMatch(keys, nil, canonical, canonical, clear) {
		t.Fatal("manual clear requires absence in both CURRENT and the new projection")
	}
	if publishedProtectedTagsMatch(keys, nil, nil, canonical, librarymetadata.FieldValue{}) ||
		publishedProtectedTagsMatch(keys, previous, previous, canonical, librarymetadata.FieldValue{}) {
		t.Fatal("missing or conflicting identity accepted without a manual clear")
	}
}
