package api

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

func TestLibraryMusicBrainzIssueResponses(t *testing.T) {
	issue := &persistence.MusicBrainzLookupIssue{Status: "replacement_pending", ReplacementMBID: "replacement", ObservedAt: time.Unix(1, 0).UTC()}
	for _, value := range []any{
		libraryArtistDetailsResponse{LibraryArtistDetails: service.LibraryArtistDetails{}, MusicBrainzIssue: libraryMusicBrainzIssue(issue)},
		libraryRecordingMetadataGetResponse{MusicBrainzIssue: libraryMusicBrainzIssue(issue)},
	} {
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		for _, expected := range []string{`"musicbrainz_issue"`, `"replacement_pending"`, `"replacement_mbid":"replacement"`, `"observed_at"`} {
			if !strings.Contains(string(data), expected) {
				t.Fatalf("response %s lacks %s", data, expected)
			}
		}
	}
	track := libraryReleaseDetailResponse(service.LibraryReleaseDetail{
		Tracks: []service.LibraryReleaseTrackDetail{{RecordingMusicBrainzIssue: issue}},
	})
	if len(track.Tracks) != 1 || track.Tracks[0].RecordingMusicBrainzIssue == nil || track.Tracks[0].RecordingMusicBrainzIssue.Status != issue.Status {
		t.Fatal("recording issue missing from release track")
	}
	if libraryMusicBrainzIssue(nil) != nil {
		t.Fatal("absent issue must remain absent")
	}
}
