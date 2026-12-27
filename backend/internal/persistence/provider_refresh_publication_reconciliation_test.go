package persistence

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

func TestMusicBrainzAlbumReviewBeforeDeltas(t *testing.T) {
	base := map[string]string{"ALBUM_NAME": "Latest", "TRACK_NAME": "Manual"}
	old := reviewedPathTokens(base, map[string][]string{"ALBUM": {"Published"}, "TITLE": {"Old"}}, []string{"TITLE"})
	if old["ALBUM_NAME"] != "Published" || old["TRACK_NAME"] != "Manual" || base["ALBUM_NAME"] != "Latest" {
		t.Fatalf("path before confirmation = %v, live = %v", old, base)
	}
	positions := []uuid.UUID{uuid.New(), uuid.New(), uuid.New()}
	tracks := []catalogdb.MatchingReleaseTrack{
		{ID: uuid.New(), RecordingProviderKey: "a"},
		{ID: uuid.New(), Position: 1, RecordingProviderKey: "b"},
		{ID: uuid.New(), Position: 2, RecordingProviderKey: "c"},
	}
	next := slices.Clone(tracks)
	next[0].RecordingTitle = "Edited"
	releaseID := uuid.New()
	capture := musicBrainzPublicationCapture{
		root:      ProviderSourceEntity{Kind: "release", ProviderKey: "release"},
		positions: make(map[uuid.UUID]musicBrainzPublicationBefore),
		current:   make(map[uuid.UUID][]musicBrainzAlbumCurrent),
	}
	updates := make(map[uuid.UUID]*PublicationProviderTagContext)
	for i, id := range positions {
		capture.current[releaseID] = append(capture.current[releaseID], musicBrainzAlbumCurrent{id, uuid.New()})
		capture.positions[id] = musicBrainzPublicationBefore{
			context: &PublicationProviderTagContext{
				Release: catalogdb.MatchingRelease{ProviderKey: "release", Tracks: tracks}, Position: tracks[i],
			},
		}
		updates[id] = &PublicationProviderTagContext{Release: catalogdb.MatchingRelease{ProviderKey: "release", Tracks: next}, Position: next[i]}
	}
	check := func(want string, calls int, wantIDs ...uuid.UUID) {
		t.Helper()
		var seen []uuid.UUID
		reason, ids, err := capture.albumReviewReason(releaseID, updates, func(id, generation uuid.UUID, provider *PublicationProviderTagContext) (bool, error) {
			before := capture.positions[id]
			if generation != capture.current[releaseID][len(seen)].generation || provider.Position.ID != before.context.Position.ID {
				t.Fatal("scored a different generation or track")
			}
			seen = append(seen, id)
			return id == positions[0], nil
		})
		if err != nil || reason != want || !slices.Equal(ids, wantIDs) || !slices.Equal(seen, positions[:calls]) {
			t.Fatalf("review = %q, IDs %v, scored %v, error %v", reason, ids, seen, err)
		}
	}
	check("", 0)
	// A shared recording changes only the pair whose position uses its fields.
	capture.root = ProviderSourceEntity{Kind: "recording", ProviderKey: "a"}
	check("", 1)
	first := updates[positions[0]]
	previous := capture.positions[positions[0]].context
	previous.Position.TrackTitle, first.Position.TrackTitle = "Position", "Position"
	first.Position.RecordingLengthMS = new(int64(2000))
	check("", 1)
	previous.Position.ReleaseLengthMS, first.Position.ReleaseLengthMS = new(int64(1000)), new(int64(1000))
	first.Position.RecordingArtists = []string{"Changed"}
	check("", 1)
	override := []string{"Position artist"}
	previous.Position.TrackArtists, first.Position.TrackArtists = &override, &override
	check("", 0)
	capture.root = ProviderSourceEntity{Kind: "artist", ProviderKey: "artist"}
	previous.Position.ScoringCredits = []domain.ArtistCredit{{Name: "Alias", EmbeddedName: "Before"}}
	first.Position.ScoringCredits = []domain.ArtistCredit{{Name: "Alias", EmbeddedName: "After"}}
	check("", 1)
	first.Position.ScoringCredits = previous.Position.ScoringCredits
	first.Digest = "metadata only"
	check("", 0)
	previous.Position, first.Position = tracks[0], next[0]
	capture.root = ProviderSourceEntity{Kind: "release", ProviderKey: "release"}
	// A pending projection after acceptance cannot authorize a sibling delta.
	second := updates[positions[1]]
	updates[positions[1]] = nil
	check("assignment_unconfirmed", 0, positions[1])
	updates[positions[1]] = second
	next[0].RecordingProviderKey = "replacement"
	updates[positions[0]].Position = next[0]
	check("assignment_unconfirmed", 3, positions[1:]...)
	delete(updates, positions[2])
	check("track_missing", 2, positions[1:]...)
	delete(updates, positions[1])
	check("track_missing", 1, positions[1:]...)
	// A pending graph or binding conflict before acceptance left no projection
	// to compare, but both CURRENTs still belong to the album.
	delete(capture.positions, positions[1])
	delete(capture.positions, positions[2])
	check("assignment_unconfirmed", 1, positions[1:]...)
}

