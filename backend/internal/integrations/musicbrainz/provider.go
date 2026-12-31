package musicbrainz

import (
	"bytes"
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
	"unicode"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	mb "go.uploadedlobster.com/musicbrainzws2"
	"golang.org/x/time/rate"
)

const providerUserAgent = "MeloTrove/0.1.0 (https://github.com/ruckus/MusicEnreachment)"

// ProviderOptions controls endpoint and optional self-hosted request spacing.
// BaseURL is the MusicBrainz website address with an optional path prefix; the
// /ws/2 API segment is appended by the adapter and is never taken from saved
// values. Public requests always use the shared one-request-per-second gate.
type ProviderOptions struct {
	ConfigurationIdentity  string
	BaseURL                string
	PublicGate             *PublicRateGate
	SelfHostedThrottle     bool
	SelfHostedDelaySeconds float64
	SelfHostedRateGate     *SelfHostedRateGate
	HTTPClient             *http.Client
	BasicAuth              BasicAuth
}

type Provider struct {
	identity   string
	httpClient *http.Client
	endpoint   string
	gate       *PublicRateGate
	servers    *serverCooldowns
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
				cloned := *existing
				cloned.gate = gate
				copyClient.Transport = &cloned
			}
		} else {
			copyClient.Transport = &governedTransport{base: baseTransport, servers: &serverCooldowns{}, gate: gate}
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
			cloned := *existing
			cloned.selfHosted, cloned.sharedSelfHosted = selfHostGate, options.SelfHostedRateGate
			copyClient.Transport = &cloned
		} else {
			copyClient.Transport = &governedTransport{base: baseTransport, servers: &serverCooldowns{}, gate: gate, selfHosted: selfHostGate, sharedSelfHosted: options.SelfHostedRateGate}
		}
		httpClient = &copyClient
	}
	httpClient = NewClientWithHTTPClient(httpClient).httpClient
	transport := httpClient.Transport.(*governedTransport)
	httpClient, err := withBasicAuth(httpClient, endpoint, options.BasicAuth)
	if err != nil {
		return nil, err
	}
	// Other operations retain the configured redirect policy.
	copyClient := *httpClient
	// The governed transport owns the separate admission and wire deadlines.
	// A client timeout would combine the two and hide the phase that expired.
	copyClient.Timeout = 0
	previousRedirect := copyClient.CheckRedirect
	copyClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if collector, ok := req.Context().Value(requestCollectorKey{}).(*responseCollector); ok &&
			(collector.delivery != nil || collector.directLookup || collector.mandatoryArtistSearch || collector.kind == requestReleaseRecordingBrowse) {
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
	return &Provider{identity: options.ConfigurationIdentity, httpClient: httpClient, endpoint: endpoint, gate: gate, servers: transport.servers}, nil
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
		if !validMBID(to) || strings.EqualFold(to, id) {
			break
		}
		return &EntityReplacementError{Kind: kind, FromMBID: strings.ToLower(id), ToMBID: strings.ToLower(to)}
	default:
		if status == http.StatusTooManyRequests || status >= 500 {
			return nil // Preserve existing temporary-unavailable classification.
		}
		return &httpStatusError{status: status}
	}
	return fmt.Errorf("%w: invalid entity redirect", ErrInvalidResponse)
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

func (p *Provider) callContext(ctx context.Context, kind requestKind) (context.Context, context.CancelFunc, *responseCollector) {
	ctx, cancel := context.WithCancel(ctx)
	collector := &responseCollector{kind: kind}
	return context.WithValue(ctx, requestCollectorKey{}, collector), cancel, collector
}

