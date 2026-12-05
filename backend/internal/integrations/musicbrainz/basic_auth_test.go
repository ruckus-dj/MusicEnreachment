package musicbrainz

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBasicAuthConnectivityAndProvider(t *testing.T) {
	auth := BasicAuth{Username: "test-user", Password: "test-secret"}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		username, password, ok := r.BasicAuth()
		if !ok || username != auth.Username || password != auth.Password {
			http.Error(w, "test-secret", http.StatusUnauthorized)
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/prefix/ws/2/") {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "5b11f4ce-a62d-471e-81fc-a69a8278c7da") {
			_, _ = w.Write([]byte(`{"id":"5b11f4ce-a62d-471e-81fc-a69a8278c7da"}`))
			return
		}
		_, _ = w.Write([]byte(`{"count":0,"offset":0,"created":"2020-01-01T00:00:00Z","artists":[]}`))
	}))
	defer server.Close()
	shared := server.Client()
	checker := NewClientWithHTTPClient(shared)
	if got := checker.CheckConnectivityWithBasicAuth(context.Background(), "self-hosted", server.URL+"/prefix", auth); !got.Success {
		t.Fatalf("connectivity: %+v", got)
	}
	provider, err := NewProvider(ProviderOptions{BaseURL: server.URL + "/prefix", HTTPClient: shared, BasicAuth: auth})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.SearchArtists(context.Background(), "test", 0, 1); err != nil {
		t.Fatal(err)
	}
	bad := checker.CheckConnectivityWithBasicAuth(context.Background(), "self-hosted", server.URL+"/prefix", BasicAuth{Username: "wrong", Password: "test-secret"})
	if bad.Success || !bad.AuthenticationRejected || bad.Error != "unexpected status: 401" || strings.Contains(bad.Error, "test-secret") {
		t.Fatalf("unsafe error: %+v", bad)
	}
	if unauthenticated := checker.CheckConnectivity(context.Background(), "self-hosted", server.URL+"/prefix"); unauthenticated.Success || unauthenticated.AuthenticationRejected {
		t.Fatalf("unauthenticated 401 reported as rejected saved credentials: %+v", unauthenticated)
	}
	badProvider, err := NewProvider(ProviderOptions{
		BaseURL: server.URL + "/prefix", HTTPClient: shared,
		BasicAuth: BasicAuth{Username: "wrong", Password: "test-secret"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := badProvider.SearchArtists(context.Background(), "test", 0, 1); err == nil || strings.Contains(err.Error(), "test-secret") {
		t.Fatalf("unsafe provider error: %v", err)
	}
	if _, ok := shared.Transport.(*basicAuthTransport); ok {
		t.Fatal("shared client mutated")
	}
}

func TestBasicAuthDoesNotSerializeSecrets(t *testing.T) {
	auth := BasicAuth{Username: "user", Password: "secret"}
	encoded, err := json.Marshal(auth)
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{string(encoded), fmt.Sprintf("%+v", auth), fmt.Sprintf("%#v", auth)} {
		if strings.Contains(text, "user") || strings.Contains(text, "secret") {
			t.Fatalf("credential leaked in representation: %q", text)
		}
	}
}

func TestBasicAuthRedirectBoundary(t *testing.T) {
	auth := BasicAuth{Username: "user", Password: "secret"}
	for _, tc := range []struct {
		name     string
		location string
		success  bool
	}{
		{name: "same API", location: "/prefix/ws/2/next", success: true},
		{name: "HTML", location: "/prefix/artist", success: false},
		{name: "prefix collision", location: "/prefix/ws/2-other", success: false},
		{name: "downgrade", location: "http://example.test/prefix/ws/2/next", success: false},
		{name: "other origin", location: "https://example.test/prefix/ws/2/next", success: false},
		{name: "encoded slash", location: "/prefix/ws/2%2f..%2fsecret", success: false},
		{name: "encoded backslash", location: "/prefix/ws/2/artist%5csecret", success: false},
		{name: "semicolon", location: "/prefix/ws/2/artist;param", success: false},
		{name: "encoded semicolon", location: "/prefix/ws/2/artist%3bparam", success: false},
		{name: "encoded percent", location: "/prefix/ws/2/artist%252fsecret", success: false},
		{name: "trailing dot", location: "trailing-dot", success: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if calls == 1 {
					location := tc.location
					if location == "trailing-dot" {
						host, port, err := net.SplitHostPort(r.Host)
						if err != nil {
							t.Error(err)
							return
						}
						location = "https://" + net.JoinHostPort(host+".", port) + "/prefix/ws/2/next"
					}
					http.Redirect(w, r, location, http.StatusFound)
					return
				}
				if _, _, ok := r.BasicAuth(); !ok {
					t.Error("missing authorization on same-boundary redirect")
				}
				_, _ = w.Write([]byte(`{"id":"5b11f4ce-a62d-471e-81fc-a69a8278c7da"}`))
			}))
			defer server.Close()
			client, err := withBasicAuth(server.Client(), APIEndpoint(server.URL+"/prefix"), auth)
			if err != nil {
				t.Fatal(err)
			}
			request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/prefix/ws/2/artist/test", nil)
			if err != nil {
				t.Fatal(err)
			}
			response, err := client.Do(request)
			if (err == nil) != tc.success {
				t.Fatalf("redirect: %v", err)
			}
			if err == nil {
				_ = response.Body.Close()
			}
			if !tc.success && calls != 1 {
				t.Fatalf("redirect escaped boundary, calls=%d", calls)
			}
		})
	}
}

