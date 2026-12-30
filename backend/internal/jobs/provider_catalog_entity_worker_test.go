package jobs

import (
	"context"
	"errors"
	"io"
	"net/http"
	"reflect"
	"testing"
	"testing/iotest"

	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type lookupRetryTransport func(*http.Request) (*http.Response, error)

func (transport lookupRetryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}

type catalogEntityExecutorFunc func(context.Context, persistence.MusicBrainzCatalogEntityArgs) error

func (f catalogEntityExecutorFunc) ExecuteCatalogEntity(ctx context.Context, args persistence.MusicBrainzCatalogEntityArgs) error {
	return f(ctx, args)
}

func TestProviderCatalogEntityWorker(t *testing.T) {
	var cancelled *river.JobCancelError
	if !errors.As(artistCatalogDeliveryError(t.Context(), service.ErrInvalidArtistDiscographyEvidence), &cancelled) {
		t.Fatal("inconsistent accepted pages must terminate the artist walk")
	}
	journal := errors.Join(persistence.ErrMusicBrainzDeliveryJournal, musicbrainz.ErrInvalidResponse)
	if got := artistCatalogDeliveryError(t.Context(), journal); got != journal {
		t.Fatalf("journal failure was settled as an invalid response: %v", got)
	}
	if err := (&PublishedSearchWorker{}).Work(t.Context(), &river.Job[persistence.PublishedSearchArgs]{
		Args: persistence.PublishedSearchArgs{Code: "musicbrainz"},
	}); !errors.Is(err, persistence.ErrMusicBrainzDeliveryJournal) {
		t.Fatalf("published search without delivery: %v", err)
	}
	const id = "11111111-1111-4111-8111-111111111111"
	for _, tc := range []struct {
		name   string
		status int
		err    error
		reason string
		retry  bool
	}{
		{"rate limit", 429, nil, "http_status", false},
		{"unauthorized", 401, nil, "http_status", false},
		{"empty", 200, nil, "empty_response", false},
		{"body timeout", 200, context.DeadlineExceeded, "http_deadline", false},
		{"before headers", 0, context.DeadlineExceeded, "http_deadline", true},
		{"caller cancelled", 0, context.Canceled, "cancelled", false},
		{"unknown transport", 0, errors.New("private"), "network_error", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			calls := 0
			transport := lookupRetryTransport(func(*http.Request) (*http.Response, error) {
				calls++
				if tc.err == context.Canceled {
					stop()
				}
				if tc.status == 0 {
					return nil, tc.err
				}
				var body io.ReadCloser = http.NoBody
				if tc.err != nil {
					body = io.NopCloser(iotest.ErrReader(tc.err))
				}
				return &http.Response{StatusCode: tc.status, Body: body}, nil
			})
			provider, err := musicbrainz.NewProvider(musicbrainz.ProviderOptions{
				BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: transport},
			})
			if err != nil {
				t.Fatal(err)
			}
			worker := NewProviderCatalogEntityWorker(catalogEntityExecutorFunc(func(ctx context.Context, args persistence.MusicBrainzCatalogEntityArgs) error {
				_, err := provider.BrowseRecordingsByRelease(ctx, args.MBID, args.RecordingIDs)
				return err
			}))
			args := persistence.MusicBrainzCatalogEntityArgs{MBID: id, RecordingIDs: []string{id}}
			err = worker.Work(ctx, &river.Job[persistence.MusicBrainzCatalogEntityArgs]{Args: args})
			facts, safe := safeDeliveryError(ctx, err)
			var cancel *river.JobCancelError
			if calls != 1 || facts.Reason != tc.reason || errors.As(safe, &cancel) == tc.retry ||
				tc.status >= 400 && facts.HTTPStatus != tc.status {
				t.Fatalf("calls=%d facts=%+v error=%v", calls, facts, safe)
			}
		})
	}

	transient := errors.New("temporary failure")
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "success"},
		{name: "transient", err: transient},
		{name: "paused", err: persistence.ErrCatalogDisabled},
		{name: "invalid", err: service.ErrCatalogEntityInvalid},
		{name: "stale", err: service.ErrCatalogEntityStale},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := persistence.MusicBrainzCatalogEntityArgs{MBID: "test", RecordingIDs: []string{"a", "b"}}
			worker := NewProviderCatalogEntityWorker(catalogEntityExecutorFunc(func(_ context.Context, got persistence.MusicBrainzCatalogEntityArgs) error {
				if !reflect.DeepEqual(got, args) {
					t.Fatalf("args = %+v, want %+v", got, args)
				}
				return tc.err
			}))
			err := worker.Work(context.Background(), &river.Job[persistence.MusicBrainzCatalogEntityArgs]{Args: args})
			if errors.Is(tc.err, persistence.ErrCatalogDisabled) {
				var snooze *river.JobSnoozeError
				if !errors.As(err, &snooze) {
					t.Fatalf("paused browse consumed an attempt: %v", err)
				}
				return
			}
			if !errors.Is(err, tc.err) {
				t.Fatalf("error = %v, want %v", err, tc.err)
			}
			var canceled *river.JobCancelError
			isTerminal := errors.Is(tc.err, service.ErrCatalogEntityInvalid) || errors.Is(tc.err, service.ErrCatalogEntityStale)
			if errors.As(err, &canceled) != isTerminal {
				t.Fatalf("cancellation = %v, want %v", err, isTerminal)
			}
		})
	}
}
