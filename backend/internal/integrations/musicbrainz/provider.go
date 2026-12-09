package musicbrainz

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uploadedlobster.com/mbtypes"
	mb "go.uploadedlobster.com/musicbrainzws2"
	"golang.org/x/time/rate"
)

const providerUserAgent = "MeloTrove/0.1.0 (https://github.com/ruckus/MusicEnreachment)"

// ProviderOptions controls endpoint and optional self-hosted request spacing.
// BaseURL is the MusicBrainz website address with an optional path prefix; the
// /ws/2 API segment is appended by the adapter and is never taken from saved
// values. Public requests always use the shared one-request-per-second gate.
type ProviderOptions struct {
	BaseURL                string
	PublicGate             *PublicRateGate
	SelfHostedThrottle     bool
	SelfHostedDelaySeconds float64
	SelfHostedRateGate     *SelfHostedRateGate
	HTTPClient             *http.Client
	BasicAuth              BasicAuth
}

type Provider struct {
	client     *mb.Client
	httpClient *http.Client
	endpoint   string
	gate       *PublicRateGate
}

// Entity is an application-owned projection. Raw preserves unknown fields and
// nested ordering; ScoreSet distinguishes an absent score from a real zero.
type Entity struct {
	ID            string          `json:"id"`
	Title         string          `json:"title,omitempty"`
	Name          string          `json:"name,omitempty"`
	Score         int             `json:"score"`
	ScoreSet      bool            `json:"score_set"`
	ArtistCredit  json.RawMessage `json:"artist_credit,omitempty"`
	Media         json.RawMessage `json:"media,omitempty"`
	Recordings    json.RawMessage `json:"recordings,omitempty"`
	ReleaseEvents json.RawMessage `json:"release_events,omitempty"`
	Labels        json.RawMessage `json:"labels,omitempty"`
	Releases      json.RawMessage `json:"releases,omitempty"`
	Raw           json.RawMessage `json:"raw"`
}

type SearchResult struct {
	Count   int             `json:"count"`
	Offset  int             `json:"offset"`
	Created time.Time       `json:"created"`
	Items   []Entity        `json:"items"`
	Raw     json.RawMessage `json:"-"`
}

// Endpoint returns the immutable JSON API base this adapter was configured
// with, including the derived /ws/2 segment.
func (p *Provider) Endpoint() string { return p.endpoint }

type LookupResult struct {
	Entity               Entity          `json:"entity"`
	Raw                  json.RawMessage `json:"-"`
	ReleaseMediaComplete bool            `json:"-"`
}

