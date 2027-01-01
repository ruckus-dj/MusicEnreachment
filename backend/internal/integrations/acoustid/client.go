// Package acoustid provides the narrow HTTP adapter for AcoustID lookups.
package acoustid

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/provideractivity"

	"github.com/google/uuid"
)

const (
	OfficialEndpoint = "https://api.acoustid.org/v2/lookup"
	RequestTimeout   = 10 * time.Second
	MaxResponseSize  = 4 << 20
	// requestMeta is intentionally space-separated. url.Values.Encode encodes a
	// space as "+", which the AcoustID server decodes back to a space and splits
	// on whitespace (acoustid-server: meta.split()). A literal "+" here would be
	// percent-encoded as "%2B" and decoded as a plus sign, so the server would
	// receive a single unsplit token.
	requestMeta = "recordings releases releasegroups tracks"
	// applicationKeyProbeTrackID is a fixed, well-formed MusicBrainz track ID.
	// AcoustID accepts a track lookup as a probe, so key verification does not
	// need a captured fingerprint, duration, or user data.
	applicationKeyProbeTrackID = "00000000-0000-4000-8000-000000000000"
)

var (
	ErrInvalidInput           = errors.New("invalid AcoustID lookup input")
	ErrRequest                = errors.New("AcoustID lookup request failed")
	ErrResponse               = errors.New("invalid AcoustID lookup response")
	ErrApplicationKeyRejected = errors.New("AcoustID application key was rejected")
	ErrUserKeyRequired        = errors.New("AcoustID user key is required")
	ErrKeysRejected           = errors.New("AcoustID rejected the key verification request")
	errAdmissionDeadline      = errors.New("AcoustID admission deadline")
	errSlotDeadline           = errors.New("AcoustID HTTP slot deadline")
	errRateLimitDeadline      = errors.New("AcoustID rate limit deadline")
	errHTTPDeadline           = errors.New("AcoustID HTTP deadline")
	errEmptyResponse          = errors.New("AcoustID returned an empty response")
)

type httpStatusError struct {
	status int
	code   int
}

// ResponseCode returns only known AcoustID error codes, never upstream text.
func ResponseCode(err error) int {
	var failure httpStatusError
	if errors.As(err, &failure) {
		switch failure.code {
		case 4, 21, 14:
			return failure.code
		}
	}
	return 0
}

func (failure httpStatusError) Error() string {
	if code := ResponseCode(failure); code != 0 {
		return fmt.Sprintf("AcoustID returned HTTP %d (code %d).", failure.status, code)
	}
	return fmt.Sprintf("AcoustID returned HTTP %d.", failure.status)
}
func (failure httpStatusError) Unwrap() error { return ErrResponse }

// FailureDiagnostic never formats an upstream error, response body or URL.
func FailureDiagnostic(err error) (code string, status int, safe string) {
	var failedStatus httpStatusError
	switch {
	case errors.As(err, &failedStatus):
		return "http_status", failedStatus.status, failedStatus.Error()
	case errors.Is(err, errAdmissionDeadline):
		return "admission_deadline", 0, "The AcoustID request timed out waiting for admission."
	case errors.Is(err, errSlotDeadline):
		return "http_slot_deadline", 0, "The AcoustID lookup timed out waiting for an HTTP slot."
	case errors.Is(err, errRateLimitDeadline):
		return "rate_limit_deadline", 0, "The AcoustID lookup timed out waiting for the rate limit."
	case errors.Is(err, errHTTPDeadline):
		return "http_deadline", 0, "The AcoustID HTTP request timed out."
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline", 0, "The AcoustID lookup exceeded its allowed time."
	case errors.Is(err, context.Canceled):
		return "cancelled", 0, "The AcoustID lookup was cancelled."
	case errors.Is(err, errEmptyResponse):
		return "empty_response", 0, "AcoustID returned an empty response."
	case errors.Is(err, ErrResponse):
		return "invalid_response", 0, "AcoustID returned an invalid response."
	case errors.Is(err, ErrRequest):
		return "network_failure", 0, "The AcoustID request could not be completed."
	default:
		return "unknown", 0, "AcoustID lookup failed for an unknown reason."
	}
}

