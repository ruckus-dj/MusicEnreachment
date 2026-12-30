package lrclib

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestLookupRejectsNonFiniteDurationWithoutRequest(t *testing.T) {
	client, _ := testClient(t, func(http.ResponseWriter, *http.Request) {
		t.Error("non-finite duration reached provider")
	})
	for _, duration := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		if _, err := client.Lookup(context.Background(), Metadata{Duration: duration}); err == nil {
			t.Fatalf("accepted non-finite duration %v", duration)
		}
	}
}

func testClient(t *testing.T, handler http.HandlerFunc) (*Client, *httptest.Server) {
	t.Helper()
	server := httptest.NewServer(handler)
	client, err := NewClientWithEndpoint(server.Client(), server.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Close)
	return client, server
}

func TestLookupExactRequest(t *testing.T) {
	for _, test := range []struct {
		name       string
		metadata   Metadata
		duration   string
		body       string
		wantSynced string
		wantPlain  string
		jsonHeader bool
	}{
		{
			name:       "UsesExactMetadataAndPreservesSyncedLyrics",
			metadata:   Metadata{Artist: "Artist & Co", Title: "Title", Album: "Album", Duration: 123},
			duration:   "123",
			body:       `{"id":42,"trackName":"Title","artistName":"Artist & Co","albumName":"Album","duration":123,"syncedLyrics":"[00:01.23]line one\n[00:02.34]line two\n","plainLyrics":"must not replace synced"}`,
			wantSynced: "[00:01.23]line one\n[00:02.34]line two\n",
			jsonHeader: true,
		},
		{
			name:       "SendsExactFractionalDuration",
			metadata:   Metadata{Artist: "Artist", Title: "Title", Album: "Album", Duration: 123.456},
			duration:   "123.456",
			body:       `{"syncedLyrics":"[00:01.00]line"}`,
			wantSynced: "[00:01.00]line",
			jsonHeader: true,
		},
		{
			name:      "PlainOnlyUsesOneExactRequest",
			metadata:  Metadata{Artist: "Artist", Title: "Track", Duration: 123},
			duration:  "123",
			body:      `{"id":42,"trackName":"Track","artistName":"Artist","duration":123,"plainLyrics":"first line\nsecond line"}`,
			wantPlain: "first line\nsecond line",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var requests atomic.Int32
			client, _ := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				wantQuery := url.Values{
					"artist_name": {test.metadata.Artist},
					"track_name":  {test.metadata.Title},
					"album_name":  {test.metadata.Album},
					"duration":    {test.duration},
				}
				if r.URL.Path != "/api/get" || r.URL.Query().Encode() != wantQuery.Encode() || r.UserAgent() != UserAgent {
					t.Errorf("unexpected request %s user-agent=%q", r.URL, r.UserAgent())
				}
				if test.jsonHeader {
					w.Header().Set("Content-Type", "application/json")
				}
				_, _ = io.WriteString(w, test.body)
			})
			result, err := client.Lookup(t.Context(), test.metadata)
			if err != nil || requests.Load() != 1 || result.Found != (test.wantSynced != "") || result.Lyrics != test.wantSynced {
				t.Fatalf("requests=%d result=%#v err=%v", requests.Load(), result, err)
			}
			if test.wantPlain != "" && (result.Outcome != LookupNoSyncedLyrics || result.Track.PlainLyrics != test.wantPlain) {
				t.Fatalf("plain result = %#v", result)
			}
		})
	}
}

const (
	completeAbsentTrack  = `{"id":42,"trackName":"Title","artistName":"Artist","albumName":"Album","duration":123,"instrumental":false,"plainLyrics":null,"syncedLyrics":null}`
	completePlainTrack   = `{"id":42,"trackName":"Title","artistName":"Artist","albumName":"Album","duration":123,"instrumental":false,"plainLyrics":"plain text","syncedLyrics":null}`
	completeInstrumental = `{"id":43,"trackName":"Title","artistName":"Artist","albumName":"Album","duration":123,"instrumental":true,"plainLyrics":null,"syncedLyrics":null}`
)

