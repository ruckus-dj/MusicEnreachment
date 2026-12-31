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
	const created = `"created":"2026-01-02T03:04:05Z",`
	const missing = created + `"count":1,"offset":0,`
	const pair = created + `"count":2,"offset":0,`
	const duplicate = `[{"id":"abcdef01-2345-4678-9abc-def012345678","title":"A"},{"id":"ABCDEF01-2345-4678-9ABC-DEF012345678","title":"B"}]`
	const zero = "00000000-0000-0000-0000-000000000000"
	const zeroHit = `{"id":"` + zero + `","title":"Album"}`
	const hit = `{"id":"` + browseReleaseID + `","title":"Album"}`
	const album = `"id":"` + browseReleaseID + `","title":"Album","media":[]`
	const badGroup = album + `,"release-group":{"id":"` + zero + `"}`
	const song = `"id":"` + browseTrackA + `","title":"Song"`
	const composer = `{"target-type":"artist","type":"composer","artist":{"id":"` + zero + `","name":"Composer"}}`
	const work = `{"target-type":"work","type":"performance","work":{"title":"Work","relations":[` + composer + `]}}`
	const badWork = `{"target-type":"work","type":"performance","work":{"id":"not-a-uuid","title":"Work"}}`
	mixed := func(relations string) string {
		a := strings.Replace(browseItem(browseTrackA), `"relations":[]`, `"relations":[`+relations+`]`, 1)
		return `"recording-count":2,"recording-offset":0,"recordings":[` + a + `,` + browseItem(browseTrackB) + `]`
	}
	const browse = `"release-count":0,"release-offset":0,"releases":[]`
	const genres = `"genre-count":0,"genre-offset":0,"genres":[]`
	const genre = `{"id":"` + browseReleaseID + `","name":"ambient"}`
	const artistCard = `"id":"` + browseTrackA + `","name":"Artist","sort-name":"Artist"`
	const genreZero = `{"id":"` + zero + `","name":"Rock"}`
	const noGenreID = `{"name":"Rock"}`
	const noGenreName = `{"id":"` + browseTrackB + `"}`
	browseGenres := func(entries string) string {
		return strings.Replace(browseItem(browseTrackA), `"genres":[]`, `"genres":[`+entries+`]`, 1)
	}
	const failure = `"error":"upstream",`
	for _, tc := range []struct {
		name   string
		fields string
		offset int
		valid  bool
	}{
		{"release/duplicate", pair + `"releases":` + duplicate, 0, false},
		{"recording/duplicate", pair + `"recordings":` + duplicate, 0, false},
		{"artist/duplicate", pair + `"artists":` + strings.ReplaceAll(duplicate, "title", "name"), 0, false},
		{"artist/blank", missing + `"artists":[{"id":"` + browseTrackA + `","name":" \t"}]`, 0, false},
		{"recording/blank", missing + `"recordings":[{"id":"` + browseTrackA + `","title":"\u00a0"}]`, 0, false},
		{"release/blank", missing + `"releases":[{"id":"` + browseReleaseID + `","title":" \ufeff ","disambiguation":"CD"}]`, 0, false},
		{"release/same-title", pair + `"releases":[` + hit + `,{"id":"` + browseTrackA + `","title":"Album"}]`, 0, true},
		{"picker/duplicate", pair + `"releases":` + duplicate, 0, false},
		{"picker/version", missing + `"releases":[{"id":"11111111-1111-0111-8111-111111111111","title":"A"}]`, 0, false},
		{"picker/variant", missing + `"releases":[{"id":"11111111-1111-4111-7111-111111111111","title":"A"}]`, 0, false},
		{"picker/beyond", created + `"count":1,"offset":10,"releases":[]`, 10, false},
		{"picker/empty", search + `"releases":[]`, 0, true},
		{"picker/valid", missing + `"releases":[` + hit + `]`, 0, true},
		{"discography/duplicate", `"release-count":2,"release-offset":0,"releases":` + duplicate, 0, true},
		{"lookup/zero-genre", song + `,"releases":[],"genres":[` + genreZero + `]`, 0, false},
		{"album/missing-genre-id", album + `,"genres":[` + genre + `,` + noGenreID + `]`, 0, false},
		{"album/null-label-entry", album + `,"label-info":[null]`, 0, false},
		{"album/catalog-only", album + `,"label-info":[{"catalog-number":"ABC","label":null}],"genres":null`, 0, true},
		{"artist-card/missing-genre-name", artistCard + `,"genres":[` + noGenreName + `]`, 0, false},
		{"artist-card/blank-genre-name", artistCard + `,"genres":[{"id":"` + browseTrackB + `","name":"  "}]`, 0, false},
		{"artist-card/empty-genres", artistCard + `,"genres":[]`, 0, true},
		{"artist/sparse-genres", missing + `"artists":[{` + artistCard + `,"genres":[` + noGenreID + `]}]`, 0, true},
		{"browse/malformed-genre-id", `"recording-count":1,"recording-offset":0,"recordings":[` + browseGenres(`{"id":"invalid","name":"Rock"}`) + `]`, 0, false},
		{"mixed/missing-genre-id", `"recording-count":2,"recording-offset":0,"recordings":[` + browseGenres(noGenreID) + `,` + browseItem(browseTrackB) + `]`, 0, true},
		{"mixed/zero-after-bad-genre", `"recording-count":2,"recording-offset":0,"recordings":[` + browseGenres(noGenreID+","+genreZero) + `,` + browseItem(browseTrackB) + `]`, 0, false},
		{"genre/zero-id", `"genre-count":1,"genre-offset":0,"genres":[` + genreZero + `]`, 0, false},
		{"genre/repeated-id", `"genre-count":2,"genre-offset":0,"genres":[` + genre + `,` + genre + `]`, 0, false},
		{"album/zero-group", badGroup, 0, false},
		{"album/group-no-id", album + `,"release-group":{"primary-type":"Album"}`, 0, true},
		{"album/group-null-id", album + `,"release-group":{"id":null}`, 0, true},
		{"summary/zero-group", badGroup, 0, false},
		{"release/zero-group", missing + `"releases":[{` + badGroup + `}]`, 0, false},
		{"discography/zero-group", `"release-count":1,"release-offset":0,"releases":[{` + badGroup + `}]`, 0, false},
		{"recording/zero-group", missing + `"recordings":[{` + song + `,"releases":[{` + badGroup + `}]}]`, 0, false},
		{"lookup/zero-work", song + `,"releases":[],"relations":[{"target-type":"work","type":"performance","work":{"id":"` + zero + `","title":"Work"}}]`, 0, false},
		{"lookup/zero-composer", song + `,"releases":[],"relations":[` + work + `]`, 0, false},
		{"mixed/invalid-work", mixed(badWork), 0, true},
		{"mixed/invalid-work-then-zero", mixed(badWork + "," + work), 0, false},
		{"browse/zero-composer", `"recording-count":1,"recording-offset":0,"recordings":[` + strings.Replace(browseItem(browseTrackA), `"relations":[]`, `"relations":[`+work+`]`, 1) + `]`, 0, false},
		{"album/zero-embedded-artist", `"id":"` + browseReleaseID + `","title":"Album","media":[{"track-count":1,"track-offset":0,"tracks":[{"id":"` + browseTrackB + `","number":"1","position":1,"title":"Song","recording":{` + song + `,"relations":[` + composer + `]}}]}]`, 0, false},
		{"release/zero", missing + `"releases":[` + zeroHit + `]`, 0, false},
		{"release/zero-recording", missing + `"releases":[{"id":"` + browseReleaseID + `","title":"Album","media":[{"tracks":[{"recording":{"id":"` + zero + `"}}]}]}]`, 0, false},
		{"release/zero-credit", missing + `"releases":[{"id":"` + browseReleaseID + `","title":"Album","artist-credit":[{"artist":{"id":"` + zero + `"}}]}]`, 0, false},
		{"artist/zero", missing + `"artists":[{"id":"` + zero + `","name":"Artist"}]`, 0, false},
		{"recording/zero", missing + `"recordings":[` + zeroHit + `]`, 0, false},
		{"recording/zero-release", missing + `"recordings":[{"id":"` + browseTrackA + `","title":"Song","releases":[` + zeroHit + `]}]`, 0, false},
		{"lookup/zero-release", `"id":"` + browseTrackA + `","title":"Song","releases":[` + zeroHit + `]`, 0, false},
		{"lookup/release-id-only", `"id":"` + browseTrackA + `","title":"Song","releases":[{"id":"` + browseReleaseID + `"}]`, 0, true},
		{"discography/zero", `"release-count":1,"release-offset":0,"releases":[` + zeroHit + `]`, 0, false},
		{"group/zero", `"release-count":1,"release-offset":0,"releases":[{"id":"` + zero + `","title":"Album","release-group":{"id":"` + browseReleaseID + `"}}]`, 0, false},
		{"browse/zero", `"recording-count":1,"recording-offset":0,"recordings":[` + browseItem(zero) + `]`, 0, false},
		{"release/missing", missing + `"releases":[]`, 0, false},
		{"recording/missing", missing + `"recordings":[]`, 0, false},
		{"artist/missing", missing + `"artists":[]`, 0, false},
		{"discography/missing", `"release-count":1,"release-offset":0,"releases":[]`, 0, false},
		{"group/missing", `"release-count":1,"release-offset":0,"releases":[]`, 0, false},
		{"recording/interior", created + `"count":11,"offset":10,"recordings":[]`, 10, false},
		{"artist/end", created + `"count":10,"offset":10,"artists":[]`, 10, true},
		{"release/beyond", created + `"count":1,"offset":10,"releases":[]`, 10, true},
		{"release/short", created + `"count":20,"offset":10,"releases":[` + hit + `]`, 10, false},
		{"release/final", created + `"count":11,"offset":10,"releases":[` + hit + `]`, 10, true},
		{"recording/short", created + `"count":10001,"offset":9990,"recordings":[` + hit + `]`, 9990, false},
		{"artist/short", created + `"count":2,"offset":0,"artists":[{"id":"` + browseReleaseID + `","name":"Artist"}]`, 0, false},
		{"discography/short", `"release-count":20,"release-offset":0,"releases":[` + hit + `]`, 0, true},
		{"release/past-total", created + `"count":11,"offset":10,"releases":[` + hit + `,` + hit + `]`, 10, false},
		{"release/over-limit", created + `"count":11,"offset":0,"releases":[` + strings.Repeat(hit+",", 10) + hit + `]`, 0, false},
		{"release/offset", search + `"releases":[]`, 10, false},
		{"recording/offset", search + `"recordings":[]`, 10, false},
		{"release/error", failure + search + `"releases":[]`, 0, false},
		{"recording/error", failure + search + `"recordings":[]`, 0, false},
		{"artist/error", failure + search + `"artists":[]`, 0, false},
		{"group/error", failure + browse, 0, false},
		{"discography/error", failure + browse, 0, false},
		{"summary/error", failure + `"id":"` + browseReleaseID + `","title":"Album"`, 0, false},
		{"genre/error", failure + genres, 0, false},
		{"genre/missing", `"genre-count":1,"genre-offset":0,"genres":[]`, 0, false},
		{"genre/short-interior", `"genre-count":21,"genre-offset":10,"genres":[` + genre + `]`, 10, false},
		{"genre/beyond", `"genre-count":9,"genre-offset":10,"genres":[]`, 10, false},
		{"genre/past-total", `"genre-count":10,"genre-offset":10,"genres":[` + genre + `]`, 10, false},
		{"genre/over-limit", `"genre-count":11,"genre-offset":0,"genres":[` + strings.Repeat(genre+",", 10) + genre + `]`, 0, false},
		{"genre/end", `"genre-count":10,"genre-offset":10,"genres":[]`, 10, true},
		{"genre/final", `"genre-count":11,"genre-offset":10,"genres":[` + genre + `]`, 10, true},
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
				case "picker":
					_, err = p.SearchReleases(WithManualPicker(ctx, true), "test", tc.offset, 10)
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
				case "browse":
					_, err = p.BrowseRecordingsByRelease(ctx, browseReleaseID, []string{browseTrackA})
				case "mixed":
					items, readErr := p.BrowseRecordingsByRelease(ctx, browseReleaseID, []string{browseTrackA, browseTrackB})
					if tc.valid && (len(items) != 1 || string(items[browseTrackB].Raw) != browseItem(browseTrackB) || items[browseTrackB].Index != 1) {
						t.Fatalf("expected only the intact second recording, got %v, err=%v", items, readErr)
					}
					return readErr
				case "artist-card":
					_, err = p.LookupArtist(ctx, browseTrackA)
				case "album":
					_, err = p.LookupRelease(ctx, browseReleaseID)
				case "lookup":
					_, err = p.LookupRecording(ctx, browseTrackA)
				case "summary":
					_, err = p.ReleaseSummary(ctx, browseReleaseID)
				case "genre":
					_, err = p.GenrePage(ctx, tc.offset, 10)
				default:
					t.Fatal(kind)
				}
				return err
			}
			if kind == "artist-card" {
				if _, err := ProjectAcceptedLookup("artist", browseTrackA, []byte(body)); (err == nil) != tc.valid {
					t.Fatalf("cached artist: %v", err)
				}
			}
			if kind == "album" {
				if _, err := ProjectAcceptedLookup("release", browseReleaseID, []byte(body)); (err == nil) != tc.valid {
					t.Fatalf("cached release: %v", err)
				}
			}
			if kind == "lookup" {
				if _, err := ProjectAcceptedLookup("recording", browseTrackA, []byte(body)); (err == nil) != tc.valid {
					t.Fatalf("cached recording: %v", err)
				}
			}
			if kind == "artist" {
				if err := ValidateArtistSearchPayload([]byte(body), tc.offset, 10); (err == nil) != tc.valid {
					t.Fatalf("saved artist page: %v", err)
				}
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
				if i == 0 && !tc.valid {
					for _, outcome := range j.saved {
						if outcome.Status != 200 || outcome.Attempt != 1 || len(outcome.Payload) != 0 {
							t.Fatalf("invalid delivery failure: %+v", outcome)
						}
					}
				}
				if !errors.Is(err, wantErr) || calls != 1 || j.completes != wantComplete || j.failures != wantFail ||
					len(j.saved) != 1 || !j.at.IsZero() {
					t.Fatalf("read %d: error=%v HTTP=%d Complete=%d Fail=%d retry=%v", i, err, calls, j.completes, j.failures, j.at)
				}
			}
		})
	}
	t.Run("saved zero replacement", func(t *testing.T) {
		outcome := DeliveryOutcome{Reason: "replacement", Replacement: zero}
		if err := outcome.failure("/recording/"+browseTrackA, 1); !errors.Is(err, ErrInvalidResponse) {
			t.Fatalf("invalid replacement accepted: %v", err)
		}
	})
}