// Waiter is implemented by the shared application-level request limiter.
type Waiter interface {
	Wait(context.Context) error
}

// Client performs one AcoustID lookup per call. It does not retry requests.
type Client struct {
	httpClient *http.Client
	endpoint   string
	waiter     Waiter
	// transportTimeout reports that the HTTP transport bounds each admitted
	// attempt with RequestTimeout. Such a client must leave admission waits
	// (shared limiter slot or 429 cooldown) to the caller's context instead of
	// deriving an earlier deadline.
	transportTimeout bool
}

// LookupResult is unavailable when either key is missing.
type LookupResult struct {
	Available bool            `json:"available"`
	Matches   []Match         `json:"results"`
	Raw       json.RawMessage `json:"raw"`
}

// Match preserves the complete result payload alongside normalized ID lists.
// Score is nil only when the API omitted score; a supplied zero remains non-nil.
type Match struct {
	Score           *float64        `json:"score"`
	RecordingIDs    []string        `json:"recording_ids"`
	ReleaseIDs      []string        `json:"release_ids"`
	ReleaseGroupIDs []string        `json:"release_group_ids"`
	TrackIDs        []string        `json:"track_ids"`
	Raw             json.RawMessage `json:"raw"`
}

// NewClient uses the official API and a bounded-timeout default HTTP client.
func NewClient(client *http.Client, waiter Waiter) *Client {
	return NewClientWithEndpoint(client, waiter, OfficialEndpoint)
}

// NewPublicLookupClient returns a client for background durable lookups on the
// shared AcoustID public budget. Admission follows the caller's context, so a
// shared cooldown wait is not mistaken for a network timeout; RequestTimeout is
// applied only after admission and bounds the dispatch and response body.
func NewPublicLookupClient() *Client {
	return newPublicLookupClient(OfficialEndpoint, NewPublicTransport(nil))
}

// NewClientWithEndpoint allows an HTTP test server to exercise this adapter.
// Production callers should use NewClient and the official endpoint.
func NewClientWithEndpoint(client *http.Client, waiter Waiter, endpoint string) *Client {
	if client == nil {
		client = &http.Client{Timeout: RequestTimeout}
	}
	return &Client{httpClient: client, waiter: waiter, endpoint: endpoint}
}

func newPublicLookupClient(endpoint string, transport http.RoundTripper) *Client {
	return &Client{
		httpClient:       &http.Client{Transport: transport},
		endpoint:         endpoint,
		transportTimeout: true,
	}
}

// Lookup sends both keys in the form body, never in the URL.
func (c *Client) Lookup(ctx context.Context, applicationKey, userKey, fingerprint string, durationSeconds int) (LookupResult, error) {
	if durationSeconds < 0 {
		return LookupResult{}, ErrInvalidInput
	}
	if strings.TrimSpace(applicationKey) == "" || strings.TrimSpace(userKey) == "" {
		return LookupResult{Available: false}, nil
	}

	// AcoustID accepts (and prefers) gzip-compressed POST bodies, but request
	// compression is optional, so the form body is sent uncompressed and no
	// Content-Encoding is set for the request. Only the response is negotiated
	// as gzip via Accept-Encoding and decoded in readResponse.
	form := url.Values{
		"client":      {applicationKey},
		"user":        {userKey},
		"fingerprint": {fingerprint},
		"duration":    {strconv.Itoa(durationSeconds)},
		"meta":        {requestMeta},
	}
	response, err := c.postForm(ctx, form)
	if err != nil {
		return LookupResult{}, err
	}
	if response.statusCode != http.StatusOK {
		return LookupResult{}, response.failure()
	}
	if len(bytes.TrimSpace(response.body)) == 0 {
		return LookupResult{}, errEmptyResponse
	}
	if response.mediaType != "application/json" {
		return LookupResult{}, ErrResponse
	}
	// Derive both raw payloads and normalized IDs from the same safe document.
	data, err := scrubCredentialEcho(response.body, applicationKey, userKey)
	if err != nil {
		return LookupResult{}, ErrResponse
	}
	result, err := parseResponse(data)
	if err != nil {
		return LookupResult{}, ErrResponse
	}
	result.Raw = data
	return result, nil
}