func NewProvider(options ProviderOptions) (*Provider, error) {
	endpoint := OfficialEndpoint
	if base := strings.TrimRight(strings.TrimSpace(options.BaseURL), "/"); base != "" {
		if err := ValidateWebsiteBaseURL(base); err != nil {
			return nil, errors.New("invalid musicbrainz base URL")
		}
		endpoint = APIEndpoint(base)
	}
	if math.IsNaN(options.SelfHostedDelaySeconds) || math.IsInf(options.SelfHostedDelaySeconds, 0) || options.SelfHostedDelaySeconds < 0 || options.SelfHostedDelaySeconds > 60 {
		return nil, errors.New("self-hosted musicbrainz delay must be between 0 and 60 seconds")
	}
	httpClient := options.HTTPClient
	gate := options.PublicGate
	if httpClient != nil && gate == nil {
		if existing, ok := httpClient.Transport.(*governedTransport); ok {
			gate = existing.gate
		}
	}
	if gate == nil {
		gate = NewPublicRateGate()
	}
	if httpClient == nil {
		httpClient = NewGovernedHTTPClient(gate)
	} else {
		copyClient := *httpClient
		baseTransport := copyClient.Transport
		if baseTransport == nil {
			baseTransport = http.DefaultTransport
		}
		if existing, ok := baseTransport.(*governedTransport); ok {
			if existing.gate == gate {
				copyClient.Transport = existing
			} else {
				copyClient.Transport = &governedTransport{base: existing.base, gate: gate, selfHostedPool: existing.selfHostedPool}
			}
		} else {
			copyClient.Transport = &governedTransport{base: baseTransport, gate: gate}
		}
		httpClient = &copyClient
	}
	if options.SelfHostedThrottle && !IsPublicHost(endpointHost(endpoint)) {
		copyClient := *httpClient
		baseTransport := copyClient.Transport
		var selfHostGate *selfHostedGate
		if options.SelfHostedRateGate != nil {
			selfHostGate = nil
		} else if options.SelfHostedDelaySeconds > 0 {
			interval := time.Duration(options.SelfHostedDelaySeconds * float64(time.Second))
			selfHostGate = &selfHostedGate{limiter: rate.NewLimiter(rate.Every(interval), 1)}
		}
		if existing, ok := baseTransport.(*governedTransport); ok {
			copyClient.Transport = &governedTransport{base: existing.base, gate: existing.gate, selfHosted: selfHostGate, sharedSelfHosted: options.SelfHostedRateGate, selfHostedPool: existing.selfHostedPool}
		} else {
			copyClient.Transport = &governedTransport{base: baseTransport, gate: gate, selfHosted: selfHostGate, sharedSelfHosted: options.SelfHostedRateGate}
		}
		httpClient = &copyClient
	}
	httpClient = NewClientWithHTTPClient(httpClient).httpClient
	httpClient, err := withBasicAuth(httpClient, endpoint, options.BasicAuth)
	if err != nil {
		return nil, err
	}
	// Only direct lookups suppress redirects; searches retain the configured policy.
	copyClient := *httpClient
	// All provider calls use callContext. A second deadline on the HTTP client
	// can cancel the transport before our context records the deadline cause.
	// The SDK flattens the resulting HTTP client timeout into a string.
	copyClient.Timeout = 0
	previousRedirect := copyClient.CheckRedirect
	copyClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if collector, ok := req.Context().Value(requestCollectorKey{}).(*responseCollector); ok && collector.directLookup {
			return http.ErrUseLastResponse
		}
		if previousRedirect != nil {
			return previousRedirect(req, via)
		}
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		return nil
	}
	httpClient = &copyClient
	client := mb.NewWithHTTPClient(mb.AppInfo{Name: "MeloTrove", Version: "0.1.0", URL: "https://github.com/ruckus/MusicEnreachment"}, httpClient)
	client.SetUserAgent(providerUserAgent)
	client.SetBaseURL(endpoint)
	return &Provider{client: client, httpClient: httpClient, endpoint: endpoint, gate: gate}, nil
}

func endpointHost(endpoint string) string {
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return ""
	}
	return parsed.Hostname()
}

// ErrEntityNotFound denotes an authoritative 404 for a direct entity lookup.
var ErrEntityNotFound = errors.New("musicbrainz entity not found")

// EntityReplacementError reports a permanent redirect to another entity of the same kind.
// The target must still be looked up and validated independently.
type EntityReplacementError struct {
	Kind, FromMBID, ToMBID string
}

func (e *EntityReplacementError) Error() string {
	return "musicbrainz entity has a replacement"
}

func (p *Provider) lookupStatus(c *responseCollector, kind, id string) error {
	c.mu.Lock()
	status, location, requestURL := c.status, c.location, c.requestURL
	c.mu.Unlock()
	switch status {
	case 0, http.StatusOK:
		return nil
	case http.StatusNotFound:
		return ErrEntityNotFound
	case http.StatusMovedPermanently:
		base, err := url.Parse(p.endpoint)
		if err != nil || requestURL == nil || location == "" || strings.Contains(location, "#") {
			break
		}
		target, err := url.Parse(location)
		if err != nil || target.User != nil || target.Fragment != "" || target.RawFragment != "" {
			break
		}
		target = requestURL.ResolveReference(target)
		prefix := strings.TrimRight(base.Path, "/") + "/" + kind + "/"
		if target.Scheme != base.Scheme || lookupOriginHost(target) == "" || lookupOriginHost(target) != lookupOriginHost(base) ||
			target.RawPath != "" || !strings.HasPrefix(target.Path, prefix) {
			break
		}
		to := strings.TrimPrefix(target.Path, prefix)
		if !validMBID(to) || to == uuid.Nil.String() || strings.EqualFold(to, id) {
			break
		}
		return &EntityReplacementError{Kind: kind, FromMBID: strings.ToLower(id), ToMBID: strings.ToLower(to)}
	default:
		if status == http.StatusTooManyRequests || status >= 500 {
			return nil // Preserve existing temporary-unavailable classification.
		}
		return errors.New("unexpected musicbrainz lookup status")
	}
	return errors.New("invalid musicbrainz entity redirect")
}

