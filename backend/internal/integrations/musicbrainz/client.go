package musicbrainz

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// OfficialWebsite is the public MusicBrainz website address. Saved
	// self-hosted addresses follow the same shape: an HTTP(S) origin with an
	// optional path prefix, never the /ws/2 API segment.
	OfficialWebsite = "https://musicbrainz.org"
	// OfficialEndpoint is the public MusicBrainz JSON API base.
	OfficialEndpoint = OfficialWebsite + "/ws/2"
	RequestTimeout   = 60 * time.Second
	MaxResponseSize  = 1 << 20
)

// APIEndpoint derives the MusicBrainz JSON API base from a saved website
// address. The /ws/2 segment belongs only to HTTP calls, so it is appended here
// rather than persisted. The website address is validated with the same rules
// as saved settings; an invalid value yields an empty endpoint so callers never
// transport to a doubled or malformed path.
func APIEndpoint(websiteBaseURL string) string {
	base := strings.TrimSpace(websiteBaseURL)
	if ValidateWebsiteBaseURL(base) != nil {
		return ""
	}
	return strings.TrimRight(base, "/") + "/ws/2"
}

var (
	errWebsiteBaseURL        = errors.New("invalid base URL: must be HTTP or HTTPS")
	errWebsiteBaseURLAPIPath = errors.New("invalid base URL: must be the website address without /ws/2")
)

// ValidateWebsiteBaseURL enforces the saved provider address shape: an HTTP(S)
// origin with an optional path prefix. Query and fragment markers are rejected
// even when empty, and the /ws/2 API segment is not allowed in the path.
// The API segment belongs to HTTP calls so a saved value cannot double it.
func ValidateWebsiteBaseURL(value string) error {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" || strings.ContainsAny(trimmed, "?#\\") {
		return errWebsiteBaseURL
	}
	parsed, err := url.Parse(trimmed)
	if err != nil ||
		(parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.Hostname() == "" || parsed.User != nil {
		return errWebsiteBaseURL
	}
	if websiteBaseURLHasAPIPath(parsed.Path) {
		return errWebsiteBaseURLAPIPath
	}
	return nil
}

func websiteBaseURLHasAPIPath(path string) bool {
	segments := strings.Split(strings.Trim(path, "/"), "/")
	for index := 0; index+1 < len(segments); index++ {
		if strings.EqualFold(segments[index], "ws") && segments[index+1] == "2" {
			return true
		}
	}
	return false
}

type CheckResult struct {
	Success                bool
	Error                  string
	AuthenticationRejected bool
}

type Client struct {
	httpClient *http.Client
}

type Checker interface {
	CheckConnectivity(context.Context, string, string) CheckResult
}

func NewClient() *Client {
	return NewClientWithGate(NewPublicRateGate())
}

func NewClientWithGate(gate *PublicRateGate) *Client {
	return NewClientWithHTTPClient(NewGovernedHTTPClient(gate))
}

// NewClientWithHTTPClient lets the application share the same governed
// transport with the MusicBrainz catalogue client.
func NewClientWithHTTPClient(httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = &http.Client{}
	}
	client := *httpClient
	if _, native := client.Transport.(*http.Transport); client.Transport == nil || native {
		client.Transport = &governedTransport{base: client.Transport}
	}
	client.Timeout = RequestTimeout
	previousRedirect := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 3 || len(via) == 0 || req.URL.Scheme != "https" ||
			(req.URL.Host != via[0].URL.Host &&
				(via[0].URL.Scheme != "https" || originHost(req.URL) != originHost(via[0].URL))) {
			return fmt.Errorf("too many redirects")
		}
		if previousRedirect != nil {
			return previousRedirect(req, via)
		}
		return nil
	}
	return &Client{
		httpClient: &client,
	}
}

func (c *Client) CheckConnectivity(ctx context.Context, mode, baseURL string) CheckResult {
	return c.CheckConnectivityWithBasicAuth(ctx, mode, baseURL, BasicAuth{})
}

func (c *Client) CheckConnectivityWithBasicAuth(ctx context.Context, mode, baseURL string, auth BasicAuth) CheckResult {
	endpoint := OfficialEndpoint
	if mode == "self-hosted" {
		if baseURL == "" {
			return CheckResult{Success: false, Error: "self-hosted mode requires base URL"}
		}
		if err := ValidateWebsiteBaseURL(baseURL); err != nil {
			return CheckResult{Success: false, Error: err.Error()}
		}
		endpoint = APIEndpoint(baseURL)
	}
	if mode != "self-hosted" {
		auth = BasicAuth{}
	}
	httpClient, err := withBasicAuth(c.httpClient, endpoint, auth)
	if err != nil {
		return CheckResult{Success: false, Error: err.Error()}
	}

	checkURL := fmt.Sprintf("%s/artist/5b11f4ce-a62d-471e-81fc-a69a8278c7da?fmt=json", endpoint)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, checkURL, nil)
	if err != nil {
		return CheckResult{Success: false, Error: "failed to create request"}
	}
	var probe probeExchange
	req = req.WithContext(context.WithValue(req.Context(), probeExchangeKey{}, &probe))
	var readErr error
	defer func() {
		if probe.exchange != nil {
			probe.exchange.log(ctx, readErr)
		}
	}()
	req.Header.Set("User-Agent", "MeloTrove/0.1.0 (https://github.com/ruckus/MusicEnreachment)")
	req.Header.Set("Accept", "application/json")

	// Verify the endpoint that serves direct lookups, not a redirect target,
	// without changing the configured policy for search and browse.
	probeClient := *httpClient
	probeClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	resp, err := probeClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return CheckResult{Success: false, Error: "request timeout"}
		}
		return CheckResult{Success: false, Error: "connection failed"}
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		if mode == "self-hosted" && resp.StatusCode >= 300 && resp.StatusCode < 400 {
			return CheckResult{Error: "MusicBrainz redirected the request; use its final base URL"}
		}
		return CheckResult{
			Error:                  fmt.Sprintf("unexpected status: %d", resp.StatusCode),
			AuthenticationRejected: mode == "self-hosted" && auth.IsConfigured() && resp.StatusCode == http.StatusUnauthorized,
		}
	}

	body := io.LimitReader(resp.Body, MaxResponseSize+1)
	var started time.Time
	if probe.exchange != nil {
		started = time.Now()
	}
	data, readErr := io.ReadAll(body)
	if exchange := probe.exchange; exchange != nil {
		exchange.bodyStart, exchange.bodyEnd, exchange.bodyFailed = started, time.Now(), readErr != nil
	}
	if readErr != nil {
		return CheckResult{Success: false, Error: "failed to read response"}
	}
	if len(data) > MaxResponseSize {
		return CheckResult{Success: false, Error: "response exceeds size limit"}
	}

	var response struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return CheckResult{Success: false, Error: "invalid response format"}
	}

	if response.ID != "5b11f4ce-a62d-471e-81fc-a69a8278c7da" {
		return CheckResult{Success: false, Error: "response missing expected fields"}
	}

	return CheckResult{Success: true}
}
