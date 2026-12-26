package musicbrainz

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestReleaseSummary(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	const body = `{"id":"` + id + `","title":"Album"}`
	calls := 0
	transport := musicBrainzTestRoundTripper(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.Method != http.MethodGet || req.URL.Host != "provider.invalid" || req.URL.Path != "/ws/2/release/"+id ||
			req.URL.Query().Get("inc") != "artist-credits labels release-groups media" {
			t.Errorf("unexpected summary request: %s %s", req.Method, req.URL)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})
	provider, err := NewProvider(ProviderOptions{
		BaseURL:    "https://provider.invalid",
		HTTPClient: &http.Client{Transport: transport},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := provider.ReleaseSummary(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || got.Count != 1 || len(got.Items) != 1 || got.Items[0].ID != id {
		t.Fatalf("summary after %d requests: %+v", calls, got)
	}
	var page struct {
		Count, Offset int
		Releases      []json.RawMessage
	}
	if err := json.Unmarshal(got.Raw, &page); err != nil || page.Count != 1 || page.Offset != 0 || len(page.Releases) != 1 || string(page.Releases[0]) != body {
		t.Fatalf("summary page: %s (%v)", got.Raw, err)
	}
}