// lookupOriginHost compares effective ports, including the HTTP default.
func lookupOriginHost(u *url.URL) string {
	if originHost(u) == "" {
		return ""
	}
	if u.Scheme == "http" && u.Port() == "" {
		copyURL := *u
		copyURL.Host = net.JoinHostPort(u.Hostname(), "80")
		return originHost(&copyURL)
	}
	return originHost(u)
}

var errMusicBrainzRequestDeadline = errors.New("musicbrainz request deadline")

func (p *Provider) callContext(ctx context.Context) (context.Context, context.CancelFunc, *responseCollector) {
	ctx, cancel := context.WithTimeoutCause(ctx, RequestTimeout, errMusicBrainzRequestDeadline)
	collector := &responseCollector{}
	return context.WithValue(ctx, requestCollectorKey{}, collector), cancel, collector
}

func (p *Provider) LookupArtist(ctx context.Context, id string) (LookupResult, error) {
	if !validRequestedMBID(id) {
		return LookupResult{}, errors.New("invalid musicbrainz artist id")
	}
	started := time.Now()
	ctx, cancel, collector := p.callContext(ctx)
	defer cancel()
	collector.directLookup = true
	artist, err := p.client.LookupArtist(ctx, mbtypes.MBID(id), mb.IncludesFilter{Includes: []string{
		"genres", "url-rels",
	}})
	if lookupErr := p.lookupStatus(collector, "artist", id); lookupErr != nil {
		return LookupResult{}, lookupErr
	}
	if err != nil {
		return LookupResult{}, safeProviderError(ctx, err)
	}
	if err := validateCapturedResponse(collector); err != nil {
		return LookupResult{}, err
	}
	rawBody := collector.last()
	if err := ValidateLookupPayload("artist", id, rawBody); err != nil {
		return LookupResult{}, err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rawBody, &raw); err != nil {
		return LookupResult{}, errors.New("invalid musicbrainz artist response")
	}
	var rawID, name string
	if unmarshalString(raw["id"], &rawID) != nil || !validMBID(rawID) ||
		!strings.EqualFold(rawID, id) || !strings.EqualFold(string(artist.ID), id) {
		return LookupResult{}, errors.New("invalid musicbrainz lookup entity id")
	}
	if unmarshalString(raw["name"], &name) != nil || name != artist.Name || strings.TrimSpace(name) == "" {
		return LookupResult{}, errors.New("invalid musicbrainz lookup entity name")
	}
	if _, _, err := parseScore(raw["score"]); err != nil {
		return LookupResult{}, err
	}
	slog.DebugContext(ctx, "musicbrainz direct lookup completed", "kind", "artist", "mbid", id, "lookup_parse_duration_ms", time.Since(started).Milliseconds())
	return LookupResult{Entity: projectEntity(raw, rawBody, string(artist.ID), "", artist.Name, artist.Score), Raw: cloneRaw(rawBody)}, nil
}