func TestLookupAbsence(t *testing.T) {
	metadata := Metadata{Artist: "Artist", Title: "Title", Album: "Album", Duration: 123}
	for _, test := range []struct {
		name      string
		metadata  Metadata
		status    int
		body      string
		outcome   LookupOutcome
		wantTrack bool
	}{
		{"AbsenceCases/plain only", Metadata{}, http.StatusOK, completePlainTrack, LookupNoSyncedLyrics, false},
		{"AbsenceCases/sync absent", Metadata{}, http.StatusOK, completeAbsentTrack, LookupNoSyncedLyrics, false},
		{"AbsenceCases/instrumental", Metadata{}, http.StatusOK, completeInstrumental, LookupInstrumental, false},
		{"AbsenceCases/not found", Metadata{}, http.StatusNotFound, `not json`, LookupNotFound, false},
		{"PersistsCompleteAbsentTrack/no synced lyrics", metadata, http.StatusOK, completeAbsentTrack, LookupNoSyncedLyrics, true},
		{"PersistsCompleteAbsentTrack/plain only", metadata, http.StatusOK, completePlainTrack, LookupNoSyncedLyrics, true},
		{"PersistsCompleteAbsentTrack/instrumental", metadata, http.StatusOK, completeInstrumental, LookupInstrumental, true},
		// Incomplete matches must not become durable no-synced-lyrics answers.
		{"AbsenceCases/unknown + RejectsIncompleteAbsencePayload/empty object", Metadata{}, http.StatusOK, `{}`, "", false},
		{"RejectsIncompleteAbsencePayload/null synced lyrics", Metadata{}, http.StatusOK, `{"syncedLyrics":null}`, "", false},
		{"RejectsIncompleteAbsencePayload/id only", Metadata{}, http.StatusOK, `{"id":42,"syncedLyrics":null}`, "", false},
		{"RejectsIncompleteAbsencePayload/plain only no track", Metadata{}, http.StatusOK, `{"plainLyrics":"plain text"}`, "", false},
		{"RejectsIncompleteAbsencePayload/instrumental no track", Metadata{}, http.StatusOK, `{"instrumental":true}`, "", false},
		{"RejectsIncompleteAbsencePayload/missing duration", Metadata{}, http.StatusOK, `{"id":42,"trackName":"Title","artistName":"Artist","syncedLyrics":null}`, "", false},
		{"RejectsIncompleteAbsencePayload/missing synced field", Metadata{}, http.StatusOK, `{"id":42,"trackName":"Title","artistName":"Artist","duration":123}`, "", false},
		{"RejectsIncompleteAbsencePayload/missing artist", Metadata{}, http.StatusOK, `{"id":42,"trackName":"Title","duration":123,"syncedLyrics":null}`, "", false},
		{"RejectsIncompleteAbsencePayload/missing title", Metadata{}, http.StatusOK, `{"id":42,"artistName":"Artist","duration":123,"syncedLyrics":null}`, "", false},
		{"RejectsIncompleteAbsencePayload/zero id", Metadata{}, http.StatusOK, `{"id":0,"trackName":"Title","artistName":"Artist","duration":123,"syncedLyrics":null}`, "", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			client, _ := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(test.status)
				_, _ = io.WriteString(w, test.body)
			})
			result, err := client.Lookup(t.Context(), test.metadata)
			if test.outcome == "" {
				if err == nil || err.Error() != "invalid lrclib response" {
					t.Fatalf("result=%#v err=%v, want invalid response", result, err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if result.Found || result.Lyrics != "" || result.Outcome != test.outcome || test.wantTrack && result.Track.ID == 0 {
				t.Fatalf("result=%#v", result)
			}
		})
	}
}

func TestRetryAfterStatusErrors(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			client, _ := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Retry-After", "17")
				w.WriteHeader(status)
				_, _ = io.WriteString(w, "secret lyric text")
			})
			_, err := client.Lookup(context.Background(), Metadata{})
			requestErr, ok := err.(*RequestError)
			if !ok || requestErr.StatusCode != status || requestErr.RetryAfter == nil {
				t.Fatalf("error = %#v", err)
			}
			if strings.Contains(err.Error(), "secret") {
				t.Fatalf("provider body leaked: %v", err)
			}
		})
	}
}

func TestParseRetryAfterDateAndMissing(t *testing.T) {
	want := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	if got := parseRetryAfter(want.Format(http.TimeFormat), time.Now()); got == nil || !got.Equal(want) {
		t.Fatalf("date = %v", got)
	}
	if got := parseRetryAfter("invalid", time.Now()); got != nil {
		t.Fatalf("invalid value = %v", got)
	}
}

func TestParseRetryAfterSecondsIsDeterministicAndGuardsOverflow(t *testing.T) {
	now := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	if got := parseRetryAfter("17", now); got == nil || !got.Equal(now.Add(17*time.Second)) {
		t.Fatalf("seconds = %v", got)
	}
	if got := parseRetryAfter("0", now); got == nil || !got.Equal(now) {
		t.Fatalf("zero = %v", got)
	}
	if got := parseRetryAfter("-5", now); got != nil {
		t.Fatalf("negative = %v", got)
	}
	if got := parseRetryAfter("", now); got != nil {
		t.Fatalf("absent = %v", got)
	}
	// A value that parses as int64 but overflows time.Duration multiplication,
	// and one beyond int64, are both invalid rather than wrapping.
	if got := parseRetryAfter("9223372037", now); got != nil {
		t.Fatalf("overflow = %v", got)
	}
	if got := parseRetryAfter("9223372036854775807", now); got != nil {
		t.Fatalf("max = %v", got)
	}
	if got := parseRetryAfter("9223372036854775808", now); got != nil {
		t.Fatalf("beyond int64 = %v", got)
	}
}

