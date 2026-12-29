package musicbrainz

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const (
	browseReleaseID = "11111111-1111-4111-8111-111111111111"
	browseTrackA    = "22222222-2222-4222-8222-222222222222"
	browseTrackB    = "33333333-3333-4333-8333-333333333333"
	browseTrackC    = "44444444-4444-4444-8444-444444444444"
)

func browseItem(id string) string {
	return `{"id":"` + id + `","title":"Song","length":null,"artist-credit":[],"genres":[],"isrcs":[],"relations":[]}`
}

type browsePage struct {
	offset int
	count  int
	items  []string
}

func browseRecordings(t *testing.T, expected []string, pages ...browsePage) (map[string]BrowsedRecording, error) {
	t.Helper()
	calls, offset := 0, 0
	transport := musicBrainzTestRoundTripper(func(req *http.Request) (*http.Response, error) {
		want := url.Values{
			"release": {browseReleaseID},
			"inc":     {"artist-credits isrcs genres work-level-rels work-rels artist-rels"},
			"limit":   {"100"},
			"offset":  {strconv.Itoa(offset)},
		}
		if req.Method != http.MethodGet || req.URL.Path != "/ws/2/recording" ||
			req.URL.Query().Encode() != want.Encode() || req.Header.Get("Accept") != "application/json" {
			t.Errorf("unexpected browse request %s %s, want query %s", req.Method, req.URL, want.Encode())
		}
		collector, _ := req.Context().Value(requestCollectorKey{}).(*responseCollector)
		if collector == nil || collector.kind.label() != "release_recording_browse" || collector.directLookup {
			t.Error("expected a dedicated recording browse request")
		}
		calls++
		if calls > len(pages) {
			return nil, errors.New("unexpected additional request")
		}
		page := pages[calls-1]
		if page.items == nil {
			return nil, errors.New("connection lost")
		}
		offset += len(page.items)
		body := fmt.Sprintf(`{"recording-offset":%d,"recording-count":%d,"recordings":[%s]}`,
			page.offset, page.count, strings.Join(page.items, ","))
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})
	p, err := NewProvider(ProviderOptions{
		BaseURL:    "https://provider.invalid",
		HTTPClient: &http.Client{Transport: transport},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := p.BrowseRecordingsByRelease(t.Context(), browseReleaseID, expected)
	if calls != len(pages) {
		t.Fatalf("got %d requests, want %d (err=%v)", calls, len(pages), err)
	}
	return got, err
}

func TestBrowseRecordingsByReleaseWholeCopy(t *testing.T) {
	t.Parallel()
	const empty = `{"id":"` + browseTrackA + `","title":"Song","length":null,"artist-credit":[],` +
		`"genres":[{"name":"folk"},{"name":"rock"}],"isrcs":["USAAA2600001","USAAA2600002"],"relations":[]}`
	const full = `{"title":"Song","id":"` + browseTrackA + `","length":null,"artist-credit":[],` +
		`"genres":[{"name":"rock"},{"name":"folk"}],"isrcs":["USAAA2600002","USAAA2600001"],` +
		`"relations":[{"type":"performance","target-type":"work","work":{"id":"55555555-5555-4555-8555-555555555555","title":"Work"}}]}`

	b := browseItem(browseTrackB)
	expected := append(slices.Repeat([]string{browseTrackB}, 100), browseTrackA, browseTrackA, browseTrackA)
	got, err := browseRecordings(t, expected,
		browsePage{0, 103, append(slices.Repeat([]string{b}, 99), empty)},
		browsePage{100, 103, []string{b, full}},
		browsePage{102, 103, []string{empty}},
	)
	if err != nil || len(got) != 2 || string(got[browseTrackB].Raw) != b {
		t.Fatalf("recordings=%v err=%v", got, err)
	}
	item := got[browseTrackA]
	if item.ReleaseID != browseReleaseID || item.Offset != 100 || item.Index != 1 || string(item.Raw) != full {
		t.Fatalf("selected release=%s offset=%d index=%d raw=%s", item.ReleaseID, item.Offset, item.Index, item.Raw)
	}
	if ValidateLookupPayload("recording", browseTrackA, item.Raw) == nil {
		t.Fatal("direct lookup accepted a browse item without releases")
	}
	fields := strings.Replace(full, `"id":"`+browseTrackA+`",`, "", 1)
	if !item.MatchesProjection([]byte(fields), "Song") || item.MatchesProjection([]byte(fields), "Other") ||
		item.MatchesProjection([]byte(strings.Replace(fields, "Work", "Other", 1)), "Song") ||
		item.MatchesProjection([]byte(strings.Replace(fields, "null", "10", 1)), "Song") {
		t.Fatal("browse projection must match the selected whole object")
	}
}

func TestBrowseRecordingsByReleaseDiscardsIncompleteWalk(t *testing.T) {
	t.Parallel()
	a, b := browseItem(browseTrackA), browseItem(browseTrackB)
	for _, tc := range []struct {
		name string
		last browsePage
	}{
		{"transport failure", browsePage{2, 3, nil}},
		{"repeated offset", browsePage{0, 3, []string{a}}},
		{"changed count", browsePage{2, 4, []string{a}}},
		{"no progress", browsePage{2, 3, []string{}}},
		{"past count", browsePage{2, 3, []string{a, b}}},
		{"same IDs wrong multiplicities", browsePage{2, 3, []string{b}}},
		{"foreign ID", browsePage{2, 3, []string{browseItem(browseTrackC)}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := browseRecordings(t, []string{browseTrackA, browseTrackB, browseTrackA},
				browsePage{0, 3, []string{a, b}}, tc.last)
			if !TerminalRequestFailure(err) || len(got) != 0 || tc.last.items != nil && !errors.Is(err, ErrInvalidResponse) {
				t.Fatalf("recordings=%v err=%v", got, err)
			}
		})
	}
}

func TestBrowseRecordingsByReleaseInvalidItems(t *testing.T) {
	t.Parallel()
	a, b := browseItem(browseTrackA), browseItem(browseTrackB)
	missingLength := strings.Replace(browseItem(browseTrackC), `"length":null,`, "", 1)
	invalidRelations := strings.Replace(a, `"relations":[]`, `"relations":[{}]`, 1)
	got, err := browseRecordings(t, []string{browseTrackA, browseTrackB, browseTrackC, browseTrackA, browseTrackA},
		browsePage{0, 5, []string{a, b, missingLength, invalidRelations}},
		browsePage{4, 5, []string{a}},
	)
	if err != nil || len(got) != 1 || string(got[browseTrackB].Raw) != b {
		t.Fatalf("want only B with explicit null length, got %v err=%v", got, err)
	}
}

func TestBrowseRecordingsByReleaseConflictsStayRejected(t *testing.T) {
	t.Parallel()
	const first = `{"artist":{"id":"55555555-5555-4555-8555-555555555555","name":"One"}}`
	const second = `{"artist":{"id":"66666666-6666-4666-8666-666666666666","name":"Two"}}`
	const credits = first + "," + second
	const target = `,"target-type":"artist","artist":{"id":"55555555-5555-4555-8555-555555555555"}}`
	const producer = `{"type":"producer"` + target
	const engineer = `{"type":"engineer"` + target
	const relations = producer + "," + engineer
	a := strings.Replace(browseItem(browseTrackA), `"artist-credit":[]`, `"artist-credit":[`+credits+`]`, 1)
	a = strings.Replace(a, `"relations":[]`, `"relations":[`+relations+`]`, 1)
	// The same credits and relations must be valid in the absence of a conflict.
	b := strings.Replace(a, browseTrackA, browseTrackB, 1)
	for _, tc := range []struct {
		name string
		copy string
	}{
		{"credit order", strings.Replace(a, credits, second+","+first, 1)},
		{"relation order", strings.Replace(a, relations, engineer+","+producer, 1)},
		{"shorter nonempty relations", strings.Replace(a, relations, producer, 1)},
		{"different title", strings.Replace(a, "Song", "Other", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expected := []string{browseTrackA, browseTrackB, browseTrackA, browseTrackA}
			got, err := browseRecordings(t, expected,
				browsePage{0, 4, []string{a, b}},
				browsePage{2, 4, []string{tc.copy}},
				browsePage{3, 4, []string{a}},
			)
			if err != nil || len(got) != 1 || string(got[browseTrackB].Raw) != b {
				t.Fatalf("want only B, got %v err=%v", got, err)
			}
		})
	}
}

func TestBrowseRecordingsByReleaseRejectsRedirect(t *testing.T) {
	t.Parallel()
	calls := 0
	transport := musicBrainzTestRoundTripper(func(req *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{
			StatusCode: http.StatusFound,
			Header:     http.Header{"Location": {"/ws/2/recording?release=" + browseTrackB}},
			Body:       http.NoBody,
			Request:    req,
		}, nil
	})
	p, err := NewProvider(ProviderOptions{
		BaseURL:    "https://provider.invalid",
		HTTPClient: &http.Client{Transport: transport},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := p.BrowseRecordingsByRelease(t.Context(), browseReleaseID, []string{browseTrackA})
	if calls != 1 || !TerminalRequestFailure(err) || got != nil {
		t.Fatalf("calls=%d recordings=%v err=%v", calls, got, err)
	}
}
