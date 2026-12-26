package persistence

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
)

func TestPublicationLyricsMatchUsesProjectedTagsAndDuration(t *testing.T) {
	trackMS, recordingMS := int64(123456), int64(120001)
	facts := &firstPublicationProviderFacts{
		ReleaseTitle: domain.ReleaseTitle("Provider album", "Deluxe"), TrackTitle: "Provider track",
		TrackLengthMS: &trackMS, RecordingLengthMS: &recordingMS,
	}
	clear := librarymetadata.ManualFieldValue(librarymetadata.StateExplicitEmpty, nil, false)
	title := librarymetadata.ManualFieldValue(librarymetadata.StateValue, "Edited", true)
	snapshot := firstPublicationProviderTestContext(nil, nil)
	snapshot.Tags.Release.Title = facts.ReleaseTitle
	snapshot.Library = &LibraryPublicationContext{}
	snapshot.FirstPositionTitle = &FirstPublicationPositionTitle{Baseline: "Track"}
	snapshot.Tags.Position.Artist = []librarymetadata.ArtistCredit{
		{ArtistName: "Canonical", CreditName: "Z", JoinPhrase: " feat. "},
		{CreditName: "A", JoinPhrase: " & "},
		{CreditName: "B"},
	}
	want := lrclib.Metadata{Artist: "Z; A; B", FallbackArtist: "Z feat. A & B", Title: "Track", Album: "Provider album (Deluxe)", Duration: 123.456}
	if got := snapshot.lyricsMatch(facts); got != want {
		t.Fatalf("unmodified album lookup = %+v, want %+v", got, want)
	}
	snapshot.FirstPositionTitle.Desired = &title
	snapshot.Tags.Release.Desired.Desired["title"] = librarymetadata.ManualFieldValue(librarymetadata.StateValue, "Edited album", true)
	want.Title, want.Album = "Edited", "Edited album"
	if got := snapshot.lyricsMatch(facts); got != want {
		t.Fatalf("manual album lookup = %+v, want %+v", got, want)
	}
	snapshot.Tags.Release.Desired.Desired["title"] = clear
	want.Album = ""
	if got := snapshot.lyricsMatch(facts); got != want {
		t.Fatalf("projected lookup = %+v, want %+v", got, want)
	}
	facts.TrackLengthMS = nil
	snapshot.FirstPositionTitle.Desired = &clear
	snapshot.Tags.Position.Artist = nil
	if got := snapshot.lyricsMatch(facts); got != (lrclib.Metadata{Duration: 120.001}) {
		t.Fatalf("cleared tags or recording duration lost: %+v", got)
	}
	facts.RecordingLengthMS = nil
	duration := 119.25
	audio := PublicationAudioInput{LyricsMatch: snapshot.lyricsMatch(facts), AnalysedMetadata: &PublicationAnalysedMetadata{
		Tags: map[string][]string{"ARTIST": {"Original"}, "TITLE": {"Original"}, "ALBUM": {"Original"}}, DurationSeconds: &duration,
	}}
	if got := audio.LyricsLookupMetadata(); got != (lrclib.Metadata{Duration: duration}) {
		t.Fatalf("source names restored after clearing: %+v", got)
	}
	snapshot.FirstPositionTitle.Desired = &title
	snapshot.Tags.Release.Title = ""
	if got := snapshot.lyricsMatch(facts); got != (lrclib.Metadata{}) {
		t.Fatalf("invalid projection supplied lookup metadata: %+v", got)
	}
}

type lyricsTransport func(*http.Request) (*http.Response, error)

func (transport lyricsTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}

func TestPublicationLyricsCreditExactRequests(t *testing.T) {
	const title = "Живи без остатка"
	const primary, credit = "Noize MC; Монеточка", "Noize MC feat. Монеточка"
	length := int64(212589)
	snapshot := firstPublicationProviderTestContext(nil, nil)
	snapshot.Tags.Release.Title, snapshot.Tags.Position.Title = title, title
	snapshot.Tags.Position.Artist = []librarymetadata.ArtistCredit{
		{CreditName: "Noize MC", JoinPhrase: " feat. "}, {CreditName: "Монеточка"},
	}
	match := snapshot.lyricsMatch(&firstPublicationProviderFacts{RecordingLengthMS: &length})
	if match.Artist != primary || match.FallbackArtist != credit {
		t.Fatalf("artist variants = %+v", match)
	}
	for _, tc := range []struct {
		status int
		wantID int64
		calls  int
	}{
		{200, 4752851, 1},
		{404, 2751586, 2},
		{503, 0, 1},
	} {
		calls := 0
		transport := lyricsTransport(func(req *http.Request) (*http.Response, error) {
			calls++
			artist, status, id := primary, tc.status, "4752851"
			if calls == 2 {
				artist, status, id = credit, 200, "2751586"
			}
			q := req.URL.Query()
			if req.Method != "GET" || req.URL.Path != "/api/get" || len(q) != 4 || q.Get("artist_name") != artist ||
				q.Get("track_name") != title || q.Get("album_name") != title || q.Get("duration") != "212.589" {
				t.Fatalf("unexpected request %s", req.URL)
			}
			body := `{"id":` + id + `,"artistName":"` + artist + `","trackName":"Живи без остатка","albumName":"Живи без остатка","duration":213,"syncedLyrics":"[00:01.00]fixture","plainLyrics":"fixture"}`
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		client, err := lrclib.NewClient(&http.Client{Transport: transport})
		if err != nil {
			t.Fatal(err)
		}
		provider := lrclib.Provider{Load: func(ctx context.Context, query lrclib.Metadata, _ domain.CatalogMode) (lrclib.LookupResult, error) {
			if query.FallbackArtist != "" || query.ExactLookupKey() == match.ExactLookupKey() {
				t.Fatal("individual request shares the combined lookup key")
			}
			return client.Lookup(ctx, query)
		}}
		reply, err := provider.Lookup(t.Context(), match, domain.Default, domain.Synced)
		if calls != tc.calls || (err != nil) != (tc.status == 503) || reply.Track.ID != tc.wantID {
			t.Fatalf("status %d: calls=%d id=%d err=%v", tc.status, calls, reply.Track.ID, err)
		}
		if err == nil {
			selected, err := reply.Select(domain.Synced)
			if err != nil || selected.Type != domain.Synced || selected.Text != "[00:01.00]fixture" {
				t.Fatalf("synced selection: %+v, %v", selected, err)
			}
		}
	}
}
