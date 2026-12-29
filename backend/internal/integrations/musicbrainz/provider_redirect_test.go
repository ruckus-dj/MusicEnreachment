package musicbrainz_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
)

type redirectRoundTripper func(*http.Request) (*http.Response, error)

func (f redirectRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSearchPreservesMixedNilMBIDResults(t *testing.T) {
	provider, err := musicbrainz.NewProvider(musicbrainz.ProviderOptions{
		BaseURL: "https://example.test",
		HTTPClient: &http.Client{Transport: redirectRoundTripper(func(req *http.Request) (*http.Response, error) {
			body := `{"count":2,"offset":0,"created":"2020-01-01T00:00:00Z","releases":[{"id":"00000000-0000-0000-0000-000000000000","title":"Zero"},{"id":"11111111-1111-4111-8111-111111111111","title":"Valid"}]}`
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
		})},
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := provider.SearchReleases(t.Context(), "test", 0, 25)
	if err != nil || len(result.Items) != 2 || result.Items[0].ID != "00000000-0000-0000-0000-000000000000" {
		t.Fatalf("mixed search results = %+v, %v", result, err)
	}
}

func TestDirectLookupRejectsNilMBIDBeforeDispatch(t *testing.T) {
	provider, err := musicbrainz.NewProvider(musicbrainz.ProviderOptions{
		BaseURL: "https://example.test",
		HTTPClient: &http.Client{Transport: redirectRoundTripper(func(*http.Request) (*http.Response, error) {
			t.Error("zero MBID was sent to MusicBrainz")
			return nil, errors.New("unexpected request")
		})},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range []struct {
		kind   string
		lookup func(context.Context, string) (musicbrainz.LookupResult, error)
	}{
		{"artist", provider.LookupArtist},
		{"release", provider.LookupRelease},
		{"recording", provider.LookupRecording},
	} {
		t.Run(entry.kind, func(t *testing.T) {
			if _, err := entry.lookup(t.Context(), "00000000-0000-0000-0000-000000000000"); err == nil {
				t.Fatal("lookup accepted a zero MBID")
			}
		})
	}
}

func TestDirectLookupStatusAndReplacement(t *testing.T) {
	const from = "11111111-1111-4111-8111-111111111111"
	const to = "22222222-2222-4222-8222-222222222222"
	// All three lookups share lookupStatus. Exercise its invalid redirect rules
	// once, and check kind routing and body validation on every entry point.
	type lookupCase struct {
		name                 string
		status               int
		location, body, want string
	}
	for _, kind := range []string{"artist", "release", "recording"} {
		cases := []lookupCase{
			{"absolute", 301, "https://example.test/prefix/ws/2/" + kind + "/" + to + "?fmt=json", "", "replacement"},
			{"relative", 301, to, "", "replacement"},
			{"not found", 404, "", "", "notfound"},
			{"server error", 503, "", "", "temporary"},
			{"body mismatch", 200, "", `{"id":"` + to + `","name":"Name","sort-name":"Name","title":"Title","media":[],"releases":[]}`, "invalid"},
		}
		if kind == "artist" {
			cases = append(cases, []lookupCase{
				{"temporary redirect", 302, "/prefix/ws/2/" + kind + "/" + to, "", "invalid"},
				{"foreign host", 301, "https://evil.test/prefix/ws/2/" + kind + "/" + to, "", "invalid"},
				{"foreign scheme", 301, "http://example.test/prefix/ws/2/" + kind + "/" + to, "", "invalid"},
				{"userinfo", 301, "https://x@example.test/prefix/ws/2/" + kind + "/" + to, "", "invalid"},
				{"fragment", 301, "/prefix/ws/2/" + kind + "/" + to + "#", "", "invalid"},
				{"wrong kind", 301, "/prefix/ws/2/wrong/" + to, "", "invalid"},
				{"wrong prefix", 301, "/ws/2/" + kind + "/" + to, "", "invalid"},
				{"extra path", 301, "/prefix/ws/2/" + kind + "/" + to + "/extra", "", "invalid"},
				{"bad id", 301, "/prefix/ws/2/" + kind + "/bad", "", "invalid"},
				{"self redirect", 301, "/prefix/ws/2/" + kind + "/" + strings.ToUpper(from), "", "invalid"},
				{"nil MBID", 301, "/prefix/ws/2/" + kind + "/00000000-0000-0000-0000-000000000000", "", "invalid"},
			}...)
		}
		for _, tc := range cases {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					calls := 0
					transport := redirectRoundTripper(func(req *http.Request) (*http.Response, error) {
						calls++
						h := http.Header{"Content-Type": []string{"application/json"}}
						if tc.location != "" {
							h.Set("Location", tc.location)
						}
						return &http.Response{StatusCode: tc.status, Header: h, Body: io.NopCloser(strings.NewReader(tc.body)), Request: req}, nil
					})
					p, err := musicbrainz.NewProvider(musicbrainz.ProviderOptions{BaseURL: "https://example.test/prefix", HTTPClient: &http.Client{Transport: transport}})
					if err != nil {
						t.Fatal(err)
					}
					switch kind {
					case "artist":
						_, err = p.LookupArtist(context.Background(), from)
					case "release":
						_, err = p.LookupRelease(context.Background(), from)
					case "recording":
						_, err = p.LookupRecording(context.Background(), from)
					}
					if calls != 1 {
						t.Fatalf("got %d requests, want one", calls)
					}
					var replacement *musicbrainz.EntityReplacementError
					switch tc.want {
					case "replacement":
						if !errors.As(err, &replacement) || replacement.Kind != kind || replacement.FromMBID != from || replacement.ToMBID != to {
							t.Fatalf("replacement: %v", err)
						}
					case "notfound":
						if !errors.Is(err, musicbrainz.ErrEntityNotFound) {
							t.Fatalf("not found: %v", err)
						}
					case "temporary":
						if !errors.Is(err, musicbrainz.ErrTemporarilyUnavailable) {
							t.Fatalf("temporary: %v", err)
						}
					case "invalid":
						if err == nil || errors.As(err, &replacement) || errors.Is(err, musicbrainz.ErrEntityNotFound) || errors.Is(err, musicbrainz.ErrTemporarilyUnavailable) {
							t.Fatalf("invalid: %v", err)
						}
					}
				})
			})
		}
	}
}

func TestIndependentDirectLookupAfterServerError(t *testing.T) {
	const from = "11111111-1111-4111-8111-111111111111"
	const to = "22222222-2222-4222-8222-222222222222"
	for _, tc := range []struct {
		name    string
		status  int
		prewire bool
	}{
		{name: "not found", status: 404},
		{name: "replacement", status: 301},
		{name: "prewire error", prewire: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				stop := errors.New("prewire stopped")
				transport := redirectRoundTripper(func(req *http.Request) (*http.Response, error) {
					calls++
					status := 503
					h := make(http.Header)
					if calls > 1 {
						status = tc.status
						h.Set("Location", "/ws/2/artist/"+to)
					}
					return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader("{}")), Request: req}, nil
				})
				p, err := musicbrainz.NewProvider(musicbrainz.ProviderOptions{BaseURL: "https://example.test", HTTPClient: &http.Client{Transport: transport}})
				if err != nil {
					t.Fatal(err)
				}
				ctx := context.Background()
				if tc.prewire {
					ctx = musicbrainz.WithPreWireCheck(ctx, func(context.Context) error {
						if calls > 0 {
							return stop
						}
						return nil
					})
				}
				_, err = p.LookupArtist(ctx, from)
				if !errors.Is(err, musicbrainz.ErrTemporarilyUnavailable) || calls != 1 {
					t.Fatalf("first lookup calls=%d: %v", calls, err)
				}
				_, err = p.LookupArtist(ctx, from)
				switch tc.name {
				case "not found":
					if !errors.Is(err, musicbrainz.ErrEntityNotFound) || calls != 2 {
						t.Fatalf("calls %d: %v", calls, err)
					}
				case "replacement":
					var replacement *musicbrainz.EntityReplacementError
					if !errors.As(err, &replacement) || replacement.ToMBID != to || calls != 2 {
						t.Fatalf("calls %d: %v", calls, err)
					}
				case "prewire error":
					if !errors.Is(err, stop) || calls != 1 {
						t.Fatalf("calls %d: %v", calls, err)
					}
				}
			})
		})
	}
}

