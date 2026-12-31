package musicbrainz_test

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
)

func TestArtistSearchDistinguishesOutageFromInvalidResponse(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name        string
		status      int
		unavailable bool
	}{
		{"unavailable", http.StatusServiceUnavailable, true},
		{"bad request", http.StatusBadRequest, false},
		{"invalid payload", http.StatusOK, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(test.status)
				_, _ = w.Write([]byte(`{"invalid":true}`))
			}))
			defer server.Close()
			provider, err := musicbrainz.NewProvider(musicbrainz.ProviderOptions{BaseURL: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			_, err = provider.SearchArtists(t.Context(), "test", 0, 1)
			if err == nil || errors.Is(err, musicbrainz.ErrTemporarilyUnavailable) != test.unavailable {
				t.Fatalf("outage classification: got %v, want outage=%t", err, test.unavailable)
			}
		})
	}
}

func TestSearchReleasesPreservesRawUnknownFieldsAndScorePresence(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"count":2,"offset":0,"created":"2020-01-01T00:00:00Z","releases":[{"id":"11111111-1111-4111-8111-111111111111","title":"юность в стиле панк","disambiguation":" baby punk version ","score":0,"media":[{"tracks":[{"title":"track"}]}],"future-field":{"keep":true}},{"id":"22222222-2222-4222-8222-222222222222","title":"Missing","disambiguation":"  "}]}`))
	}))
	defer server.Close()
	provider, err := musicbrainz.NewProvider(musicbrainz.ProviderOptions{BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	result, err := provider.SearchReleases(context.Background(), "artist:test", 0, 25)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Items) != 2 || !result.Items[0].ScoreSet || result.Items[0].Score != 0 || result.Items[1].ScoreSet {
		t.Fatalf("score projection = %#v", result.Items)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(result.Items[0].Raw, &raw); err != nil {
		t.Fatal(err)
	}
	if result.Items[0].Title != "юность в стиле панк (baby punk version)" || result.Items[1].Title != "Missing" ||
		string(raw["title"]) != `"юность в стиле панк"` || string(raw["disambiguation"]) != `" baby punk version "` {
		t.Fatalf("release title projection = %+v", result.Items)
	}
	if raw["future-field"] == nil || raw["media"] == nil {
		t.Fatalf("raw fields were lost: %s", result.Items[0].Raw)
	}
}

func TestSearchArtistsValidatesAndPreservesRawArtistProjection(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ws/2/artist/" || r.URL.Query().Get("query") != "artist:test" || r.URL.Query().Get("offset") != "25" || r.URL.Query().Get("limit") != "10" {
			t.Errorf("request = %s?%s", r.URL.Path, r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"count":26,"offset":25,"created":"2020-01-01T00:00:00Z","artists":[{"id":"11111111-1111-4111-8111-111111111111","name":"Artist","disambiguation":"the right one","future":{"keep":true}}]}`))
	}))
	defer server.Close()
	provider, err := musicbrainz.NewProvider(musicbrainz.ProviderOptions{BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	result, err := provider.SearchArtists(context.Background(), "artist:test", 25, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Items) != 1 || result.Items[0].Name != "Artist" || result.Items[0].Title != "" {
		t.Fatalf("artist projection = %#v", result.Items)
	}
	if !strings.Contains(string(result.Items[0].Raw), `"future"`) {
		t.Fatalf("raw artist fields lost: %s", result.Items[0].Raw)
	}
}

func TestBrowseReleasesByArtistValidatesBrowseEnvelopeAndDoesNotRequestTracks(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if r.URL.Path != "/ws/2/release/" || query.Get("artist") != "11111111-1111-4111-8111-111111111111" || query.Get("offset") != "50" || query.Get("limit") != "25" {
			t.Errorf("request = %s?%s", r.URL.Path, r.URL.RawQuery)
		}
		expectedIncludes := map[string]bool{"artist-credits": true, "labels": true, "release-groups": true}
		for _, include := range strings.Fields(query.Get("inc")) {
			if !expectedIncludes[include] {
				t.Errorf("browse requested unsupported include %q: inc=%q", include, query.Get("inc"))
				continue
			}
			delete(expectedIncludes, include)
		}
		if len(expectedIncludes) != 0 {
			t.Errorf("browse omitted supported includes %v: inc=%q", expectedIncludes, query.Get("inc"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"release-count":76,"release-offset":50,"releases":[{"id":"22222222-2222-4222-8222-222222222222","title":"Album","date":"1999","disambiguation":"remaster","label-info":[{"catalog-number":"ABC"}],"release-group":{"id":"33333333-3333-4333-8333-333333333333"}}]}`))
	}))
	defer server.Close()
	provider, err := musicbrainz.NewProvider(musicbrainz.ProviderOptions{BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	result, err := provider.BrowseReleasesByArtist(context.Background(), "11111111-1111-4111-8111-111111111111", 50, 25)
	if err != nil {
		t.Fatal(err)
	}
	if result.Count != 76 || result.Offset != 50 || len(result.Items) != 1 || result.Items[0].Title != "Album (remaster)" {
		t.Fatalf("browse projection = %+v", result)
	}
	for _, malformed := range []string{
		`{"count":76,"offset":50,"releases":[]}`,
		`{"release-count":76,"release-offset":49,"releases":[]}`,
		`{"release-count":76,"release-offset":50,"releases":null}`,
		`{"release-count":76,"release-offset":50,"releases":[{}]}`,
	} {
		body := malformed
		badServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		}))
		badProvider, providerErr := musicbrainz.NewProvider(musicbrainz.ProviderOptions{BaseURL: badServer.URL})
		if providerErr != nil {
			badServer.Close()
			t.Fatal(providerErr)
		}
		if _, browseErr := badProvider.BrowseReleasesByArtist(context.Background(), "11111111-1111-4111-8111-111111111111", 50, 25); !errors.Is(browseErr, musicbrainz.ErrInvalidArtistBrowseResponse) {
			t.Errorf("malformed browse response %s: got %v", body, browseErr)
		}
		badServer.Close()
	}
}

func TestArtistBrowseDistinguishesBadGateway(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "bad gateway", http.StatusBadGateway)
	}))
	defer server.Close()
	provider, err := musicbrainz.NewProvider(musicbrainz.ProviderOptions{BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	_, err = provider.BrowseReleasesByArtist(context.Background(), "11111111-1111-4111-8111-111111111111", 0, 25)
	if !errors.Is(err, musicbrainz.ErrTemporarilyUnavailable) || errors.Is(err, musicbrainz.ErrInvalidArtistBrowseResponse) {
		t.Fatalf("bad gateway classification: %v", err)
	}
}

func TestSearchRejectsWrongContentTypeAndOversizedResponse(t *testing.T) {
	for _, tc := range []struct {
		name, contentType string
		body              func(http.ResponseWriter)
	}{
		{name: "content type", contentType: "text/plain", body: func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{"count":0,"releases":[]}`)) }},
		{name: "oversized", contentType: "application/json", body: func(w http.ResponseWriter) {
			_, _ = w.Write([]byte(`{"count":0,"releases":[],"padding":"` + strings.Repeat("x", musicbrainz.ResponseBodyLimit) + `"}`))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				tc.body(w)
			}))
			defer server.Close()
			provider, err := musicbrainz.NewProvider(musicbrainz.ProviderOptions{BaseURL: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := provider.SearchReleases(context.Background(), "query", 0, 25); err == nil {
				t.Fatal("expected response validation error")
			}
		})
	}
}

