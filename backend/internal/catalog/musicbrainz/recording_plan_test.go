package catalog

import (
	"context"
	"io"
	"maps"
	"net/http"
	"path"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

func TestPlanRecordingRequestsUniqueSavings(t *testing.T) {
	incomplete := planRelease("partial", "a", "b", "c", "d", "e", "f", "g", "h")
	incomplete.Complete = false
	releases := []catalogdb.MatchingRelease{
		incomplete,
		planRelease("B", "b", "e", "g", "g", "g"),
		planRelease("A", "f", "a", "fresh", "e", "f"),
		planRelease("Z", "d", "c", "b", "a"),
	}
	needed := []string{"h", "g", "f", "e", "d", "c", "b", "a", "g"}
	// After Z, A and B each save one request. A wins the tie, leaving B only g.
	want := []recordingBrowse{
		{releaseMBID: "Z", positions: []string{"d", "c", "b", "a"}, targets: []string{"a", "b", "c", "d"}},
		{releaseMBID: "A", positions: []string{"f", "a", "fresh", "e", "f"}, targets: []string{"e", "f"}},
	}
	for range 2 {
		browse, direct := planRecordingRequests(releases, needed)
		if !reflect.DeepEqual(browse, want) || !slices.Equal(direct, []string{"g", "h"}) {
			t.Fatalf("browse = %+v, direct = %v", browse, direct)
		}
		slices.Reverse(releases)
		slices.Reverse(needed)
	}
}

func TestPlanRecordingRequestsPageBoundary(t *testing.T) {
	positions := append([]string{"b", "a"}, slices.Repeat([]string{"fresh"}, 99)...)
	needed := []string{"a", "b"}
	browse, direct := planRecordingRequests([]catalogdb.MatchingRelease{planRelease("R", positions[:100]...)}, needed)
	if len(browse) != 1 || !slices.Equal(browse[0].targets, needed) || len(direct) != 0 {
		t.Fatalf("100 positions: browse = %+v, direct = %v", browse, direct)
	}
	browse, direct = planRecordingRequests([]catalogdb.MatchingRelease{planRelease("R", positions...)}, needed)
	if len(browse) != 0 || !slices.Equal(direct, needed) {
		t.Fatalf("101 positions: browse = %+v, direct = %v", browse, direct)
	}
}

func planRelease(id string, positions ...string) catalogdb.MatchingRelease {
	release := catalogdb.MatchingRelease{ProviderKey: id, Complete: true}
	for _, recording := range positions {
		release.Tracks = append(release.Tracks, catalogdb.MatchingReleaseTrack{RecordingProviderKey: recording})
	}
	return release
}

type recordingQueue struct{}

func (recordingQueue) PrepareOperation(_ context.Context, kind, id string, _, _ int, _ bool) (*persistence.Operation, error) {
	key := "recording-lookup:" + id
	return &persistence.Operation{ID: uuid.New(), Kind: kind, ProviderCacheKey: &key}, nil
}

type recordingWire struct{ calls int }

func (wire *recordingWire) RoundTrip(req *http.Request) (*http.Response, error) {
	wire.calls++
	item := func(id string) string {
		return `{"id":"` + id + `","title":"Recording","length":null,"artist-credit":[],"relations":[],"genres":[],"isrcs":[]}`
	}
	var body string
	if req.URL.Path == "/ws/2/recording" {
		items := []string{item(planA), item(planB), item(planC), strings.Replace(item(planC), "Recording", "Conflict", 1)}
		body = `{"recording-count":4,"recording-offset":0,"recordings":[` + strings.Join(items, ",") + `]}`
	} else {
		body = strings.TrimSuffix(item(path.Base(req.URL.Path)), "}") + `,"releases":[]}`
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
}

const (
	planA = "10000000-0000-4000-8000-000000000001"
	planB = "10000000-0000-4000-8000-000000000002"
	planC = "10000000-0000-4000-8000-000000000003"
)

func TestPlanRecordingRequestsDelivery(t *testing.T) {
	release := planRelease("20000000-0000-4000-8000-000000000001", planA, planB, planC, planC)
	for _, test := range []struct {
		name         string
		needed       []string
		browse       bool
		direct, gets int
	}{
		{"lookup only", []string{planA, planB, planC}, false, 3, 3},
		{"one conflict", []string{planA, planB, planC}, true, 1, 2},
		{"resume after accepted cards", []string{planC}, true, 1, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			wire := &recordingWire{}
			p, err := musicbrainz.NewProvider(musicbrainz.ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: wire}})
			if err != nil {
				t.Fatal(err)
			}
			remaining := test.needed
			if test.browse {
				remaining, err = BrowseRecordingTargets(ctx, []catalogdb.MatchingRelease{release}, remaining,
					func(ctx context.Context, id string, positions, targets []string) ([]string, error) {
						items, err := p.BrowseRecordingsByRelease(ctx, id, positions)
						return slices.Collect(maps.Keys(items)), err
					})
				if err != nil || !slices.Equal(remaining, []string{planC}) {
					t.Fatalf("remaining %v err %v", remaining, err)
				}
			}
			ops, err := PrepareHydration(ctx, recordingQueue{}, nil, remaining)
			if err != nil || len(ops) != test.direct {
				t.Fatalf("prepared %d direct operations, err %v", len(ops), err)
			}
			for _, op := range ops {
				if _, err := p.LookupRecording(ctx, strings.TrimPrefix(*op.ProviderCacheKey, "recording-lookup:")); err != nil {
					t.Fatal(err)
				}
			}
			if wire.calls != test.gets {
				t.Fatalf("got %d GET, want %d", wire.calls, test.gets)
			}
		})
	}
}