func TestDirectLookupReplacementOriginPorts(t *testing.T) {
	const from = "11111111-1111-4111-8111-111111111111"
	const to = "22222222-2222-4222-8222-222222222222"
	for _, tc := range []struct {
		name, base, location string
		valid                bool
	}{
		{"http default port", "http://example.test", "http://example.test:80/ws/2/artist/" + to, true},
		{"https default port", "https://example.test", "https://example.test:443/ws/2/artist/" + to, true},
		{"different port", "http://example.test", "http://example.test:81/ws/2/artist/" + to, false},
		{"different scheme", "http://example.test", "https://example.test/ws/2/artist/" + to, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transport := redirectRoundTripper(func(req *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 301, Header: http.Header{"Location": []string{tc.location}}, Body: io.NopCloser(strings.NewReader("")), Request: req}, nil
			})
			p, err := musicbrainz.NewProvider(musicbrainz.ProviderOptions{BaseURL: tc.base, HTTPClient: &http.Client{Transport: transport}})
			if err != nil {
				t.Fatal(err)
			}
			_, err = p.LookupArtist(context.Background(), from)
			var replacement *musicbrainz.EntityReplacementError
			if errors.As(err, &replacement) != tc.valid || err == nil {
				t.Fatalf("got %v, valid %t", err, tc.valid)
			}
		})
	}
}
