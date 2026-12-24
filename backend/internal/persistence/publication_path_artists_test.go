package persistence

import (
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

func TestPublicationPathTokensUseEffectiveOrderedCredits(t *testing.T) {
	first, second := uuid.New(), uuid.New()
	firstMBID, secondMBID := uuid.NewString(), uuid.NewString()
	credits := []librarymetadata.ArtistCredit{
		{ArtistID: first.String(), ArtistName: "Canonical One", CreditName: "One", JoinPhrase: " feat. ", MBID: &firstMBID},
		{ArtistID: second.String(), ArtistName: "Two", JoinPhrase: " & ", MBID: &secondMBID},
		{ArtistID: first.String(), ArtistName: "Canonical One", CreditName: "One again", MBID: &firstMBID},
	}
	snapshot := LibraryFirstPublicationContext{
		Tags: publication.TagProjectionInput{
			Release:  publication.ReleaseTags{Artist: credits, ArtistCreditsResolved: true},
			Position: publication.PositionTags{Artist: credits[:1], ArtistCreditsResolved: true},
		},
		ReleasePrimaryCredits: []librarymetadata.ArtistCredit{{ArtistID: uuid.NewString(), ArtistName: "Stale"}},
	}
	tokens := snapshot.PublicationPathTokens()
	if tokens["ALBUM_ARTIST"] != "One feat. Two & One again" || tokens["TRACK_ARTIST"] != "One feat. " {
		t.Fatalf("path credits were not rendered in order: %#v", tokens)
	}
	groupID := tokens["ALBUM_ARTIST_ID"]
	if id, err := uuid.Parse(groupID); err != nil || id == uuid.Nil || id == first || id == second ||
		tokens["ALBUM_ARTIST_MBID"] != "" || tokens["ALBUM_PRIMARY_ARTIST_ID"] != "" {
		t.Fatalf("collaboration incorrectly presented as an individual artist: %#v", tokens)
	}
	if tokens["TRACK_ARTIST_ID"] != first.String() || tokens["TRACK_ARTIST_MBID"] != firstMBID {
		t.Fatalf("solo path did not retain individual identity: %#v", tokens)
	}
	snapshot.SelectedReleasePrimaryArtistID = &second
	credits[1].CreditName = "Renamed Two"
	if got := snapshot.PublicationPathTokens(); got["ALBUM_ARTIST_ID"] != groupID || got["ALBUM_PRIMARY_ARTIST_ID"] != second.String() {
		t.Fatalf("optional primary or name change altered collaboration identity: %#v", got)
	}
	credits[0], credits[1] = credits[1], credits[0]
	if got := snapshot.PublicationPathTokens()["ALBUM_ARTIST_ID"]; got == groupID {
		t.Fatal("reordered credits reused the same collaboration identity")
	}

	snapshot.SelectedReleasePrimaryArtistID = nil
	var previous string
	for _, mbid := range []string{firstMBID, secondMBID} {
		snapshot.Tags.Release.Artist = []librarymetadata.ArtistCredit{{ArtistName: "Unbound", MBID: &mbid}}
		got := snapshot.PublicationPathTokens()
		if got["ALBUM_ARTIST_MBID_PART"] != mbid[:8] || got["ALBUM_ARTIST_ID"] == previous || got["ALBUM_ARTIST_ID"] == mbid || snapshot.Tags.Release.Artist[0].ArtistID != "" {
			t.Fatalf("unbound artist path identity: %#v", got)
		}
		previous = got["ALBUM_ARTIST_ID"]
	}

	snapshot.Tags.Release.Artist = nil
	if got := snapshot.PublicationPathTokens(); got["ALBUM_ARTIST"] != "Unknown Artist" || got["ALBUM_ARTIST_ID"] == "" ||
		got["ALBUM_PRIMARY_ARTIST_ID"] != "" || snapshot.Tags.Release.Artist != nil {
		t.Fatalf("missing-credit fallback changed tag input or used stale credits: %#v", got)
	}
}
