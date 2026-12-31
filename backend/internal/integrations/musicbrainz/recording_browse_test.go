package musicbrainz

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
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
		`"genres":[{"id":"77777777-7777-4777-8777-777777777777","name":"folk"},{"id":"66666666-6666-4666-8666-666666666666","name":"rock"}],"isrcs":["USAAA2600001","USAAA2600002"],"relations":[]}`
	const full = `{"title":"Song","id":"` + browseTrackA + `","length":null,"artist-credit":[],` +
		`"genres":[{"id":"66666666-6666-4666-8666-666666666666","name":"rock"},{"id":"77777777-7777-4777-8777-777777777777","name":"folk"}],"isrcs":["USAAA2600002","USAAA2600001"],` +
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

// A new delivery sees only durable outcomes and attempt counters.
type browseJournal struct {
	completes  int
	failures   int
	blockUntil time.Time
	saved      map[string]DeliveryOutcome
	attempts   map[string]int
	pending    DeliveryOutcome
	at         time.Time
}

func (j *browseJournal) Replay(_ context.Context, req DeliveryRequest) (*DeliveryOutcome, error) {
	out, ok := j.saved[req.Fingerprint]
	if !ok {
		return nil, nil
	}
	return &out, nil
}

func (j *browseJournal) ReserveAttempt(_ context.Context, req DeliveryRequest) (int, error) {
	if err := req.CheckServerCooldown(j.blockUntil); err != nil {
		return 0, err
	}
	j.attempts[req.Fingerprint]++
	return j.attempts[req.Fingerprint], nil
}

func (j *browseJournal) Complete(_ context.Context, req DeliveryRequest, out DeliveryOutcome) error {
	j.completes++
	j.saved[req.Fingerprint] = out
	return nil
}

func (j *browseJournal) Fail(_ context.Context, req DeliveryRequest, out DeliveryOutcome) error {
	j.failures++
	j.saved[req.Fingerprint] = out
	return nil
}

func (j *browseJournal) Retry(_ context.Context, _ DeliveryRequest, out DeliveryOutcome, at time.Time) error {
	j.pending, j.at = out, at
	return nil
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

	now := time.Unix(100, 0)
	options := DeliveryOptions{Scope: "walk", Now: func() time.Time { return now }}
	journal := &browseJournal{saved: make(map[string]DeliveryOutcome), attempts: make(map[string]int)}
	var offsets []string
	transport := musicBrainzTestRoundTripper(func(req *http.Request) (*http.Response, error) {
		offset := req.URL.Query().Get("offset")
		offsets = append(offsets, offset)
		if len(offsets) == 2 {
			return nil, io.ErrUnexpectedEOF
		}
		item := a
		if offset == "1" {
			item = b
		}
		body := fmt.Sprintf(`{"recording-offset":%s,"recording-count":2,"recordings":[%s]}`, offset, item)
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	for delivery := 1; delivery <= 4; delivery++ {
		p, err := NewProvider(ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: transport}})
		if err != nil {
			t.Fatal(err)
		}
		tickets := false
		ctx := WithDelivery(t.Context(), journal, options)
		ctx = WithPreWireCheck(ctx, func(context.Context) error { tickets = true; return nil })
		result, err := p.BrowseRecordingsByRelease(ctx, browseReleaseID, []string{browseTrackA, browseTrackB})
		if !tickets || len(offsets) != min(delivery, 3) {
			t.Fatalf("delivery %d tickets=%t sends=%v", delivery, tickets, offsets)
		}
		if delivery <= 2 {
			if result != nil || !errors.Is(err, ErrDeliveryDeferred) || !DeliveryDeferred(ctx) ||
				journal.pending.Attempt != delivery-1 || len(journal.saved) != 1 {
				t.Fatalf("delivery %d published incomplete walk: %v", delivery, err)
			}
			if delay := journal.at.Sub(now); delivery == 1 && delay != 0 ||
				delivery == 2 && (delay < 5*time.Second || delay > 5500*time.Millisecond) {
				t.Fatalf("unexpected handoff delay %v", delay)
			}
			now = journal.at
			continue
		}
		if err != nil || len(result) != 2 || DeliveryDeferred(ctx) || !slices.Equal(offsets, []string{"0", "1", "1"}) {
			t.Fatalf("delivery %d offsets=%v result=%v err=%v", delivery, offsets, result, err)
		}
	}
}

func TestBrowseRecordingsByReleaseInvalidItems(t *testing.T) {
	t.Parallel()
	a, b := browseItem(browseTrackA), browseItem(browseTrackB)
	missingLength := strings.Replace(browseItem(browseTrackC), `"length":null,`, "", 1)
	badGenre := strings.Replace(a, `"genres":[]`, `"genres":[{"name":"folk"}]`, 1)
	if ValidateBrowsedRecording(browseTrackA, []byte(badGenre)) {
		t.Fatal("stored recording with unusable genres passed validation")
	}
	cards, err := browseRecordings(t, []string{browseTrackA, browseTrackB, browseTrackA},
		browsePage{0, 3, []string{badGenre}},
		browsePage{1, 3, []string{b, a}},
	)
	if err != nil || len(cards) != 1 || string(cards[browseTrackB].Raw) != b || cards[browseTrackB].Offset != 1 {
		t.Fatalf("bad genre revived or discarded the next page: %v err=%v", cards, err)
	}
	// Malformed delimiters do not make a work ID a genuine zero UUID.
	badWork := strings.Replace(a, `"relations":[]`, `"relations":[{"type":"performance","target-type":"work","work":{"id":"x00000000-0000-0000-0000-000000000000y","title":"Work"}}]`, 1)
	cards, err = browseRecordings(t, []string{browseTrackA, browseTrackB}, browsePage{0, 2, []string{badWork, b}})
	if err != nil || len(cards) != 1 || string(cards[browseTrackB].Raw) != b || cards[browseTrackB].Index != 1 {
		t.Fatalf("malformed work ID should exclude only A: %v err=%v", cards, err)
	}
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
	journal := &browseJournal{saved: make(map[string]DeliveryOutcome), attempts: make(map[string]int)}
	for range 2 {
		ctx := WithDelivery(t.Context(), journal, DeliveryOptions{})
		got, err := p.BrowseRecordingsByRelease(ctx, browseReleaseID, []string{browseTrackA})
		if calls != 1 || !TerminalRequestFailure(err) || got != nil || DeliveryDeferred(ctx) {
			t.Fatalf("calls=%d recordings=%v err=%v", calls, got, err)
		}
	}
}