func TestBasicAuthTransportBoundaryAndIsolation(t *testing.T) {
	auth := BasicAuth{Username: "user", Password: "secret"}
	calls := 0
	base := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if _, _, ok := r.BasicAuth(); !ok {
			t.Error("missing credentials")
		}
		return &http.Response{StatusCode: 200, Body: http.NoBody, Header: make(http.Header)}, nil
	})
	client, err := withBasicAuth(&http.Client{Transport: base}, "https://example.test/prefix/ws/2", auth)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodGet, "https://EXAMPLE.test:443/prefix/ws/2/artist", nil)
	if _, err := client.Do(req); err != nil {
		t.Fatal(err)
	}
	if req.Header.Get("Authorization") != "" {
		t.Fatal("request mutated")
	}
	for _, host := range []string{"other.test", "example.test.", "example.test.:443", "example.test:bad", "[::1%zone]"} {
		req.Host = host
		if _, err := client.Do(req); err == nil || calls != 1 {
			t.Errorf("accepted tampered host %q", host)
		}
	}
	for _, target := range []string{
		"https://example.test/prefix/ws/2/artist%5csecret",
		"https://example.test/prefix/ws/2/artist;param",
		"https://example.test/prefix/ws/2/artist%252fsecret",
		"https://example.test/prefix/ws/2/artist%2fsecret",
	} {
		request, err := http.NewRequest(http.MethodGet, target, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := client.Do(request); err == nil || calls != 1 {
			t.Errorf("accepted ambiguous path %q", target)
		}
	}
	if _, err := withBasicAuth(&http.Client{}, "http://example.test/ws/2", auth); err == nil {
		t.Fatal("accepted insecure authenticated endpoint")
	}
}

func TestPublicConnectivityIgnoresCredentials(t *testing.T) {
	shared := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "" {
			t.Error("public request received credentials")
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"id":"5b11f4ce-a62d-471e-81fc-a69a8278c7da"}`)),
		}, nil
	})}
	result := NewClientWithHTTPClient(shared).CheckConnectivityWithBasicAuth(
		context.Background(), "public", "", BasicAuth{Username: "user", Password: "secret"},
	)
	if !result.Success {
		t.Fatalf("public connectivity: %+v", result)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}
