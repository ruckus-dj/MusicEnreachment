package musicbrainz

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestPageValidationBeforeDeliveryCommit(t *testing.T) {
	t.Parallel()
	const search = `"count":0,"offset":0,"created":"2026-01-02T03:04:05Z",`
	const browse = `"release-count":0,"release-offset":0,"releases":[]`
	const genres = `"genre-count":0,"genre-offset":0,"genres":[]`
	const failure = `"error":"upstream",`
	for _, tc := range []struct {
		name   string
		fields string
		offset int
		valid  bool
	}{
		{"release/offset", search + `"releases":[]`, 10, false},
		{"recording/offset", search + `"recordings":[]`, 10, false},
		{"release/error", failure + search + `"releases":[]`, 0, false},
		{"recording/error", failure + search + `"recordings":[]`, 0, false},
		{"artist/error", failure + search + `"artists":[]`, 0, false},
		{"group/error", failure + browse, 0, false},
		{"discography/error", failure + browse, 0, false},
		{"summary/error", failure + `"id":"` + browseReleaseID + `","title":"Album"`, 0, false},
		{"genre/error", failure + genres, 0, false},
		{"release/empty", search + `"releases":[]`, 0, true},
		{"recording/empty", search + `"recordings":[]`, 0, true},
		{"artist/empty", search + `"artists":[]`, 0, true},
		{"discography/empty", browse, 0, true},
		{"genre/empty", genres, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := "{" + tc.fields + "}"
			calls := 0
			transport := musicBrainzTestRoundTripper(func(*http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}},
					Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			p, err := NewProvider(ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: transport}})
			if err != nil {
				t.Fatal(err)
			}
			kind, _, _ := strings.Cut(tc.name, "/")
			read := func(ctx context.Context) error {
				var err error
				switch kind {
				case "release":
					_, err = p.SearchReleases(ctx, "test", tc.offset, 10)
				case "recording":
					_, err = p.SearchRecordings(ctx, "test", tc.offset, 10)
				case "artist":
					_, err = p.SearchArtists(ctx, "test", tc.offset, 10)
				case "discography":
					_, err = p.BrowseReleasesByArtist(ctx, browseReleaseID, 0, 10)
				case "group":
					_, err = p.BrowseReleasesByGroup(ctx, browseReleaseID, 0, 10)
				case "summary":
					_, err = p.ReleaseSummary(ctx, browseReleaseID)
				case "genre":
					_, err = p.GenrePage(ctx, 0, 10)
				default:
					t.Fatal(kind)
				}
				return err
			}
			j := &browseJournal{saved: make(map[string]DeliveryOutcome), attempts: make(map[string]int)}
			wantComplete, wantFail := 0, 1
			wantErr := ErrInvalidResponse
			if kind == "discography" {
				wantErr = ErrInvalidArtistBrowseResponse
			}
			if tc.valid {
				wantComplete, wantFail, wantErr = 1, 0, nil
			}
			// A fresh context models a lost ACK. Also inject an old, incorrectly
			// accepted payload to exercise validation on the replay path.
			for i := range 3 {
				if i == 2 {
					if tc.valid {
						break
					}
					for key := range j.saved {
						j.saved[key] = DeliveryOutcome{Reason: "ok", Status: 200, Attempt: 1, Payload: []byte(body)}
					}
				}
				err := read(WithDelivery(t.Context(), j, DeliveryOptions{Scope: tc.name}))
				if !errors.Is(err, wantErr) || calls != 1 || j.completes != wantComplete || j.failures != wantFail ||
					len(j.saved) != 1 || !j.at.IsZero() {
					t.Fatalf("read %d: error=%v HTTP=%d Complete=%d Fail=%d retry=%v", i, err, calls, j.completes, j.failures, j.at)
				}
			}
		})
	}
}