func TestLookupSyncedLyrics(t *testing.T) {
	for _, test := range []struct {
		name    string
		lyrics  string
		wantErr bool
	}{
		{"AcceptsMetadataHourTimestampsAndMultipleTags", "[ar:Artist]\n[ti:Title]\n[offset:0]\n[00:12.00]line one\n[01:02:03.45][01:02:05.00]shared line\n", false},
		{"AllowsLiteralBracketLyricAfterTimestamp", "[00:12.00][Chorus]sing along\n[00:15.00]plain line\n", false},
		{"DoesNotAcceptMalformedSyncedLyrics/no timestamp", "no timestamp", true},
		{"DoesNotAcceptMalformedSyncedLyrics/metadata only", "[ar:Artist]", true},
		{"DoesNotAcceptMalformedSyncedLyrics/negative seconds", "[00:-1]line", true},
		{"DoesNotAcceptMalformedSyncedLyrics/seconds out of range", "[00:60.00]line", true},
		{"DoesNotAcceptMalformedSyncedLyrics/too many fraction digits", "[00:01.2345]line", true},
		{"DoesNotAcceptMalformedSyncedLyrics/missing colon", "[00.00]line", true},
		{"DoesNotAcceptMalformedSyncedLyrics/leading bracket text", "[Chorus]sing", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			client, _ := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
				if !test.wantErr {
					w.Header().Set("Content-Type", "application/json")
				}
				_, _ = io.WriteString(w, `{"syncedLyrics":`+strconv.Quote(test.lyrics)+`}`)
			})
			result, err := client.Lookup(t.Context(), Metadata{})
			if test.wantErr {
				if err == nil || err.Error() != "invalid lrclib synced lyrics" {
					t.Fatalf("error = %v", err)
				}
			} else if err != nil || !result.Found || result.Lyrics != test.lyrics {
				t.Fatalf("result = %#v, err = %v", result, err)
			}
		})
	}
}

func TestMalformedResponsesDoNotExposeBody(t *testing.T) {
	for _, body := range []string{"{", "provider secret plain error"} {
		client, _ := testClient(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) })
		_, err := client.Lookup(context.Background(), Metadata{})
		if err == nil || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "provider") {
			t.Fatalf("error = %v", err)
		}
	}
}

func TestCanceledAndExpiredContextsPreserveCause(t *testing.T) {
	if _, err := NewClientWithEndpoint(nil, "file:///tmp/lrclib"); err == nil {
		t.Fatal("expected endpoint error")
	}
	client, _ := testClient(t, func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() })

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := client.Lookup(ctx, Metadata{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled error = %v", err)
	}

	expired, expire := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer expire()
	if _, err := client.Lookup(expired, Metadata{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline error = %v", err)
	}
}

func TestLookupBodyReadFailureAfterCancelPreservesCause(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	client, err := NewClientWithEndpoint(nil, "https://lrclib.test")
	if err != nil {
		t.Fatal(err)
	}
	client.httpClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: cancelOnReadBody{cancel: cancel}, Request: req}, nil
	})}
	if _, err := client.Lookup(ctx, Metadata{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v", err)
	}
}

type cancelOnReadBody struct{ cancel context.CancelFunc }

// Read cancels the request context and then fails, modeling a body read that is
// interrupted after the response headers were already received.
func (b cancelOnReadBody) Read([]byte) (int, error) {
	b.cancel()
	return 0, errors.New("read failed")
}

func (b cancelOnReadBody) Close() error { return nil }

func TestResponsesAreClosed(t *testing.T) {
	closed := false
	client, server := testClient(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, completeAbsentTrack) })
	server.Client().Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: closeRecorder{Reader: strings.NewReader(completeAbsentTrack), closed: &closed}, Request: req}, nil
	})
	client.httpClient = server.Client()
	if _, err := client.Lookup(context.Background(), Metadata{}); err != nil {
		t.Fatal(err)
	}
	if !closed {
		t.Fatal("response body was not closed")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type closeRecorder struct {
	io.Reader
	closed *bool
}

func (r closeRecorder) Close() error { *r.closed = true; return nil }