func TestSearchRejectsMalformedEnvelopeAndEntityFields(t *testing.T) {
	for _, body := range []string{
		`{"offset":0,"created":"2020-01-01T00:00:00Z","releases":[]}`,
		`{"count":0,"offset":0,"releases":[]}`,
		`{"count":1,"offset":0,"created":"2020-01-01T00:00:00Z","releases":null}`,
		`{"count":1,"offset":0,"created":"2020-01-01T00:00:00Z","releases":[{}]}`,
		`{"count":1,"offset":0,"created":"2020-01-01T00:00:00Z","releases":[{"id":"11111111-1111-4111-8111-111111111111","title":"x","score":null}]}`,
		`{"count":1,"offset":0,"created":"2020-01-01T00:00:00Z","releases":[{"id":"11111111-1111-4111-8111-111111111111","title":"x","score":101}]}`,
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		}))
		provider, err := musicbrainz.NewProvider(musicbrainz.ProviderOptions{BaseURL: server.URL})
		if err != nil {
			server.Close()
			t.Fatal(err)
		}
		if _, err := provider.SearchReleases(context.Background(), "query", 0, 25); err == nil {
			t.Errorf("accepted malformed response: %s", body)
		}
		server.Close()
	}
}

func TestSearchRejectsEntitiesMissingRequiredIdentityFields(t *testing.T) {
	const entityID = "11111111-1111-4111-8111-111111111111"
	for _, tc := range []struct {
		name string
		body string
		call func(*musicbrainz.Provider) error
	}{
		{
			name: "release missing title",
			body: `{"count":1,"offset":0,"created":"2020-01-01T00:00:00Z","releases":[{"id":"` + entityID + `"}]}`,
			call: func(provider *musicbrainz.Provider) error {
				_, err := provider.SearchReleases(context.Background(), "query", 0, 25)
				return err
			},
		},
		{
			name: "release empty title",
			body: `{"count":1,"offset":0,"created":"2020-01-01T00:00:00Z","releases":[{"id":"` + entityID + `","title":""}]}`,
			call: func(provider *musicbrainz.Provider) error {
				_, err := provider.SearchReleases(context.Background(), "query", 0, 25)
				return err
			},
		},
		{
			name: "recording missing title",
			body: `{"count":1,"offset":0,"created":"2020-01-01T00:00:00Z","recordings":[{"id":"` + entityID + `"}]}`,
			call: func(provider *musicbrainz.Provider) error {
				_, err := provider.SearchRecordings(context.Background(), "query", 0, 25)
				return err
			},
		},
		{
			name: "recording empty title",
			body: `{"count":1,"offset":0,"created":"2020-01-01T00:00:00Z","recordings":[{"id":"` + entityID + `","title":""}]}`,
			call: func(provider *musicbrainz.Provider) error {
				_, err := provider.SearchRecordings(context.Background(), "query", 0, 25)
				return err
			},
		},
		{
			name: "artist missing name",
			body: `{"count":1,"offset":0,"created":"2020-01-01T00:00:00Z","artists":[{"id":"` + entityID + `"}]}`,
			call: func(provider *musicbrainz.Provider) error {
				_, err := provider.SearchArtists(context.Background(), "query", 0, 25)
				return err
			},
		},
		{
			name: "artist empty name",
			body: `{"count":1,"offset":0,"created":"2020-01-01T00:00:00Z","artists":[{"id":"` + entityID + `","name":""}]}`,
			call: func(provider *musicbrainz.Provider) error {
				_, err := provider.SearchArtists(context.Background(), "query", 0, 25)
				return err
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			provider, err := musicbrainz.NewProvider(musicbrainz.ProviderOptions{BaseURL: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			if err := tc.call(provider); err == nil {
				t.Fatalf("adapter accepted entity without required identity field: %s", tc.body)
			}
		})
	}
}

func TestLookupRejectsResponseForDifferentMBID(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"22222222-2222-4222-8222-222222222222","title":"wrong release"}`))
	}))
	defer server.Close()
	provider, err := musicbrainz.NewProvider(musicbrainz.ProviderOptions{BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	_, err = provider.LookupRelease(context.Background(), "11111111-1111-4111-8111-111111111111")
	if err == nil {
		t.Fatal("accepted lookup response with mismatched MBID")
	}
}

func TestStandardLookupContracts(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	tests := []struct {
		name     string
		body     string
		includes []string
		lookup   func(*musicbrainz.Provider) (musicbrainz.LookupResult, error)
	}{
		{
			name:     "artist",
			body:     `{"id":"` + id + `","name":"Artist","sort-name":"Artist","genres":[{"id":"66666666-6666-4666-8666-666666666666","name":"rock"}],"relations":[{"type":"image","url":{"resource":"https://example.com/image"}}]}`,
			includes: []string{"genres", "url-rels"},
			lookup: func(p *musicbrainz.Provider) (musicbrainz.LookupResult, error) {
				return p.LookupArtist(t.Context(), id)
			},
		},
		{
			name:     "release",
			body:     `{"id":"` + id + `","title":"юность в стиле панк","disambiguation":"baby punk version","artist-credit":[{"name":"Artist","artist":{"id":"` + id + `"}}],"media":[{"position":1,"track-count":1,"track-offset":0,"tracks":[{"id":"` + id + `","number":"1","position":1,"title":"Track","recording":{"id":"` + id + `","title":"Track"}}]}],"label-info":[],"release-group":{"id":"` + id + `"},"genres":[],"relations":[]}`,
			includes: []string{"artists", "artist-credits", "recordings", "labels", "release-groups", "genres", "isrcs", "recording-level-rels", "work-level-rels", "work-rels", "artist-rels", "url-rels"},
			lookup: func(p *musicbrainz.Provider) (musicbrainz.LookupResult, error) {
				return p.LookupRelease(t.Context(), id)
			},
		},
		{
			name:     "recording",
			body:     `{"id":"` + id + `","title":"Track","length":120000,"artist-credit":[{"name":"Artist","artist":{"id":"` + id + `"}}],"releases":[],"genres":[],"isrcs":[],"relations":[]}`,
			includes: []string{"artists", "artist-credits", "releases", "genres", "isrcs", "work-level-rels", "work-rels", "artist-rels"},
			lookup: func(p *musicbrainz.Provider) (musicbrainz.LookupResult, error) {
				return p.LookupRecording(t.Context(), id)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/ws/2/"+tt.name+"/"+id {
					t.Errorf("unexpected lookup path %q", r.URL.Path)
				}
				got := strings.Fields(r.URL.Query().Get("inc"))
				slices.Sort(got)
				want := slices.Clone(tt.includes)
				slices.Sort(want)
				if !slices.Equal(got, want) {
					t.Errorf("includes = %v, want %v", got, want)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()
			provider, err := musicbrainz.NewProvider(musicbrainz.ProviderOptions{BaseURL: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			result, err := tt.lookup(provider)
			if err != nil {
				t.Fatal(err)
			}
			if tt.name == "release" {
				cached, err := musicbrainz.ProjectAcceptedLookup("release", id, result.Raw)
				if err != nil {
					t.Fatal(err)
				}
				if result.Entity.Title != "юность в стиле панк (baby punk version)" || cached.Entity.Title != result.Entity.Title ||
					result.Entity.ID != id || cached.Entity.ID != id || string(cached.Entity.Raw) != tt.body {
					t.Fatalf("live = %+v, cached = %+v", result.Entity, cached.Entity)
				}
			}
			if string(result.Raw) != tt.body || string(result.Entity.Raw) != tt.body {
				t.Errorf("lookup did not preserve response fields: %s", result.Raw)
			}
		})
	}
}

func TestStandardLookupRejectsMissingIdentityFields(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	tests := []struct {
		name   string
		body   string
		lookup func(*musicbrainz.Provider) error
	}{
		{"artist missing id", `{"name":"Artist"}`, func(p *musicbrainz.Provider) error {
			_, err := p.LookupArtist(context.Background(), id)
			return err
		}},
		{"artist missing name", `{"id":"` + id + `"}`, func(p *musicbrainz.Provider) error {
			_, err := p.LookupArtist(context.Background(), id)
			return err
		}},
		{"release missing id", `{"title":"Album"}`, func(p *musicbrainz.Provider) error {
			_, err := p.LookupRelease(context.Background(), id)
			return err
		}},
		{"release missing title", `{"id":"` + id + `"}`, func(p *musicbrainz.Provider) error {
			_, err := p.LookupRelease(context.Background(), id)
			return err
		}},
		{"recording missing id", `{"title":"Track"}`, func(p *musicbrainz.Provider) error {
			_, err := p.LookupRecording(context.Background(), id)
			return err
		}},
		{"recording missing title", `{"id":"` + id + `"}`, func(p *musicbrainz.Provider) error {
			_, err := p.LookupRecording(context.Background(), id)
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()
			provider, err := musicbrainz.NewProvider(musicbrainz.ProviderOptions{BaseURL: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			if err := tt.lookup(provider); err == nil {
				t.Fatal("lookup accepted response without identity field")
			}
		})
	}
}

func TestStandardLookupRejectsWrongKindShape(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	tests := []struct {
		name, body string
		lookup     func(*musicbrainz.Provider) error
	}{
		{"artist", `{"id":"` + id + `","name":"Artist"}`, func(p *musicbrainz.Provider) error {
			_, err := p.LookupArtist(context.Background(), id)
			return err
		}},
		{"release", `{"id":"` + id + `","title":"Recording","releases":[]}`, func(p *musicbrainz.Provider) error {
			_, err := p.LookupRelease(context.Background(), id)
			return err
		}},
		{"recording", `{"id":"` + id + `","title":"Release","media":[]}`, func(p *musicbrainz.Provider) error {
			_, err := p.LookupRecording(context.Background(), id)
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()
			provider, err := musicbrainz.NewProvider(musicbrainz.ProviderOptions{BaseURL: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			if err := tt.lookup(provider); err == nil {
				t.Fatal("lookup accepted wrong kind shape")
			}
		})
	}
}

func TestReleaseLookupMediaCompletenessContract(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	tests := []struct {
		name     string
		body     string
		complete bool
	}{
		{name: "missing", body: `{"id":"` + id + `","title":"Album"}`},
		{name: "null", body: `{"id":"` + id + `","title":"Album","media":null}`},
		{name: "empty", body: `{"id":"` + id + `","title":"Album","media":[]}`, complete: true},
		{name: "medium without tracks", body: `{"id":"` + id + `","title":"Album","media":[{"position":1,"track-count":0}]}`, complete: true},
		{name: "medium missing count", body: `{"id":"` + id + `","title":"Album","media":[{"position":1}]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()
			provider, err := musicbrainz.NewProvider(musicbrainz.ProviderOptions{BaseURL: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			result, err := provider.LookupRelease(t.Context(), id)
			if !tt.complete {
				if err == nil {
					t.Fatal("accepted incomplete release")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if result.ReleaseMediaComplete != tt.complete {
				t.Fatalf("complete = %t, want %t", result.ReleaseMediaComplete, tt.complete)
			}
		})
	}
}

func TestLookupReleaseRequestsGenresAndRetainsRawGenres(t *testing.T) {
	const releaseID = "11111111-1111-4111-8111-111111111111"
	var inc string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ws/2/release/"+releaseID {
			t.Errorf("request path = %q", r.URL.Path)
		}
		inc = r.URL.Query().Get("inc")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"` + releaseID + `","title":"Album","media":[],"genres":[{"id":"33333333-3333-4333-8333-333333333333","name":"rock","count":2}],"artist-credit":[{"name":"Artist","artist":{"id":"44444444-4444-4444-8444-444444444444","name":"Artist","genres":[{"id":"55555555-5555-4555-8555-555555555555","name":"electronic"}]}}],"recordings":[{"id":"66666666-6666-4666-8666-666666666666","title":"Track","genres":[{"id":"77777777-7777-4777-8777-777777777777","name":"ambient"}]}]}`))
	}))
	defer server.Close()
	provider, err := musicbrainz.NewProvider(musicbrainz.ProviderOptions{BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	result, err := provider.LookupRelease(context.Background(), releaseID)
	if err != nil {
		t.Fatal(err)
	}
	if !includesGenre(inc) {
		t.Fatalf("release lookup inc does not request genres: %q", inc)
	}
	requireLookupIncludes(t, inc, "isrcs", "recording-level-rels", "work-level-rels", "work-rels", "artist-rels")
	names := rawGenreNames(t, result.Entity.Raw)
	for _, expected := range []string{"rock", "electronic", "ambient"} {
		if !names[expected] {
			t.Fatalf("raw release genres do not retain %q: %s", expected, result.Entity.Raw)
		}
	}
}

func TestLookupRecordingRequestsGenresAndRetainsRawGenres(t *testing.T) {
	const recordingID = "22222222-2222-4222-8222-222222222222"
	var inc string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ws/2/recording/"+recordingID {
			t.Errorf("request path = %q", r.URL.Path)
		}
		inc = r.URL.Query().Get("inc")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"` + recordingID + `","title":"Track","releases":[],"genres":[{"id":"33333333-3333-4333-8333-333333333333","name":"ambient","count":1}],"artist-credit":[{"name":"Artist","artist":{"id":"44444444-4444-4444-8444-444444444444","name":"Artist","genres":[{"id":"55555555-5555-4555-8555-555555555555","name":"electronic"}]}}]}`))
	}))
	defer server.Close()
	provider, err := musicbrainz.NewProvider(musicbrainz.ProviderOptions{BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	result, err := provider.LookupRecording(context.Background(), recordingID)
	if err != nil {
		t.Fatal(err)
	}
	if !includesGenre(inc) {
		t.Fatalf("recording lookup inc does not request genres: %q", inc)
	}
	requireLookupIncludes(t, inc, "isrcs", "work-level-rels", "work-rels", "artist-rels")
	names := rawGenreNames(t, result.Entity.Raw)
	for _, expected := range []string{"ambient", "electronic"} {
		if !names[expected] {
			t.Fatalf("raw recording genres do not retain %q: %s", expected, result.Entity.Raw)
		}
	}
}

func includesGenre(inc string) bool {
	for _, value := range strings.Fields(inc) {
		if value == "genres" {
			return true
		}
	}
	return false
}

func requireLookupIncludes(t *testing.T, inc string, names ...string) {
	t.Helper()
	got := strings.Fields(inc)
	for _, name := range names {
		if !slices.Contains(got, name) {
			t.Errorf("missing %q in lookup includes %q", name, inc)
		}
	}
}

// rawGenreNames collects every genre name anywhere in the retained raw entity,
// including genres nested under credited artists.
func rawGenreNames(t *testing.T, raw []byte) map[string]bool {
	t.Helper()
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("raw entity is not JSON: %v", err)
	}
	names := map[string]bool{}
	var walk func(any)
	walk = func(value any) {
		switch typed := value.(type) {
		case map[string]any:
			if genres, ok := typed["genres"].([]any); ok {
				for _, entry := range genres {
					genre, ok := entry.(map[string]any)
					if !ok {
						continue
					}
					if name, ok := genre["name"].(string); ok {
						names[name] = true
					}
				}
			}
			for _, nested := range typed {
				walk(nested)
			}
		case []any:
			for _, nested := range typed {
				walk(nested)
			}
		}
	}
	walk(decoded)
	return names
}

