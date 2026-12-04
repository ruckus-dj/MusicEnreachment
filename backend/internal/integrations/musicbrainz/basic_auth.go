package musicbrainz

import (
	"errors"
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"
)

// BasicAuth is a short-lived credential for a self-hosted MusicBrainz API.
// Its zero value disables authentication.
type BasicAuth struct {
	Username string `json:"-"`
	Password string `json:"-"`
}

// String and GoString keep credentials out of accidental formatted diagnostics.
func (BasicAuth) String() string   { return "[redacted]" }
func (BasicAuth) GoString() string { return "[redacted]" }

func (a BasicAuth) IsConfigured() bool {
	return a.Username != "" || a.Password != ""
}

// withBasicAuth copies the client and wraps its transport, leaving the shared
// transport, its request budgets, and redirect policy intact.
func withBasicAuth(client *http.Client, endpoint string, auth BasicAuth) (*http.Client, error) {
	if !auth.IsConfigured() {
		return client, nil
	}
	base, err := url.Parse(endpoint)
	if err != nil || base.Hostname() == "" || originHost(base) == "" {
		return nil, errors.New("invalid musicbrainz authentication endpoint")
	}
	// Credentials are never used for the public service, even if supplied.
	if IsPublicHost(base.Hostname()) {
		return client, nil
	}
	if base.Scheme != "https" {
		return nil, errors.New("musicbrainz authentication requires HTTPS")
	}
	t := &basicAuthTransport{base: client.Transport, endpoint: base, auth: auth}
	if t.base == nil {
		t.base = http.DefaultTransport
	}
	copyClient := *client
	copyClient.Transport = t
	previous := copyClient.CheckRedirect
	copyClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if !t.allowed(req) {
			return errors.New("musicbrainz authenticated redirect outside API boundary")
		}
		if previous != nil {
			return previous(req, via)
		}
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		return nil
	}
	return &copyClient, nil
}

type basicAuthTransport struct {
	base     http.RoundTripper
	endpoint *url.URL
	auth     BasicAuth
}

func (t *basicAuthTransport) allowed(req *http.Request) bool {
	u := req.URL
	if u == nil || u.User != nil || u.Scheme != "https" || originHost(u) == "" || originHost(u) != originHost(t.endpoint) {
		return false
	}
	if req.Host != "" {
		hostURL := &url.URL{Scheme: u.Scheme, Host: req.Host}
		if originHost(hostURL) != originHost(t.endpoint) {
			return false
		}
	}
	// Proxies and backends can interpret encoded separators, parameters and
	// dot segments differently, so never authenticate an ambiguous path.
	if u.RawPath != "" || strings.ContainsAny(u.Path, `\;%`) || path.Clean(u.Path) != strings.TrimSuffix(u.Path, "/") {
		return false
	}
	prefix := strings.TrimRight(t.endpoint.Path, "/")
	return u.Path == prefix || strings.HasPrefix(u.Path, prefix+"/")
}

func originHost(u *url.URL) string {
	// Reject zone identifiers and malformed Host overrides instead of allowing
	// different parsers to interpret an authority differently.
	if strings.Contains(u.Host, "%") {
		return ""
	}
	parsed, err := url.Parse("https://" + u.Host)
	if err != nil || parsed.Host != u.Host || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Hostname() == "" {
		return ""
	}
	host := strings.ToLower(parsed.Hostname())
	if ip := net.ParseIP(host); ip != nil {
		host = ip.String()
	}
	port := parsed.Port()
	if port == "" && u.Scheme == "https" {
		port = "443"
	}
	return net.JoinHostPort(host, port)
}

func (t *basicAuthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !t.allowed(req) {
		closeRequestBody(req)
		return nil, errors.New("musicbrainz authenticated request outside API boundary")
	}
	cloned := req.Clone(req.Context())
	cloned.SetBasicAuth(t.auth.Username, t.auth.Password)
	return t.base.RoundTrip(cloned)
}