func (p *Provider) LookupRelease(ctx context.Context, id string) (LookupResult, error) {
	if !validRequestedMBID(id) {
		return LookupResult{}, errors.New("invalid musicbrainz release id")
	}
	started := time.Now()
	ctx, cancel, collector := p.callContext(ctx)
	defer cancel()
	collector.directLookup = true
	release, err := p.client.LookupRelease(ctx, mbtypes.MBID(id), mb.IncludesFilter{Includes: []string{
		"artists", "artist-credits", "recordings", "labels", "release-groups", "genres", "isrcs",
		"recording-level-rels", "work-level-rels", "work-rels", "artist-rels", "url-rels",
	}})
	if lookupErr := p.lookupStatus(collector, "release", id); lookupErr != nil {
		return LookupResult{}, lookupErr
	}
	if err != nil {
		return LookupResult{}, safeProviderError(ctx, err)
	}
	if err := validateCapturedResponse(collector); err != nil {
		return LookupResult{}, err
	}
	rawBody := collector.last()
	if err := ValidateLookupPayload("release", id, rawBody); err != nil {
		return LookupResult{}, err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rawBody, &raw); err != nil {
		return LookupResult{}, errors.New("invalid musicbrainz release response")
	}
	if err := validateLookupEntity(raw, id, string(release.ID), release.Title); err != nil {
		return LookupResult{}, err
	}
	var media []json.RawMessage
	mediaRaw := raw["media"]
	mediaComplete := !isMissingOrNull(mediaRaw) && json.Unmarshal(mediaRaw, &media) == nil
	slog.DebugContext(ctx, "musicbrainz direct lookup completed", "kind", "release", "mbid", id, "lookup_parse_duration_ms", time.Since(started).Milliseconds())
	return LookupResult{
		Entity: projectEntity(raw, rawBody, string(release.ID), release.Title, "", release.Score),
		Raw:    cloneRaw(rawBody), ReleaseMediaComplete: mediaComplete,
	}, nil
}

func (p *Provider) LookupRecording(ctx context.Context, id string) (LookupResult, error) {
	if !validRequestedMBID(id) {
		return LookupResult{}, errors.New("invalid musicbrainz recording id")
	}
	started := time.Now()
	ctx, cancel, collector := p.callContext(ctx)
	defer cancel()
	collector.directLookup = true
	recording, err := p.client.LookupRecording(ctx, mbtypes.MBID(id), mb.IncludesFilter{Includes: []string{
		"artists", "artist-credits", "releases", "genres", "isrcs", "work-level-rels", "work-rels", "artist-rels",
	}})
	if lookupErr := p.lookupStatus(collector, "recording", id); lookupErr != nil {
		return LookupResult{}, lookupErr
	}
	if err != nil {
		return LookupResult{}, safeProviderError(ctx, err)
	}
	if err := validateCapturedResponse(collector); err != nil {
		return LookupResult{}, err
	}
	rawBody := collector.last()
	if err := ValidateLookupPayload("recording", id, rawBody); err != nil {
		return LookupResult{}, err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rawBody, &raw); err != nil {
		return LookupResult{}, errors.New("invalid musicbrainz recording response")
	}
	if err := validateLookupEntity(raw, id, string(recording.ID), recording.Title); err != nil {
		return LookupResult{}, err
	}
	slog.DebugContext(ctx, "musicbrainz direct lookup completed", "kind", "recording", "mbid", id, "lookup_parse_duration_ms", time.Since(started).Milliseconds())
	return LookupResult{Entity: projectEntity(raw, rawBody, string(recording.ID), recording.Title, "", recording.Score), Raw: cloneRaw(rawBody)}, nil
}

func (p *Provider) SearchReleases(ctx context.Context, query string, offset, limit int) (SearchResult, error) {
	ctx, cancel, collector := p.callContext(ctx)
	defer cancel()
	if err := validateSearch(query, offset, limit); err != nil {
		return SearchResult{}, err
	}
	result, err := p.client.SearchReleases(ctx, mb.SearchFilter{Query: query, Includes: []string{"artists", "artist-credits", "recordings", "labels", "release-groups"}}, mb.Paginator{Offset: offset, Limit: limit})
	if err != nil {
		return SearchResult{}, safeProviderError(ctx, err)
	}
	if err := validateCapturedResponse(collector); err != nil {
		return SearchResult{}, err
	}
	projected, err := projectSearch(collector.last(), "releases", result.Count, result.Offset, result.Created, result.Releases)
	if err != nil {
		return SearchResult{}, err
	}
	projected.Raw = cloneRaw(collector.last())
	return projected, nil
}