func (p *Provider) LookupArtist(ctx context.Context, id string) (output LookupResult, failure error) {
	if !validMBID(id) {
		return LookupResult{}, errors.New("invalid musicbrainz artist id")
	}
	ctx, cancel, collector := p.callContext(ctx, requestArtistLookup)
	defer cancel()
	defer finishDelivery(ctx, collector, &output, &failure)
	collector.directLookup = true
	if durableLookupRetries(ctx) {
		defer func() { failure = collector.withFailureDuration(ctx, failure) }()
	}
	if err := p.lookup(ctx, collector, "artist", id, "genres url-rels"); err != nil {
		return LookupResult{}, err
	}
	started := time.Now()
	var artist mb.Artist
	if err := decodeCapturedResponse(collector, &artist); err != nil {
		return LookupResult{}, err
	}
	rawBody := collector.last()
	if err := ValidateLookupPayload("artist", id, rawBody); err != nil {
		return LookupResult{}, ErrInvalidResponse
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rawBody, &raw); err != nil {
		return LookupResult{}, ErrInvalidResponse
	}
	var rawID, name string
	if unmarshalString(raw["id"], &rawID) != nil || !validMBID(rawID) ||
		!strings.EqualFold(rawID, id) || !strings.EqualFold(string(artist.ID), id) {
		return LookupResult{}, ErrInvalidResponse
	}
	if unmarshalString(raw["name"], &name) != nil || name != artist.Name || strings.TrimSpace(name) == "" {
		return LookupResult{}, ErrInvalidResponse
	}
	if _, _, err := parseScore(raw["score"]); err != nil {
		return LookupResult{}, ErrInvalidResponse
	}
	slog.DebugContext(ctx, "musicbrainz direct lookup completed", append([]any{"kind", "artist", "mbid", id, "lookup_parse_duration_ms", time.Since(started).Milliseconds()}, directLookupLogAttrs(ctx)...)...)
	return LookupResult{Entity: projectEntity(raw, rawBody, string(artist.ID), "", artist.Name, artist.Score), Raw: cloneRaw(rawBody)}, nil
}

func (p *Provider) LookupRelease(ctx context.Context, id string) (output LookupResult, failure error) {
	if !validMBID(id) {
		return LookupResult{}, errors.New("invalid musicbrainz release id")
	}
	ctx, cancel, collector := p.callContext(ctx, requestReleaseLookup)
	defer cancel()
	defer finishDelivery(ctx, collector, &output, &failure)
	collector.directLookup = true
	if durableLookupRetries(ctx) {
		defer func() { failure = collector.withFailureDuration(ctx, failure) }()
	}
	if err := p.lookup(ctx, collector, "release", id, "artists artist-credits recordings labels release-groups genres isrcs "+
		"recording-level-rels work-level-rels work-rels artist-rels url-rels"); err != nil {
		return LookupResult{}, err
	}
	started := time.Now()
	var release mb.Release
	if err := decodeCapturedResponse(collector, &release); err != nil {
		return LookupResult{}, err
	}
	rawBody := collector.last()
	if err := ValidateLookupPayload("release", id, rawBody); err != nil {
		return LookupResult{}, ErrInvalidResponse
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rawBody, &raw); err != nil {
		return LookupResult{}, ErrInvalidResponse
	}
	if err := validateLookupEntity(raw, id, string(release.ID), release.Title); err != nil {
		return LookupResult{}, ErrInvalidResponse
	}
	var media []json.RawMessage
	mediaRaw := raw["media"]
	mediaComplete := !isMissingOrNull(mediaRaw) && json.Unmarshal(mediaRaw, &media) == nil
	slog.DebugContext(ctx, "musicbrainz direct lookup completed", append([]any{"kind", "release", "mbid", id, "lookup_parse_duration_ms", time.Since(started).Milliseconds()}, directLookupLogAttrs(ctx)...)...)
	return LookupResult{
		Entity: projectEntity(raw, rawBody, string(release.ID), projectedReleaseTitle(release.Title, raw), "", release.Score),
		Raw:    cloneRaw(rawBody), ReleaseMediaComplete: mediaComplete,
	}, nil
}