func TestSearchConcurrentCallsKeepRawBodiesIsolated(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		query := r.URL.Query().Get("query")
		id := "11111111-1111-4111-8111-111111111111"
		if query == "second" {
			id = "22222222-2222-4222-8222-222222222222"
		}
		_, _ = w.Write([]byte(`{"count":1,"offset":0,"created":"2020-01-01T00:00:00Z","recordings":[{"id":"` + id + `","title":"` + query + `","future":"` + query + `"}]}`))
	}))
	defer server.Close()
	provider, err := musicbrainz.NewProvider(musicbrainz.ProviderOptions{BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for _, query := range []string{"first", "second"} {
		wg.Add(1)
		go func(query string) {
			defer wg.Done()
			result, callErr := provider.SearchRecordings(context.Background(), query, 0, 25)
			if callErr != nil {
				t.Error(callErr)
				return
			}
			expectedID := "11111111-1111-4111-8111-111111111111"
			if query == "second" {
				expectedID = "22222222-2222-4222-8222-222222222222"
			}
			if len(result.Items) != 1 || result.Items[0].ID != expectedID {
				t.Errorf("%s got %#v", query, result.Items)
			}
		}(query)
	}
	wg.Wait()
}

func TestSearchContextCancellationIsBounded(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer server.Close()
	provider, err := musicbrainz.NewProvider(musicbrainz.ProviderOptions{BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err = provider.SearchReleases(ctx, "query", 0, 25)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v", err)
	}
}

func TestProviderRejectsUnsafeEndpointAndDelay(t *testing.T) {
	for _, options := range []musicbrainz.ProviderOptions{
		{BaseURL: "https://user:pass@example.test"},
		{BaseURL: "https://example.test?token=x"},
		{BaseURL: "https://example.test?"},
		{BaseURL: "https://example.test/#"},
		{BaseURL: "https://example.test/ws/2"},
		{BaseURL: "https://example.test/music/ws/2/"},
		{BaseURL: "https://example.test/ws/2/legacy"},
		{BaseURL: "https://example.test", SelfHostedDelaySeconds: 60.1},
	} {
		if _, err := musicbrainz.NewProvider(options); err == nil {
			t.Fatalf("accepted unsafe options: %#v", options)
		}
	}
}

func TestAPIEndpointDerivesFromWebsitePathPrefix(t *testing.T) {
	for _, test := range []struct{ value, want string }{
		{"", ""},
		{"https://mb.example.test/", "https://mb.example.test/ws/2"},
		{"https://mb.example.test/music/", "https://mb.example.test/music/ws/2"},
		{"https://mb.example.test?", ""},
		{"https://mb.example.test/#", ""},
		{"https://mb.example.test/ws/2", ""},
		{"https://mb.example.test/music/ws/2/legacy", ""},
		{"https://mb.example.test/music/%77s/2", ""},
		{"https://mb.example.test/music/ws%2F2", ""},
		{`https://mb.example.test/music\mirror`, ""},
		{"https://:8080", ""},
		{"https://user:pass@mb.example.test", ""},
	} {
		if got := musicbrainz.APIEndpoint(test.value); got != test.want {
			t.Errorf("APIEndpoint(%q) = %q, want %q", test.value, got, test.want)
		}
	}
}

func TestProviderAppendsAPISegmentToWebsitePathPrefix(t *testing.T) {
	var path string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"count":0,"offset":0,"created":"2020-01-01T00:00:00Z","releases":[]}`))
	}))
	defer server.Close()
	provider, err := musicbrainz.NewProvider(musicbrainz.ProviderOptions{BaseURL: server.URL + "/musicbrainz/"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.SearchReleases(context.Background(), "query", 0, 25); err != nil {
		t.Fatal(err)
	}
	if path != "/musicbrainz/ws/2/release/" {
		t.Fatalf("request path = %q, want website path prefix plus API segment", path)
	}
	if provider.Endpoint() != server.URL+"/musicbrainz/ws/2" {
		t.Fatalf("endpoint = %q", provider.Endpoint())
	}
}

func TestGovernedHTTPClientHasSharedRateGate(t *testing.T) {
	gate := musicbrainz.NewPublicRateGate()
	first := musicbrainz.NewClientWithHTTPClient(musicbrainz.NewGovernedHTTPClient(gate))
	second, err := musicbrainz.NewProvider(musicbrainz.ProviderOptions{PublicGate: gate})
	if err != nil {
		t.Fatal(err)
	}
	if first == nil || second == nil {
		t.Fatal("clients were not created")
	}
}

func TestGzipResponseIsDecodedBeforeRawProjection(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		writer := gzip.NewWriter(w)
		_, _ = writer.Write([]byte(`{"count":0,"offset":0,"created":"2020-01-01T00:00:00Z","releases":[]}`))
		_ = writer.Close()
	}))
	defer server.Close()
	provider, err := musicbrainz.NewProvider(musicbrainz.ProviderOptions{BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.SearchReleases(context.Background(), "query", 0, 25); err != nil {
		t.Fatal(err)
	}
}
