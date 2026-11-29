package service

import (
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestFirstPublicationArtistIdentityTokensUseTheirOwnScope(t *testing.T) {
	albumArtist := uuid.MustParse("e8edd579-ea92-4f97-b669-9daf0e3e9993")
	trackArtist := uuid.MustParse("ed66dc34-d315-4ff2-857b-2a480a03cf4d")
	albumMBID := "db59b53e-9636-4d34-9b50-989eea608653"
	trackMBID := "0ea25f6b-a963-4b95-a45a-bfd6dedb38ea"
	snapshot := &persistence.LibraryFirstPublicationContext{
		ReleasePrimaryCredits:  []librarymetadata.ArtistCredit{{ArtistID: albumArtist.String(), ArtistName: "Album Artist", MBID: &albumMBID}},
		PositionPrimaryCredits: []librarymetadata.ArtistCredit{{ArtistID: trackArtist.String(), ArtistName: "Track Artist", MBID: &trackMBID}},
	}
	for token, want := range map[string]string{
		"ARTIST_ID":              albumArtist.String(),
		"ALBUM_ARTIST_ID":        albumArtist.String(),
		"ALBUM_ARTIST_MBID":      albumMBID,
		"ALBUM_ARTIST_MBID_PART": albumMBID[:8],
		"TRACK_ARTIST_ID":        trackArtist.String(),
		"TRACK_ARTIST_MBID":      trackMBID,
		"TRACK_ARTIST_MBID_PART": trackMBID[:8],
	} {
		resolved, ok := firstPublicationPrimaryArtistToken(snapshot, token)
		if !ok || !resolved.Present || resolved.Err != nil || resolved.Value != want {
			t.Errorf("%s = %+v, want %s", token, resolved, want)
		}
	}
}