func (p *Provider) LookupRecording(ctx context.Context, id string) (output LookupResult, failure error) {
	if !validMBID(id) {
		return LookupResult{}, errors.New("invalid musicbrainz recording id")
	}
	ctx, cancel, collector := p.callContext(ctx, requestRecordingLookup)
	defer cancel()
	defer finishDelivery(ctx, collector, &output, &failure)
	collector.directLookup = true
	if durableLookupRetries(ctx) {
		defer func() { failure = collector.withFailureDuration(ctx, failure) }()
	}
	if err := p.lookup(ctx, collector, "recording", id, "artists artist-credits releases genres isrcs work-level-rels work-rels artist-rels"); err != nil {
		return LookupResult{}, err
	}
	started := time.Now()
	var recording mb.Recording
	if err := decodeCapturedResponse(collector, &recording); err != nil {
		return LookupResult{}, err
	}
	rawBody := collector.last()
	if err := ValidateLookupPayload("recording", id, rawBody); err != nil {
		return LookupResult{}, ErrInvalidResponse
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rawBody, &raw); err != nil {
		return LookupResult{}, ErrInvalidResponse
	}
	if err := validateLookupEntity(raw, id, string(recording.ID), recording.Title); err != nil {
		return LookupResult{}, ErrInvalidResponse
	}
	slog.DebugContext(ctx, "musicbrainz direct lookup completed", append([]any{"kind", "recording", "mbid", id, "lookup_parse_duration_ms", time.Since(started).Milliseconds()}, directLookupLogAttrs(ctx)...)...)
	return LookupResult{Entity: projectEntity(raw, rawBody, string(recording.ID), recording.Title, "", recording.Score), Raw: cloneRaw(rawBody)}, nil
}

func (p *Provider) SearchReleases(ctx context.Context, query string, offset, limit int) (output SearchResult, failure error) {
	ctx, cancel, collector := p.callContext(ctx, requestReleaseSearch)
	defer cancel()
	defer finishDelivery(ctx, collector, &output, &failure)
	if err := validateSearch(query, offset, limit); err != nil {
		return SearchResult{}, err
	}
	params := pageQuery(offset, limit)
	params.Set("query", query)
	params.Set("inc", "artists artist-credits recordings labels release-groups")
	var result mb.SearchReleasesResult
	if err := p.getPage(ctx, collector, "/release/", params, &result); err != nil {
		return SearchResult{}, err
	}
	projected, err := projectSearch(collector.last(), "releases", result.Count, result.Offset, offset, limit, result.Created, result.Releases)
	if err != nil {
		return SearchResult{}, err
	}
	projected.Raw = cloneRaw(collector.last())
	return pickerResult(ctx, "release_search", projected)
}

func (p *Provider) SearchRecordings(ctx context.Context, query string, offset, limit int) (output SearchResult, failure error) {
	ctx, cancel, collector := p.callContext(ctx, requestRecordingSearch)
	defer cancel()
	defer finishDelivery(ctx, collector, &output, &failure)
	if err := validateSearch(query, offset, limit); err != nil {
		return SearchResult{}, err
	}
	params := pageQuery(offset, limit)
	params.Set("query", query)
	params.Set("inc", "artists artist-credits releases")
	var result mb.SearchRecordingsResult
	if err := p.getPage(ctx, collector, "/recording/", params, &result); err != nil {
		return SearchResult{}, err
	}
	projected, err := projectSearch(collector.last(), "recordings", result.Count, result.Offset, offset, limit, result.Created, result.Recordings)
	if err != nil {
		return SearchResult{}, err
	}
	projected.Raw = cloneRaw(collector.last())
	return projected, nil
}

// SearchArtists searches MusicBrainz artists while retaining each provider
// entity's raw representation for downstream sparse normalization.
func (p *Provider) SearchArtists(ctx context.Context, query string, offset, limit int) (output SearchResult, failure error) {
	ctx, cancel, collector := p.callContext(ctx, requestArtistSearch)
	defer cancel()
	defer finishDelivery(ctx, collector, &output, &failure)
	collector.mandatoryArtistSearch, _ = ctx.Value(mandatoryArtistSearchDispatchKey{}).(bool)
	if collector.mandatoryArtistSearch {
		defer func() { failure = collector.withFailureDuration(ctx, failure) }()
	}
	if err := validateSearch(query, offset, limit); err != nil {
		return SearchResult{}, err
	}
	params := pageQuery(offset, limit)
	params.Set("query", query)
	var result mb.SearchArtistsResult
	if err := p.getPage(ctx, collector, "/artist/", params, &result); err != nil {
		return SearchResult{}, err
	}
	projected, err := projectArtistSearch(collector.last(), offset, limit, result)
	if err != nil {
		return SearchResult{}, err
	}
	return pickerResult(ctx, "artist_search", projected)
}