// VerifyKeys performs one fixed track lookup. An empty result is a success.
func (c *Client) VerifyKeys(ctx context.Context, applicationKey, userKey string) error {
	if strings.TrimSpace(applicationKey) == "" || strings.TrimSpace(userKey) == "" {
		return ErrInvalidInput
	}
	response, err := c.postForm(ctx, url.Values{
		"client":  {applicationKey},
		"user":    {userKey},
		"trackid": {applicationKeyProbeTrackID},
	})
	if err != nil {
		return err
	}
	if response.statusCode != http.StatusOK {
		failure := response.failure()
		if response.statusCode == http.StatusBadRequest && ResponseCode(failure) == 0 {
			return errors.Join(ErrKeysRejected, failure)
		}
		return failure
	}
	if response.mediaType != "application/json" {
		return ErrResponse
	}
	// A track ID probe needs only the lookup envelope, not fingerprint metadata.
	var payload struct {
		Status  string      `json:"status"`
		Results []*struct{} `json:"results"`
	}
	if json.Unmarshal(response.body, &payload) != nil || payload.Status != "ok" || payload.Results == nil {
		return ErrResponse
	}
	for _, result := range payload.Results {
		if result == nil {
			return ErrResponse
		}
	}
	return nil
}

type formResponse struct {
	statusCode int
	mediaType  string
	body       []byte
}

type failureKey struct{}

type failureTrace struct {
	mu      sync.Mutex
	step    int
	phase   string
	gotConn int
	writes  int
	reused  bool
	attrs   []any
}

// WithFailureDiagnostics collects only safe WARN fields for one lookup.
// Read them after Lookup returns. Trace callbacks may outlive the request.
func WithFailureDiagnostics(ctx context.Context) (context.Context, func() []any) {
	trace := &failureTrace{phase: "request"}
	return context.WithValue(ctx, failureKey{}, trace), func() []any { return trace.attrs }
}

func (t *failureTrace) hooks() *httptrace.ClientTrace {
	// Parallel dials can report earlier steps after a connection was selected.
	advance := func(step int, phase string) {
		t.mu.Lock()
		defer t.mu.Unlock()
		if step > t.step {
			t.step, t.phase = step, phase
		}
	}
	return &httptrace.ClientTrace{
		DNSStart:          func(httptrace.DNSStartInfo) { advance(1, "dns") },
		ConnectStart:      func(string, string) { advance(2, "connect") },
		TLSHandshakeStart: func() { advance(3, "tls") },
		GotConn: func(info httptrace.GotConnInfo) {
			t.mu.Lock()
			defer t.mu.Unlock()
			t.gotConn++
			t.reused = info.Reused
			if t.step < 4 {
				t.step, t.phase = 4, "write_request"
			}
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			t.mu.Lock()
			defer t.mu.Unlock()
			t.writes++
			if info.Err == nil {
				t.step, t.phase = 5, "response_headers"
			}
		},
	}
}

func (t *failureTrace) record(phase, cause string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	// A replay makes the connection and request phase ambiguous, but a
	// failure observed while reading the returned body still has a known phase.
	replay := t.gotConn > 1 || t.writes > 1
	if phase == "" {
		phase = t.phase
		if replay {
			phase = "request"
		}
	}
	t.attrs = []any{"failure_phase", phase, "failure_cause", cause}
	if !replay && t.gotConn == 1 {
		t.attrs = append(t.attrs, "connection_reused", t.reused)
	}
}

func failureCause(err error) string {
	var dns *net.DNSError
	var timeout net.Error
	switch {
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	case errors.As(err, &dns):
		return "dns"
	case errors.Is(err, syscall.ECONNRESET):
		return "connection_reset"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection_refused"
	case errors.Is(err, syscall.EPIPE):
		return "broken_pipe"
	case errors.Is(err, io.ErrUnexpectedEOF):
		return "unexpected_eof"
	case errors.Is(err, io.EOF):
		return "eof"
	case errors.As(err, &timeout) && timeout.Timeout():
		return "timeout"
	default:
		return "other"
	}
}

