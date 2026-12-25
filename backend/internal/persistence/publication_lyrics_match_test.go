package persistence

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
)

func TestPublicationLyricsMatchPreservesMusicBrainzCreditAndLength(t *testing.T) {
	trackMS, recordingMS := int64(123456), int64(120001)
	facts := firstPublicationProviderFacts{
		MusicBrainzTrackID: uuid.New(),
		ReleaseTitle:       "Release",
		TrackTitle:         "Track",
		RecordingTitle:     "Recording",
		TrackLengthMS:      &trackMS,
		RecordingLengthMS:  &recordingMS,
		PositionCredits: []librarymetadata.ArtistCredit{
			{ArtistName: "Canonical", CreditName: "Z", JoinPhrase: " feat. "},
			{ArtistName: "A", JoinPhrase: " & "},
			{CreditName: "B"},
		},
	}
	want := lrclib.Metadata{Artist: "Z; A; B", FallbackArtist: "Z feat. A & B", Title: "Track", Album: "Release", Duration: 123.456}
	if got := facts.lyricsMatch(); got != want {
		t.Fatalf("track lookup = %+v, want %+v", got, want)
	}
	facts.TrackTitle, facts.TrackLengthMS = "", nil
	want.Title, want.Duration = "Recording", 120.001
	if got := facts.lyricsMatch(); got != want {
		t.Fatalf("recording lookup = %+v, want %+v", got, want)
	}
}

type lyricsTransport func(*http.Request) (*http.Response, error)

func (transport lyricsTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}

func TestMusicBrainzLyricsCreditExactRequests(t *testing.T) {
	const title = "Живи без остатка"
	const primary, credit = "Noize MC; Монеточка", "Noize MC feat. Монеточка"
	length := int64(212589)
	facts := firstPublicationProviderFacts{
		MusicBrainzTrackID: uuid.New(), TrackTitle: title, ReleaseTitle: title,
		RecordingID: firstPublicationProviderUUID("f3df8e0c-abbb-487f-843a-32b2dfb10c48"), RecordingLengthMS: &length,
		PositionCredits: []librarymetadata.ArtistCredit{
			{CreditName: "Noize MC", JoinPhrase: " feat. "}, {CreditName: "Монеточка"},
		},
	}
	match := facts.lyricsMatch()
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