// ValidateArtistSearchPayload verifies the saved page without provider I/O.
func ValidateArtistSearchPayload(payload []byte, offset, limit int) error {
	var result mb.SearchArtistsResult
	if len(payload) > ResponseBodyLimit || json.Unmarshal(payload, &result) != nil {
		return ErrInvalidResponse
	}
	_, err := projectArtistSearch(payload, offset, limit, result)
	return err
}

func projectArtistSearch(payload []byte, offset, limit int, result mb.SearchArtistsResult) (SearchResult, error) {
	projected, err := projectSearch(payload, "artists", result.Count, result.Offset, offset, limit, result.Created, result.Artists)
	if err != nil {
		return SearchResult{}, err
	}
	for index, artist := range result.Artists {
		if projected.Items[index].ID != string(artist.ID) || projected.Items[index].Name != artist.Name {
			return SearchResult{}, errors.New("musicbrainz search response projection mismatch")
		}
	}
	projected.Raw = cloneRaw(payload)
	return projected, nil
}

// ErrInvalidArtistBrowseResponse identifies structurally invalid browse data.
var ErrInvalidArtistBrowseResponse = errors.New("invalid musicbrainz artist browse response")

// BrowseReleasesByArtist returns one provider page of lightweight release
// summaries for an artist. It intentionally does not request tracklists.
func (p *Provider) BrowseReleasesByArtist(ctx context.Context, artistID string, offset, limit int) (SearchResult, error) {
	return p.browseReleases(ctx, requestArtistReleaseBrowse, artistID, offset, limit)
}

// BrowseReleasesByGroup reads membership independently of artist credits.
func (p *Provider) BrowseReleasesByGroup(ctx context.Context, groupID string, offset, limit int) (SearchResult, error) {
	return p.browseReleases(ctx, requestGroupReleaseBrowse, groupID, offset, limit)
}

func (p *Provider) browseReleases(ctx context.Context, kind requestKind, id string, offset, limit int) (output SearchResult, failure error) {
	ctx, cancel, collector := p.callContext(ctx, kind)
	defer cancel()
	defer finishDelivery(ctx, collector, &output, &failure)
	if !validMBID(id) || offset < 0 || limit < 1 || limit > mb.MaxLimit {
		return SearchResult{}, errors.New("invalid musicbrainz release browse parameters")
	}
	params := pageQuery(offset, limit)
	if kind == requestGroupReleaseBrowse {
		params.Set("release-group", id)
		params.Set("inc", "release-groups")
	} else {
		params.Set("artist", id)
		params.Set("inc", "artist-credits labels release-groups")
	}
	var result mb.BrowseReleasesResult
	if err := p.getPage(ctx, collector, "/release/", params, &result); err != nil {
		return SearchResult{}, err
	}
	projected, err := projectBrowseReleases(collector.last(), result.Count, result.Offset, offset, limit, result.Releases)
	if err != nil {
		if kind == requestArtistReleaseBrowse {
			return SearchResult{}, fmt.Errorf("%w: %v", ErrInvalidArtistBrowseResponse, err)
		}
		return SearchResult{}, fmt.Errorf("%w: %v", ErrInvalidResponse, err)
	}
	if kind == requestGroupReleaseBrowse {
		for _, item := range projected.Items {
			var release struct {
				Group struct {
					ID string `json:"id"`
				} `json:"release-group"`
			}
			if json.Unmarshal(item.Raw, &release) != nil || !strings.EqualFold(release.Group.ID, id) {
				return SearchResult{}, fmt.Errorf("%w: unexpected release group", ErrInvalidResponse)
			}
		}
	}
	projected.Raw = cloneRaw(collector.last())
	return pickerResult(ctx, "artist_release_browse", projected)
}