// postForm sends one bounded form POST without following redirects and returns
// the status, media type, and response body. Callers map statuses and payloads
// to safe sentinel errors; upstream text never leaves this method.
func (c *Client) postForm(ctx context.Context, form url.Values) (formResponse, error) {
	if !validEndpoint(c.endpoint) {
		return formResponse{}, ErrInvalidInput
	}

	// Bound both the limiter wait and the HTTP request with one deadline so a
	// blocking limiter cannot hang the request. context.WithTimeout keeps the
	// caller's earlier deadline when it is sooner, so an existing caller timeout
	// is preserved rather than extended.
	//
	// A client whose transport bounds admitted attempts itself defers admission
	// entirely to the caller's context, because RequestTimeout starts only after
	// admission. Otherwise a shared 429 cooldown longer than RequestTimeout
	// would make the request fail before it could be sent.
	if !c.transportTimeout {
		timeout := c.httpClient.Timeout
		if timeout <= 0 {
			timeout = RequestTimeout
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	if c.waiter != nil {
		if err := c.waiter.Wait(ctx); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return formResponse{}, errAdmissionDeadline
			}
			if errors.Is(err, context.Canceled) {
				return formResponse{}, context.Canceled
			}
			return formResponse{}, ErrRequest
		}
	}

	// Public transports perform this check inside the shared gate, after
	// cooldown. Direct transports have only the optional waiter above.
	if _, public := c.httpClient.Transport.(publicTransport); !public {
		if err := checkCredentials(ctx); err != nil {
			return formResponse{}, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return formResponse{}, ErrInvalidInput
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Encoding", "gzip")

	// Do not forward a credential-bearing request through a redirect.
	transportClient := *c.httpClient
	if !c.transportTimeout && transportClient.Timeout == 0 {
		transportClient.Timeout = RequestTimeout
	}
	transportClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	trace, _ := ctx.Value(failureKey{}).(*failureTrace)
	if trace != nil {
		req = req.WithContext(httptrace.WithClientTrace(ctx, trace.hooks()))
	}
	response, err := transportClient.Do(req)
	if err != nil {
		if errors.Is(err, ErrCredentialsChanged) {
			return formResponse{}, ErrCredentialsChanged
		}
		// The public limiter can fail before the observed HTTP transport runs.
		if trace != nil && provideractivity.FailedStage(ctx) == provideractivity.StageHTTPRequest {
			trace.record("", failureCause(err))
		}
		return formResponse{}, safeRequestFailure(ctx, err, ErrRequest)
	}
	defer func() { _ = response.Body.Close() }()
	mediaType := strings.ToLower(strings.TrimSpace(strings.SplitN(response.Header.Get("Content-Type"), ";", 2)[0]))
	data, err := readResponse(response, trace)
	if err != nil {
		if response.StatusCode != http.StatusOK {
			return formResponse{statusCode: response.StatusCode}, nil
		}
		return formResponse{}, safeRequestFailure(ctx, err, ErrResponse)
	}
	return formResponse{statusCode: response.StatusCode, mediaType: mediaType, body: data}, nil
}

func safeRequestFailure(ctx context.Context, err, fallback error) error {
	if errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) && ctx.Err() == nil {
		return context.Canceled
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		switch provideractivity.FailedStage(ctx) {
		case provideractivity.StageWaitingHTTPSlot:
			return errSlotDeadline
		case provideractivity.StageWaitingRateLimit:
			return errRateLimitDeadline
		case provideractivity.StageHTTPRequest:
			return errHTTPDeadline
		}
		if ctx.Err() == nil {
			return errHTTPDeadline
		}
		if delivery, ok := provideractivity.DeliveryFromContext(ctx); ok {
			stage, _ := provideractivity.CurrentStage(delivery)
			if stage == provideractivity.StageHTTPRequest {
				return errHTTPDeadline
			}
		}
		return context.DeadlineExceeded
	}
	return fallback
}

func (response formResponse) failure() error {
	failure := httpStatusError{status: response.statusCode}
	if response.mediaType != "application/json" ||
		(response.statusCode != http.StatusBadRequest && response.statusCode != http.StatusTooManyRequests) {
		return failure
	}
	var payload struct {
		Status string `json:"status"`
		Error  struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(response.body, &payload) != nil || payload.Status != "error" {
		return failure
	}
	if payload.Error.Code == 14 {
		failure.code = 14
		return failure
	}
	if response.statusCode == http.StatusBadRequest {
		switch payload.Error.Code {
		case 4:
			failure.code = 4
			return errors.Join(ErrApplicationKeyRejected, failure)
		case 21:
			failure.code = 21
			return errors.Join(ErrUserKeyRequired, failure)
		}
	}
	return failure
}

// LookupDuration matches fpcalc/pyacoustid's positive float-to-int conversion.
// A nonpositive or non-finite duration is insufficient input and must not be
// submitted to AcoustID.
func LookupDuration(savedReportedDuration float64) (int, bool) {
	if math.IsNaN(savedReportedDuration) || math.IsInf(savedReportedDuration, 0) || savedReportedDuration <= 0 || savedReportedDuration >= float64(math.MaxInt) {
		return 0, false
	}
	duration := int(savedReportedDuration)
	return duration, duration > 0
}

func scrubCredentialEcho(data []byte, applicationKey, userKey string) (json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil || len(bytes.TrimSpace(data[decoder.InputOffset():])) != 0 {
		return nil, ErrResponse
	}
	// An upstream diagnostic can echo the original form before URL decoding.
	clientForm, userForm := url.QueryEscape(applicationKey), url.QueryEscape(userKey)
	// Redact the whole scalar, including overlapping keys and their suffixes.
	secrets := []string{applicationKey, userKey, clientForm, userForm}
	redact := func(text string) string {
		for _, secret := range secrets {
			if strings.Contains(text, secret) {
				return "[REDACTED]"
			}
		}
		return text
	}
	clean, err := json.Marshal(redactJSON(value, redact))
	if err != nil {
		return nil, ErrResponse
	}
	for _, secret := range secrets {
		if bytes.Contains(clean, []byte(secret)) {
			return nil, ErrResponse
		}
	}
	return clean, nil
}

func redactJSON(value any, redact func(string) string) any {
	switch item := value.(type) {
	case map[string]any:
		clean := make(map[string]any, len(item))
		for key, child := range item {
			clean[redact(key)] = redactJSON(child, redact)
		}
		return clean
	case []any:
		for index, child := range item {
			item[index] = redactJSON(child, redact)
		}
		return item
	case string:
		return redact(item)
	}
	return value
}

func validEndpoint(endpoint string) bool {
	parsed, err := url.Parse(endpoint)
	return err == nil && (parsed.Scheme == "https" || parsed.Scheme == "http") && parsed.Host != "" && parsed.User == nil && parsed.RawQuery == "" && parsed.Fragment == ""
}

func readResponse(response *http.Response, trace *failureTrace) ([]byte, error) {
	var source io.Reader = response.Body
	if strings.EqualFold(strings.TrimSpace(response.Header.Get("Content-Encoding")), "gzip") {
		reader, err := gzip.NewReader(response.Body)
		if err != nil {
			trace.record("gzip_header", failureCause(err))
			return nil, err
		}
		defer func() { _ = reader.Close() }()
		source = reader
	} else if encoding := response.Header.Get("Content-Encoding"); encoding != "" && !strings.EqualFold(encoding, "identity") {
		trace.record("body_read", "unsupported_encoding")
		return nil, errors.New("unsupported content encoding")
	}
	data, err := io.ReadAll(io.LimitReader(source, MaxResponseSize+1))
	if err != nil || len(data) > MaxResponseSize {
		if err != nil {
			trace.record("body_read", failureCause(err))
		} else {
			trace.record("body_read", "too_large")
		}
		return nil, errors.New("response unavailable")
	}
	return data, nil
}

type rawResponse struct {
	Status  string          `json:"status"`
	Results json.RawMessage `json:"results"`
}

func parseResponse(data []byte) (LookupResult, error) {
	var raw rawResponse
	if err := json.Unmarshal(data, &raw); err != nil {
		return LookupResult{}, err
	}
	if raw.Status != "ok" || len(raw.Results) == 0 || string(raw.Results) == "null" {
		return LookupResult{}, errors.New("API status is not ok")
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw.Results, &items); err != nil || items == nil {
		return LookupResult{}, errors.New("invalid results")
	}
	result := LookupResult{Available: true, Matches: make([]Match, 0, len(items))}
	for _, item := range items {
		match, err := parseMatch(item)
		if err != nil {
			return LookupResult{}, err
		}
		result.Matches = append(result.Matches, match)
	}
	return result, nil
}

func parseMatch(data json.RawMessage) (Match, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		return Match{}, errors.New("invalid result")
	}
	match := Match{Raw: append(json.RawMessage(nil), data...)}
	if scoreRaw, exists := fields["score"]; exists {
		if bytes.Equal(bytes.TrimSpace(scoreRaw), []byte("null")) {
			return Match{}, errors.New("invalid score")
		}
		var score float64
		if err := json.Unmarshal(scoreRaw, &score); err != nil || math.IsNaN(score) || math.IsInf(score, 0) || score < 0 || score > 1 {
			return Match{}, errors.New("invalid score")
		}
		match.Score = &score
	}
	var recordings []json.RawMessage
	if value, exists := fields["recordings"]; exists && string(value) != "null" {
		if err := json.Unmarshal(value, &recordings); err != nil {
			return Match{}, errors.New("invalid recordings")
		}
	}
	for _, recording := range recordings {
		var item map[string]json.RawMessage
		if err := json.Unmarshal(recording, &item); err != nil || item == nil {
			return Match{}, errors.New("invalid recording")
		}
		match.RecordingIDs = appendValidID(match.RecordingIDs, item["id"])
		for _, field := range []struct {
			name        string
			destination *[]string
		}{{"releases", &match.ReleaseIDs}, {"releasegroups", &match.ReleaseGroupIDs}, {"tracks", &match.TrackIDs}} {
			if err := collectNestedIDs(recording, field.name, field.destination); err != nil {
				return Match{}, errors.New("invalid recording identifiers")
			}
		}
	}
	return match, nil
}

func collectNestedIDs(data json.RawMessage, field string, destination *[]string) error {
	var value any
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	return walkIDs(value, field, destination)
}

func walkIDs(value any, field string, destination *[]string) error {
	switch value := value.(type) {
	case map[string]any:
		keys := make([]string, 0, len(value))
		for key := range value {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			child := value[key]
			if key == field {
				items, ok := child.([]any)
				if !ok && child != nil {
					return errors.New("identifier collection is not an array")
				}
				for _, item := range items {
					entity, ok := item.(map[string]any)
					if !ok {
						return errors.New("identifier entry is not an object")
					}
					if id, ok := entity["id"].(string); ok {
						*destination = appendValidID(*destination, json.RawMessage(strconv.Quote(id)))
					}
					if err := walkIDs(entity, field, destination); err != nil {
						return err
					}
				}
				continue
			}
			if err := walkIDs(child, field, destination); err != nil {
				return err
			}
		}
	case []any:
		for _, child := range value {
			if err := walkIDs(child, field, destination); err != nil {
				return err
			}
		}
	}
	return nil
}

func appendValidID(destination []string, raw json.RawMessage) []string {
	var id string
	if json.Unmarshal(raw, &id) != nil || !validMBID(id) {
		return destination
	}
	for _, existing := range destination {
		if strings.EqualFold(existing, id) {
			return destination
		}
	}
	return append(destination, id)
}

func validMBID(id string) bool {
	parsed, err := uuid.Parse(id)
	return err == nil && len(id) == 36 && parsed != uuid.Nil && strings.EqualFold(id, parsed.String())
}