func (p *Provider) SearchRecordings(ctx context.Context, query string, offset, limit int) (SearchResult, error) {
	ctx, cancel, collector := p.callContext(ctx)
	defer cancel()
	if err := validateSearch(query, offset, limit); err != nil {
		return SearchResult{}, err
	}
	result, err := p.client.SearchRecordings(ctx, mb.SearchFilter{Query: query, Includes: []string{"artists", "artist-credits", "releases"}}, mb.Paginator{Offset: offset, Limit: limit})
	if err != nil {
		return SearchResult{}, safeProviderError(ctx, err)
	}
	if err := validateCapturedResponse(collector); err != nil {
		return SearchResult{}, err
	}
	projected, err := projectSearch(collector.last(), "recordings", result.Count, result.Offset, result.Created, result.Recordings)
	if err != nil {
		return SearchResult{}, err
	}
	projected.Raw = cloneRaw(collector.last())
	return projected, nil
}

// SearchArtists searches MusicBrainz artists while retaining each provider
// entity's raw representation for downstream sparse normalization.
func (p *Provider) SearchArtists(ctx context.Context, query string, offset, limit int) (SearchResult, error) {
	ctx, cancel, collector := p.callContext(ctx)
	defer cancel()
	if err := validateSearch(query, offset, limit); err != nil {
		return SearchResult{}, err
	}
	result, err := p.client.SearchArtists(ctx, mb.SearchFilter{Query: query}, mb.Paginator{Offset: offset, Limit: limit})
	if err != nil {
		return SearchResult{}, safeProviderError(ctx, err)
	}
	if err := validateCapturedResponse(collector); err != nil {
		return SearchResult{}, err
	}
	if result.Offset != offset {
		return SearchResult{}, errors.New("invalid musicbrainz search offset")
	}
	projected, err := projectSearch(collector.last(), "artists", result.Count, result.Offset, result.Created, result.Artists)
	if err != nil {
		return SearchResult{}, err
	}
	for index, artist := range result.Artists {
		if projected.Items[index].ID != string(artist.ID) || projected.Items[index].Name != artist.Name {
			return SearchResult{}, errors.New("musicbrainz search response projection mismatch")
		}
	}
	projected.Raw = cloneRaw(collector.last())
	return projected, nil
}

// ErrInvalidArtistBrowseResponse identifies structurally invalid browse data.
var ErrInvalidArtistBrowseResponse = errors.New("invalid musicbrainz artist browse response")

// BrowseReleasesByArtist returns one provider page of lightweight release
// summaries for an artist. It intentionally does not request tracklists.
func (p *Provider) BrowseReleasesByArtist(ctx context.Context, artistID string, offset, limit int) (SearchResult, error) {
	ctx, cancel, collector := p.callContext(ctx)
	defer cancel()
	if !validRequestedMBID(artistID) || offset < 0 || limit < 1 || limit > mb.MaxLimit {
		return SearchResult{}, errors.New("invalid musicbrainz artist browse parameters")
	}
	result, err := p.client.BrowseReleases(ctx, mb.ReleaseFilter{
		ArtistMBID: mbtypes.MBID(artistID), Includes: []string{"artist-credits", "labels", "release-groups"},
	}, mb.Paginator{Offset: offset, Limit: limit})
	if err != nil {
		return SearchResult{}, safeProviderError(ctx, err)
	}
	if err := validateCapturedResponse(collector); err != nil {
		return SearchResult{}, err
	}
	projected, err := projectBrowseReleases(collector.last(), result.Count, result.Offset, offset, result.Releases)
	if err != nil {
		return SearchResult{}, fmt.Errorf("%w: %v", ErrInvalidArtistBrowseResponse, err)
	}
	projected.Raw = cloneRaw(collector.last())
	return projected, nil
}