// GenrePage retrieves a page from MusicBrainz' complete genre catalog.
// The response is decoded from the upstream JSON without dropping source names.
func (p *Provider) GenrePage(ctx context.Context, offset, limit int) (output GenrePage, failure error) {
	if offset < 0 || limit < 1 || limit > 100 {
		return GenrePage{}, errors.New("invalid musicbrainz genre page parameters")
	}
	ctx, cancel, collector := p.callContext(ctx, requestGenrePage)
	defer cancel()
	defer finishDelivery(ctx, collector, &output, &failure)
	query := pageQuery(offset, limit)
	query.Set("fmt", "json")
	status, err := p.get(ctx, "/genre/all", query)
	if err != nil {
		return GenrePage{}, err
	}
	if status < 200 || status >= 300 {
		if collector.delivery != nil {
			return GenrePage{}, safeProviderError(ctx)
		}
		return GenrePage{}, fmt.Errorf("musicbrainz returned HTTP %d", status)
	}
	if err := validateCapturedResponse(collector); err != nil {
		return GenrePage{}, err
	}
	var decoded struct {
		Error  json.RawMessage `json:"error"`
		Count  *int            `json:"genre-count"`
		Offset *int            `json:"genre-offset"`
		Genres json.RawMessage `json:"genres"`
	}
	if err := json.Unmarshal(collector.last(), &decoded); err != nil {
		return GenrePage{}, ErrInvalidResponse
	}
	genres, err := DecodeGenres(decoded.Genres)
	if err != nil || decoded.Error != nil || decoded.Count == nil || decoded.Offset == nil || genres == nil || *decoded.Offset != offset {
		return GenrePage{}, ErrInvalidResponse
	}
	// The catalog requires full pages except for the final remainder.
	if offset > *decoded.Count || len(genres) != min(limit, *decoded.Count-offset) {
		return GenrePage{}, ErrInvalidResponse
	}
	seen := make(map[string]bool, len(genres))
	for _, genre := range genres {
		if seen[genre.ID] {
			return GenrePage{}, ErrInvalidResponse
		}
		seen[genre.ID] = true
	}
	return GenrePage{Count: *decoded.Count, Offset: *decoded.Offset, Genres: genres}, nil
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

func pageQuery(offset, limit int) url.Values {
	return url.Values{"offset": {strconv.Itoa(offset)}, "limit": {strconv.Itoa(limit)}}
}

func (p *Provider) lookup(ctx context.Context, collector *responseCollector, kind, id, includes string) (failure error) {
	defer collector.markDispatchFailure(&failure)
	status, err := p.get(ctx, "/"+kind+"/"+id, url.Values{"inc": {includes}})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, errCooldownWrite) {
		return err
	}
	if statusErr := p.lookupStatus(collector, kind, id); statusErr != nil {
		return statusErr
	}
	if err == nil && status != http.StatusOK {
		return safeProviderError(ctx)
	}
	return err
}

func (p *Provider) getPage(ctx context.Context, collector *responseCollector, path string, query url.Values, target any) error {
	status, err := p.get(ctx, path, query)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return safeProviderError(ctx)
	}
	return decodeCapturedResponse(collector, target)
}

// get uses the governed client directly rather than handing request URLs or
// upstream errors to an SDK logger. The transport buffers at most one bounded
// body per attempt under the wire deadline.
func (p *Provider) get(ctx context.Context, path string, query url.Values) (int, error) {
	endpoint := p.endpoint + path + "?" + query.Encode()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, errors.New("create musicbrainz request")
	}
	request.Header.Set("User-Agent", providerUserAgent)
	request.Header.Set("Accept", "application/json")
	collector := ctx.Value(requestCollectorKey{}).(*responseCollector)
	if state, ok := ctx.Value(deliveryKey{}).(*deliveryState); ok {
		status, done, err := p.prepareDelivery(ctx, state, collector, path, query)
		if done {
			return status, err
		}
	}
	response, err := p.httpClient.Do(request)
	if err != nil {
		if errors.Is(err, errCooldownWrite) {
			return 0, errors.Join(errCooldownWrite, safeProviderError(ctx))
		}
		return 0, safeProviderError(ctx)
	}
	// The governed transport has already read and closed the upstream body.
	_ = response.Body.Close()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return response.StatusCode, nil
}

