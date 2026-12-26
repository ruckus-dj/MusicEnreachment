package musicbrainz

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestBrowseReleasesByGroup(t *testing.T) {
	t.Parallel()
	const group = "11111111-1111-4111-8111-111111111111"
	const release = "22222222-2222-4222-8222-222222222222"
	for _, returned := range []string{group, "33333333-3333-4333-8333-333333333333"} {
		t.Run(returned, func(t *testing.T) {
			transport := musicBrainzTestRoundTripper(func(req *http.Request) (*http.Response, error) {
				q := req.URL.Query()
				if req.Method != http.MethodGet || req.URL.Path != "/ws/2/release/" ||
					q.Get("release-group") != group || q.Get("inc") != "release-groups" ||
					q.Get("offset") != "25" || q.Get("limit") != "5" || q.Has("artist") {
					t.Errorf("unexpected browse request %s %s", req.Method, req.URL)
				}
				body := `{"release-count":26,"release-offset":25,"releases":[{"id":"` + release +
					`","title":"Album","release-group":{"id":"` + returned + `"}}]}`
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
			page, err := p.BrowseReleasesByGroup(t.Context(), group, 25, 5)
			if returned != group {
				if !errors.Is(err, ErrInvalidResponse) || len(page.Items) != 0 {
					t.Fatalf("foreign group: items=%v err=%v", page.Items, err)
				}
				return
			}
			if err != nil || page.Count != 26 || page.Offset != 25 || len(page.Items) != 1 || page.Items[0].ID != release {
				t.Fatalf("page=%+v err=%v", page, err)
			}
		})
	}
}