// GenrePage retrieves a page from MusicBrainz' complete genre catalog.
// The response is decoded from the upstream JSON without dropping source names.
func (p *Provider) GenrePage(ctx context.Context, offset, limit int) (GenrePage, error) {
	if offset < 0 || limit < 1 || limit > 100 {
		return GenrePage{}, errors.New("invalid musicbrainz genre page parameters")
	}
	ctx, cancel, collector := p.callContext(ctx)
	defer cancel()
	endpoint, err := url.Parse(p.endpoint + "/genre/all")
	if err != nil {
		return GenrePage{}, errors.New("invalid musicbrainz genre endpoint")
	}
	query := endpoint.Query()
	query.Set("fmt", "json")
	query.Set("limit", strconv.Itoa(limit))
	query.Set("offset", strconv.Itoa(offset))
	endpoint.RawQuery = query.Encode()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return GenrePage{}, errors.New("create musicbrainz genre request")
	}
	request.Header.Set("User-Agent", providerUserAgent)
	request.Header.Set("Accept", "application/json")
	response, err := p.httpClient.Do(request)
	if err != nil {
		return GenrePage{}, safeProviderError(ctx, err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return GenrePage{}, fmt.Errorf("musicbrainz returned HTTP %d", response.StatusCode)
	}
	if err := validateCapturedResponse(collector); err != nil {
		return GenrePage{}, err
	}
	var decoded struct {
		Count  *int    `json:"genre-count"`
		Offset *int    `json:"genre-offset"`
		Genres []Genre `json:"genres"`
	}
	if err := json.Unmarshal(collector.last(), &decoded); err != nil {
		return GenrePage{}, errors.New("invalid musicbrainz genre response")
	}
	if decoded.Count == nil || decoded.Offset == nil || decoded.Genres == nil || *decoded.Count < 0 || *decoded.Offset != offset {
		return GenrePage{}, errors.New("invalid musicbrainz genre response")
	}
	return GenrePage{Count: *decoded.Count, Offset: *decoded.Offset, Genres: decoded.Genres}, nil
}

type GenrePage struct {
	Count  int     `json:"genre-count"`
	Offset int     `json:"genre-offset"`
	Genres []Genre `json:"genres"`
}

type Genre struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func validateSearch(query string, offset, limit int) error {
	if strings.TrimSpace(query) == "" || offset < 0 || limit < 1 || limit > mb.MaxLimit {
		return errors.New("invalid musicbrainz search parameters")
	}
	return nil
}

func validateCapturedResponse(collector *responseCollector) error {
	body := collector.last()
	if len(body) > ResponseBodyLimit {
		return errors.New("musicbrainz response exceeds size limit")
	}
	contentType := strings.ToLower(strings.TrimSpace(strings.Split(collector.latestContentType(), ";")[0]))
	if contentType != "application/json" && !strings.HasSuffix(contentType, "+json") {
		return errors.New("musicbrainz returned an unexpected content type")
	}
	return nil
}

func validMBID(value string) bool {
	parsed, err := uuid.Parse(value)
	return err == nil && strings.EqualFold(value, parsed.String())
}

func validRequestedMBID(value string) bool {
	return validMBID(value) && value != uuid.Nil.String()
}

func parseScore(raw json.RawMessage) (int, bool, error) {
	if raw == nil {
		return 0, false, nil
	}
	if strings.TrimSpace(string(raw)) == "null" {
		return 0, false, errors.New("invalid musicbrainz score")
	}
	var score int
	if err := json.Unmarshal(raw, &score); err != nil || score < 0 || score > 100 {
		return 0, false, errors.New("invalid musicbrainz score")
	}
	return score, true, nil
}

func validateLookupEntity(raw map[string]json.RawMessage, requestedID, typedID, typedTitle string) error {
	var id, title string
	if err := unmarshalString(raw["id"], &id); err != nil || !validMBID(id) || !strings.EqualFold(id, requestedID) || !strings.EqualFold(typedID, requestedID) {
		return errors.New("invalid musicbrainz lookup entity id")
	}
	if err := unmarshalString(raw["title"], &title); err != nil || title != typedTitle {
		return errors.New("invalid musicbrainz lookup entity title")
	}
	if _, _, err := parseScore(raw["score"]); err != nil {
		return err
	}
	return nil
}

func unmarshalString(raw json.RawMessage, target *string) error {
	trimmed := strings.TrimSpace(string(raw))
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return errors.New("expected JSON string")
	}
	return json.Unmarshal(raw, target)
}

func validateSearchEnvelope(envelope map[string]json.RawMessage, count, offset int, created time.Time) error {
	var rawCount, rawOffset int
	if isMissingOrNull(envelope["count"]) || json.Unmarshal(envelope["count"], &rawCount) != nil || rawCount < 0 || rawCount != count {
		return errors.New("invalid musicbrainz search count")
	}
	if isMissingOrNull(envelope["offset"]) || json.Unmarshal(envelope["offset"], &rawOffset) != nil || rawOffset < 0 || rawOffset != offset {
		return errors.New("invalid musicbrainz search offset")
	}
	var rawCreated time.Time
	if err := json.Unmarshal(envelope["created"], &rawCreated); err != nil || rawCreated.IsZero() || !rawCreated.Equal(created) {
		return errors.New("invalid musicbrainz search created timestamp")
	}
	return nil
}