func decodeCapturedResponse(collector *responseCollector, target any) error {
	if err := validateCapturedResponse(collector); err != nil {
		return err
	}
	if err := json.Unmarshal(collector.last(), target); err != nil {
		return ErrInvalidResponse
	}
	return nil
}

func validateCapturedResponse(collector *responseCollector) error {
	body := collector.last()
	if len(bytes.TrimSpace(body)) == 0 {
		return ErrEmptyResponse
	}
	if len(body) > ResponseBodyLimit {
		return fmt.Errorf("%w: body exceeds size limit", ErrInvalidResponse)
	}
	contentType := strings.ToLower(strings.TrimSpace(strings.Split(collector.latestContentType(), ";")[0]))
	if contentType != "application/json" && !strings.HasSuffix(contentType, "+json") {
		return fmt.Errorf("%w: unexpected content type", ErrInvalidResponse)
	}
	return nil
}

func validMBID(value string) bool {
	parsed, err := uuid.Parse(value)
	return err == nil && parsed != uuid.Nil && strings.EqualFold(value, parsed.String())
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

func projectedReleaseTitle(title string, fields map[string]json.RawMessage) string {
	var comment string
	_ = json.Unmarshal(fields["disambiguation"], &comment)
	return domain.ReleaseTitle(title, comment)
}

func projectBrowseReleases(data []byte, count, offset, requestedOffset, limit int, typed []mb.Release) (SearchResult, error) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(data, &envelope); err != nil || len(envelope) == 0 || envelope["error"] != nil {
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
	// Release browse can stop early at the track cap. Callers advance
	// by the actual number of releases, not by the requested limit.
	if len(raws) > min(limit, max(0, count-offset)) || (offset < count && len(raws) == 0) {
		return SearchResult{}, ErrInvalidResponse
	}
	items := make([]Entity, 0, len(raws))
	for index, raw := range raws {
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil || len(fields) == 0 {
			return SearchResult{}, errors.New("invalid musicbrainz release browse entity")
		}
		var id, title string
		if unmarshalString(fields["id"], &id) != nil || !validMBID(id) || !ValidReleaseTagIDs(raw) {
			return SearchResult{}, errors.New("invalid musicbrainz release browse entity id")
		}
		if unmarshalString(fields["title"], &title) != nil {
			return SearchResult{}, errors.New("invalid musicbrainz release browse entity title")
		}
		if id != string(typed[index].ID) || title != typed[index].Title {
			return SearchResult{}, errors.New("musicbrainz release browse response projection mismatch")
		}
		items = append(items, Entity{
			ID: id, Title: projectedReleaseTitle(title, fields), Raw: cloneRaw(raw),
			ArtistCredit: cloneRaw(fields["artist-credit"]), ReleaseEvents: cloneRaw(fields["release-events"]), Labels: cloneRaw(fields["label-info"]),
		})
	}
	return SearchResult{Count: count, Offset: offset, Items: items}, nil
}

func isMissingOrNull(raw json.RawMessage) bool {
	return len(raw) == 0 || strings.TrimSpace(string(raw)) == "null"
}

func validSearchLabel(label string) bool {
	// Browser trim also removes the byte order mark.
	return strings.TrimFunc(label, func(r rune) bool { return r == '\uFEFF' || unicode.IsSpace(r) }) != ""
}

// SearchHits tracks top-level identities within one search page. Nested
// releases can belong to several recordings and Browse has its own contract.
type SearchHits map[string]struct{}

func (seen SearchHits) Accept(id, label string) bool {
	if !validMBID(id) || !validSearchLabel(label) {
		return false
	}
	key := strings.ToLower(id)
	if _, duplicate := seen[key]; duplicate {
		return false
	}
	seen[key] = struct{}{}
	return true
}

// ValidSearchPageSize enforces the client's fixed search window. Paging by
// limit would skip hits after a short interior page.
func ValidSearchPageSize(count, offset, limit, size int) bool {
	if count < 0 || offset < 0 || limit < 1 || limit > mb.MaxLimit {
		return false
	}
	return size == min(limit, max(0, count-offset))
}

func projectSearch[T any](data []byte, key string, count, offset, requestedOffset, limit int, created time.Time, typed []T) (SearchResult, error) {
	var envelope map[string]json.RawMessage
	if offset != requestedOffset || json.Unmarshal(data, &envelope) != nil || len(envelope) == 0 || envelope["error"] != nil {
		return SearchResult{}, ErrInvalidResponse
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
	if !ValidSearchPageSize(count, offset, limit, len(rawEntities)) {
		return SearchResult{}, ErrInvalidResponse
	}
	items := make([]Entity, 0, len(rawEntities))
	seen := make(SearchHits, len(rawEntities))
	for _, raw := range rawEntities {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil || len(fields) == 0 {
			return SearchResult{}, errors.New("invalid musicbrainz search entity")
		}
		var id, title, name string
		if err := unmarshalString(fields["id"], &id); err != nil {
			return SearchResult{}, ErrInvalidResponse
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
			if !seen.Accept(id, name) || title != "" {
				return SearchResult{}, ErrInvalidResponse
			}
		} else if !seen.Accept(id, title) {
			return SearchResult{}, ErrInvalidResponse
		}
		score, scoreSet, err := parseScore(fields["score"])
		if err != nil {
			return SearchResult{}, err
		}
		if key == "recordings" && !validRecordingHitIDs(raw) {
			return SearchResult{}, ErrInvalidResponse
		}
		if key == "releases" {
			if !ValidReleaseTagIDs(raw) {
				return SearchResult{}, ErrInvalidResponse
			}
			title = projectedReleaseTitle(title, fields)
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

var (
	ErrEmptyResponse   = errors.New("musicbrainz returned an empty response")
	ErrInvalidResponse = errors.New("musicbrainz returned an invalid response")
	errNetworkFailure  = errors.New("musicbrainz network request failed")
)

type availabilityError struct {
	reason    string
	code      string
	status    int
	retryable bool
}

func (e *availabilityError) Error() string { return e.reason }
func (*availabilityError) Unwrap() error   { return ErrTemporarilyUnavailable }

// Preserve the boundary between provider failures and errors from admission,
// reservations or storage, even if cancellation masks the transport error.
type dispatchFailure struct{ error }

func (failure dispatchFailure) Unwrap() error { return failure.error }

func (c *responseCollector) markDispatchFailure(failure *error) {
	if *failure == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dispatched {
		*failure = dispatchFailure{*failure}
	}
}

// TerminalRequestFailure includes validation after the HTTP exchange.
func TerminalRequestFailure(err error) bool {
	var dispatched dispatchFailure
	return errors.Is(err, ErrInvalidResponse) || errors.Is(err, ErrEmptyResponse) ||
		errors.As(err, &dispatched) && !RetryableTransportFailure(err)
}

// RetryableTransportFailure requires a dispatched transient failure before
// any HTTP response. Availability alone also covers statuses and body errors.
func RetryableTransportFailure(err error) bool {
	var failure *availabilityError
	return errors.As(err, &failure) && failure.retryable
}

type httpStatusError struct{ status int }

func (failure *httpStatusError) Error() string {
	return fmt.Sprintf("MusicBrainz returned HTTP %d.", failure.status)
}

// MandatoryArtistSearchRetryAfter returns the parsed Retry-After deadline for a
// scoped artist search failure or public cooldown deferral, or zero if absent.
func MandatoryArtistSearchRetryAfter(err error) time.Time {
	var failure *mandatoryArtistSearchRetryAfterError
	if errors.As(err, &failure) {
		return failure.until
	}
	return time.Time{}
}

type mandatoryArtistSearchRetryAfterError struct {
	err   error
	until time.Time
}

func (failure *mandatoryArtistSearchRetryAfterError) Error() string { return failure.err.Error() }
func (failure *mandatoryArtistSearchRetryAfterError) Unwrap() error { return failure.err }

// Keep the scoped transport cause available to errors.As/Is, but do not
// include upstream addresses or resolver messages in the displayed error.
type mandatoryArtistSearchNetworkError struct {
	err   error
	cause error
}

func (failure *mandatoryArtistSearchNetworkError) Error() string { return failure.err.Error() }
func (failure *mandatoryArtistSearchNetworkError) Unwrap() []error {
	return []error{failure.err, failure.cause}
}

// FailureDiagnostic returns only allow-listed provider diagnostics. It never
// renders the original error, the request URL, or any of the response body.
func FailureDiagnostic(err error) (code string, status int, safe string) {
	var unavailable *availabilityError
	var httpFailure *httpStatusError
	switch {
	case errors.As(err, &unavailable):
		return unavailable.code, unavailable.status, unavailable.reason
	case errors.As(err, &httpFailure):
		return "http_status", httpFailure.status, httpFailure.Error()
	case errors.Is(err, ErrEntityNotFound):
		return "not_found", http.StatusNotFound, "MusicBrainz did not find the requested entity (HTTP 404)."
	case errors.Is(err, ErrLookupAdmissionTimeout):
		return "admission_deadline", 0, "The MusicBrainz lookup timed out waiting for provider capacity."
	case errors.Is(err, ErrEmptyResponse):
		return "empty_response", 0, "MusicBrainz returned an empty response."
	case errors.Is(err, ErrInvalidResponse):
		return "invalid_response", 0, "MusicBrainz returned an invalid response."
	case errors.Is(err, errNetworkFailure):
		return "network_failure", 0, "The MusicBrainz network request failed."
	case errors.Is(err, context.Canceled):
		return "cancelled", 0, "The MusicBrainz request was cancelled."
	default:
		return "", 0, ""
	}
}

func (c *responseCollector) withFailureDuration(ctx context.Context, err error) error {
	// A caller cancellation can supersede an exchange result. Do not attach
	// that exchange's duration to the replacement failure.
	if err == nil || ctx.Err() != nil || errors.Is(err, context.Canceled) {
		return err
	}
	code, _, _ := FailureDiagnostic(err)
	var replacement *EntityReplacementError
	if code == "" && !errors.As(err, &replacement) {
		return err
	}
	c.mu.Lock()
	measured, duration := c.wireMeasured, c.wireDuration
	c.mu.Unlock()
	if !measured || duration < 0 || duration.Milliseconds() > int64(deliverydiagnostic.DurationMSMax) {
		return err
	}
	ms := int(duration.Milliseconds())
	return deliverydiagnostic.WithFacts(err, deliverydiagnostic.Facts{
		DurationMS: &ms, DurationBasis: deliverydiagnostic.DurationBasisHTTPExchange,
	})
}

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

func safeProviderError(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if collector, ok := ctx.Value(requestCollectorKey{}).(*responseCollector); ok {
		collector.mu.Lock()
		err, unavailable := collector.preWireError, collector.unavailable
		status, networkFailed, retryAfter := collector.lastStatus, collector.networkFailed, collector.retryAfter
		networkCause := collector.networkCause
		collector.mu.Unlock()
		if err != nil {
			return err
		}
		if !retryAfter.IsZero() {
			var cause error = &httpStatusError{status: status}
			if unavailable != nil {
				cause = unavailable
			}
			return &mandatoryArtistSearchRetryAfterError{err: cause, until: retryAfter}
		}
		if networkCause != nil && (status == 0 || status == http.StatusOK) {
			diagnostic := errNetworkFailure
			switch {
			case unavailable != nil:
				diagnostic = unavailable
			case errors.Is(networkCause, context.Canceled):
				diagnostic = context.Canceled
			}
			return &mandatoryArtistSearchNetworkError{err: diagnostic, cause: networkCause}
		}
		if unavailable != nil {
			return unavailable
		}
		switch {
		case status != 0 && status != http.StatusOK:
			return &httpStatusError{status: status}
		case networkFailed:
			return errNetworkFailure
		case status == http.StatusOK:
			if err := validateCapturedResponse(collector); err != nil {
				return err
			}
			return ErrInvalidResponse
		}
	}
	return errors.New("musicbrainz request failed")
}