func TestMusicBrainzProjectionRejectsInvalidPath(t *testing.T) {
	after := publicationTagProjectionFixture()
	after.Release.Fields = json.RawMessage(`{"barcode":"12345"}`)
	after.Release.FieldEvidence["barcode"] = catalogdb.FieldEvidence{}
	current := map[string][]string{
		"CATALOGNUMBER": {"LOCAL-1"}, "LABEL": {"Manual"}, "BARCODE": {},
		"PERFORMER:DRUMS": {"Manual drummer"}, "X-USER": {"keep"}, "LYRICS": {"keep"},
	}
	base := map[string]string{"ALBUM_NAME": "Album", "TRACK_NAME": "Song"}
	before := musicBrainzPublicationBefore{
		context: &after, extension: "flac", tags: current, base: base, pathTokens: base,
		protected: []string{"LABEL", "BARCODE", "MUSICBRAINZ_PERFORMERID"},
	}
	project := func() *PublicationMusicBrainzDelta {
		t.Helper()
		delta, err := musicBrainzProjectionDelta(ProviderSource{}, "{ALBUM_NAME}/{TRACK_NAME}.{EXT}", before, &after)
		if err != nil {
			t.Fatal(err)
		}
		return delta
	}
	if delta := project(); delta != nil {
		t.Fatalf("partial refresh cleared omitted fields or changed manual tags: %+v", delta)
	}
	before.catalogSwitch = true
	delta := project()
	if delta == nil || !delta.CatalogSwitch || len(delta.AfterTags) != 1 ||
		!slices.Equal(delta.BeforeTags["CATALOGNUMBER"], []string{"LOCAL-1"}) ||
		delta.AfterTags["CATALOGNUMBER"] == nil || len(delta.AfterTags["CATALOGNUMBER"]) != 0 {
		t.Fatalf("Local to MusicBrainz without label-info: %+v", delta)
	}
	live, err := BuildMusicBrainzReconciliationProjection(after, current, delta.CatalogSwitch)
	if err != nil {
		t.Fatal(err)
	}
	patch := currentProviderRefreshPatch(*delta, live.Tags, current, before.protected)
	desired, err := publication.ApplyProviderTagPatch(current, patch, before.protected)
	if err != nil || desired["CATALOGNUMBER"] == nil || len(desired["CATALOGNUMBER"]) != 0 ||
		!slices.Equal(current["CATALOGNUMBER"], []string{"LOCAL-1"}) {
		t.Fatalf("replanned switch = %v, CURRENT = %v, err = %v", desired, current, err)
	}
	before.tags = desired
	if repeat := project(); repeat != nil {
		t.Fatalf("repeat rewrites tags: %+v", repeat)
	}

	valid := map[string]string{"TRACK_NUMBER": "1"}
	invalid := map[string]string{"TRACK_NUMBER": "A1"}
	for _, pair := range [][2]map[string]string{{invalid, valid}, {valid, invalid}, {invalid, invalid}} {
		before := musicBrainzPublicationBefore{context: &after, extension: "flac", protected: []string{"TRACKNUMBER"},
			pathTokens: pair[0], base: pair[1]}
		delta, err := musicBrainzProjectionDelta(ProviderSource{}, publication.DefaultTemplate, before, &after)
		if delta != nil || !errors.Is(err, ErrPublicationAdmissionConflict) || !errors.Is(err, publication.ErrInvalidValue) {
			t.Fatalf("paths %v: delta=%v, err=%v", pair, delta, err)
		}
	}
}