func projectBrowseReleases(data []byte, count, offset, requestedOffset int, typed []mb.Release) (SearchResult, error) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(data, &envelope); err != nil || len(envelope) == 0 {
		return SearchResult{}, errors.New("invalid musicbrainz release browse response")
	}
	var rawCount, rawOffset int
	if isMissingOrNull(envelope["release-count"]) || json.Unmarshal(envelope["release-count"], &rawCount) != nil || rawCount < 0 || rawCount != count {
		return SearchResult{}, errors.New("invalid musicbrainz release browse count")
	}
	if isMissingOrNull(envelope["release-offset"]) || json.Unmarshal(envelope["release-offset"], &rawOffset) != nil || rawOffset < 0 || rawOffset != offset || rawOffset != requestedOffset {
		return SearchResult{}, errors.New("invalid musicbrainz release browse offset")
	}
	var raws []json.RawMessage
	if isMissingOrNull(envelope["releases"]) || json.Unmarshal(envelope["releases"], &raws) != nil || len(raws) != len(typed) {
		return SearchResult{}, errors.New("musicbrainz release browse response projection mismatch")
	}
	items := make([]Entity, 0, len(raws))
	for _, raw := range raws {
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil || len(fields) == 0 {
			return SearchResult{}, errors.New("invalid musicbrainz release browse entity")
		}
		var id, title string
		if unmarshalString(fields["id"], &id) != nil || !validMBID(id) {
			return SearchResult{}, errors.New("invalid musicbrainz release browse entity id")
		}
		if unmarshalString(fields["title"], &title) != nil {
			return SearchResult{}, errors.New("invalid musicbrainz release browse entity title")
		}
		items = append(items, Entity{ID: id, Title: title, Raw: cloneRaw(raw), ArtistCredit: cloneRaw(fields["artist-credit"]), ReleaseEvents: cloneRaw(fields["release-events"]), Labels: cloneRaw(fields["label-info"])})
	}
	for index, release := range typed {
		if items[index].ID != string(release.ID) || items[index].Title != release.Title {
			return SearchResult{}, errors.New("musicbrainz release browse response projection mismatch")
		}
	}
	return SearchResult{Count: count, Offset: offset, Items: items}, nil
}

func isMissingOrNull(raw json.RawMessage) bool {
	return len(raw) == 0 || strings.TrimSpace(string(raw)) == "null"
}

func projectSearch[T any](data []byte, key string, count, offset int, created time.Time, typed []T) (SearchResult, error) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(data, &envelope); err != nil {
		return SearchResult{}, errors.New("invalid musicbrainz search response")
	}
	if len(envelope) == 0 {
		return SearchResult{}, errors.New("invalid musicbrainz search response")
	}
	if err := validateSearchEnvelope(envelope, count, offset, created); err != nil {
		return SearchResult{}, err
	}
	var rawEntities []json.RawMessage
	if err := json.Unmarshal(envelope[key], &rawEntities); err != nil {
		return SearchResult{}, errors.New("invalid musicbrainz search response")
	}
	if len(envelope[key]) == 0 || string(envelope[key]) == "null" {
		return SearchResult{}, errors.New("invalid musicbrainz search response")
	}
	if len(rawEntities) != len(typed) {
		return SearchResult{}, errors.New("musicbrainz search response projection mismatch")
	}
	items := make([]Entity, 0, len(rawEntities))
	for _, raw := range rawEntities {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil || len(fields) == 0 {
			return SearchResult{}, errors.New("invalid musicbrainz search entity")
		}
		var id, title, name string
		if err := unmarshalString(fields["id"], &id); err != nil || !validMBID(id) {
			return SearchResult{}, errors.New("invalid musicbrainz search entity id")
		}
		if fields["title"] != nil {
			if err := unmarshalString(fields["title"], &title); err != nil {
				return SearchResult{}, errors.New("invalid musicbrainz search entity title")
			}
		}
		if fields["name"] != nil {
			if err := unmarshalString(fields["name"], &name); err != nil {
				return SearchResult{}, errors.New("invalid musicbrainz search entity name")
			}
		}
		if key == "artists" {
			if name == "" || title != "" {
				return SearchResult{}, errors.New("invalid musicbrainz search artist name")
			}
		} else if title == "" {
			return SearchResult{}, errors.New("invalid musicbrainz search entity title")
		}
		score, scoreSet, err := parseScore(fields["score"])
		if err != nil {
			return SearchResult{}, err
		}
		entity := Entity{
			ID: id, Title: title, Name: name, Raw: append(json.RawMessage(nil), raw...),
			ArtistCredit: cloneRaw(fields["artist-credit"]), Media: cloneRaw(fields["media"]),
			Recordings: cloneRaw(fields["recordings"]), ReleaseEvents: cloneRaw(fields["release-events"]),
			Labels: cloneRaw(fields["label-info"]), Releases: cloneRaw(fields["releases"]),
		}
		entity.Score, entity.ScoreSet = score, scoreSet
		items = append(items, entity)
	}
	return SearchResult{Count: count, Offset: offset, Created: created, Items: items}, nil
}

func projectEntity(raw map[string]json.RawMessage, data []byte, id, title, name string, score int) Entity {
	_, hasScore := raw["score"]
	return Entity{
		ID: id, Title: title, Name: name, Score: score, ScoreSet: hasScore, Raw: cloneRaw(json.RawMessage(data)),
		ArtistCredit: cloneRaw(raw["artist-credit"]), Media: cloneRaw(raw["media"]),
		Recordings: cloneRaw(raw["recordings"]), ReleaseEvents: cloneRaw(raw["release-events"]),
		Labels: cloneRaw(raw["label-info"]), Releases: cloneRaw(raw["releases"]),
	}
}

func cloneRaw(raw json.RawMessage) json.RawMessage {
	if raw == nil {
		return nil
	}
	return append(json.RawMessage(nil), raw...)
}

// ErrTemporarilyUnavailable indicates that a dispatched request could not reach
// a working MusicBrainz server. Malformed responses and request errors are not outages.
var ErrTemporarilyUnavailable = errors.New("musicbrainz is temporarily unavailable")

// ErrLookupAdmissionTimeout is the adapter's own deadline expiring before
// dispatch. It may be retried by River but is not evidence of a provider outage.
var ErrLookupAdmissionTimeout = errors.New("musicbrainz lookup timed out waiting for provider capacity")

type availabilityError struct{ reason string }

func (e *availabilityError) Error() string { return e.reason }
func (*availabilityError) Unwrap() error   { return ErrTemporarilyUnavailable }

// UnavailableReason returns a safe diagnostic without provider URLs, bodies,
// request parameters or upstream transport errors.
func UnavailableReason(err error) string {
	var unavailable *availabilityError
	if errors.As(err, &unavailable) {
		return unavailable.reason
	}
	if errors.Is(err, ErrTemporarilyUnavailable) {
		return "MusicBrainz is temporarily unavailable."
	}
	return ""
}

func safeProviderError(ctx context.Context, _ error) error {
	providerDeadline := errors.Is(context.Cause(ctx), errMusicBrainzRequestDeadline)
	if collector, ok := ctx.Value(requestCollectorKey{}).(*responseCollector); ok {
		collector.mu.Lock()
		err, unavailable, dispatched := collector.preWireError, collector.unavailable, collector.dispatched
		collector.mu.Unlock()
		if collector.directLookup && durableLookupRetries(ctx) {
			if ctx.Err() != nil && !providerDeadline {
				return ctx.Err()
			}
			if !dispatched && providerDeadline && (err == nil || isRequestTimeout(ctx, err)) {
				return ErrLookupAdmissionTimeout
			}
		}
		if err != nil {
			return err
		}
		if unavailable != nil && (ctx.Err() == nil || providerDeadline) {
			return unavailable
		}
	}
	if ctx.Err() != nil {
		return errors.New("musicbrainz request timed out")
	}
	return errors.New("musicbrainz request failed")
}
