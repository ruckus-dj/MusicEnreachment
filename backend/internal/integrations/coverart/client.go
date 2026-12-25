// Package coverart retrieves release cover-art metadata and original image
// bytes from Cover Art Archive.
package coverart

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/providerpool"
	"github.com/ruckus/MusicEnreachment/backend/internal/provideractivity"
)

var requestPool = providerpool.New(1, 0)

// RequestPoolUsage reports the shared Cover Art Archive transport budget.
func RequestPoolUsage() (busy, limit, waiting int) { return requestPool.Usage() }

// SetRequestPoolObserver observes changes to the shared transport budget.
func SetRequestPoolObserver(observer func()) { requestPool.SetChangeObserver(observer) }

// WithFirstCoverPriority gives an automatic first-cover request the next
// available CAA permit ahead of ordinary queued requests. The priority stays
// local to the process and applies to all HTTP hops in the request chain.
func WithFirstCoverPriority(ctx context.Context) context.Context {
	return requestPool.WithPriority(ctx)
}

const (
	officialEndpoint = "https://coverartarchive.org"

	// maxReleaseListingBytes bounds the release JSON read into memory.
	maxReleaseListingBytes = 1 << 20
	// maxReleaseImages bounds the number of entries considered from one listing.
	maxReleaseImages = 500
	// maxOriginalBytes matches the application's existing inbound original
	// bound. It keeps a hostile Content-Range total from turning a resume into an
	// unbounded allocation.
	maxOriginalBytes = 64 << 20
)

// Client downloads release cover-art listings and original images for validated
// release MBIDs.
type Client struct {
	httpClient *http.Client
	base       http.RoundTripper
	endpoint   string
}

// Image is one approved Cover Art Archive entry for a release. ThumbnailURL is
// always derived from the configured provider endpoint rather than copied from
// the upstream response.
type Image struct {
	ID           string
	Front        bool
	Back         bool
	Types        []string
	Comment      string
	OriginalURL  string
	ThumbnailURL string
}

// Result describes an original written to the caller's writer, or an already
// verified original accepted by the cache callback. On error it may report
// partial progress and still carry the terminal request reservation.
type Result struct {
	Found      bool
	MIME       string
	Size       int64
	SHA256     string
	OriginalID string // Set only if a canonical redirect proves the original's identity.
	ETag       string // Set from a strong response validator when one is present.
	Total      int64  // Complete original size when a response or resume proves it.
	Reused     bool   // No image bytes were written.
	// Witness identifies the exact checkpoint observed by this attempt, if any.
	// InvalidateResume means the response contradicted that checkpoint.
	Witness          ResumeWitness `json:"-"`
	InvalidateResume bool          `json:"-"`
	// OriginalRequest is the final reservation, if any, even on failure. The
	// caller settles it after deciding the durable outcome of the download.
	OriginalRequest OriginalRequest `json:"-"`
	// OriginalExchange belongs only to OriginalRequest, never a refunded
	// redirect. Zero status means no eligible terminal headers were observed.
	OriginalExchange *OriginalExchange `json:"-"`
}

// OriginalExchange measures the terminal hop separately from earlier
// redirects, admission, and database settlement.
type OriginalExchange struct {
	HTTPStatus int
	Elapsed    time.Duration
}

// ResumeWitness identifies one loaded checkpoint generation without its bytes.
// The zero value means no exact checkpoint was observed.
type ResumeWitness struct {
	ImageID    string
	MIME       string
	Generation string
}

// Resume is a verified prefix of one canonical archive.org original. It is only
// valid for the exact image identity and MIME named by its callbacks.
type Resume struct {
	ImageID string
	MIME    string
	ETag    string
	Total   int64
	Data    []byte
	Witness ResumeWitness
}

// ResumeHooks expose durable progress to the caller. Load returns a previously
// verified prefix and its witness for the exact image and MIME.
type ResumeHooks struct {
	Load func(context.Context, string, string) (Resume, bool, error)
}

// CanonicalOriginal is the identity proved by an exact CAA endpoint redirect.
type CanonicalOriginal struct {
	ReleaseMBID string
	ID          string
	MIME        string
}

// ErrOriginalDeferred is neither an absence nor a cache hit: the caller chose
// not to send the original GET after the endpoint proved its identity.
var ErrOriginalDeferred = errors.New("cover art original deferred after canonical redirect")

// ErrOriginalRestartRequired means the rejected Range debit was consumed and
// its exact checkpoint invalidated. No unconditional fallback was requested.
var ErrOriginalRestartRequired = errors.New("cover art original requires a fresh request after rejected range")

// RateLimitError reports a gallery listing or original 429 without exposing
// raw headers, URLs, or response bodies. RetryAfter is zero if no hint is usable.
type RateLimitError struct {
	RetryAfter time.Time
}

func (*RateLimitError) Error() string { return coverArtHTTPStatus(http.StatusTooManyRequests).Error() }

func (*RateLimitError) Unwrap() error { return coverArtHTTPStatus(http.StatusTooManyRequests) }

func (*RateLimitError) ProviderHTTPStatus() int { return http.StatusTooManyRequests }

func coverArtHTTPStatus(status int) provideractivity.HTTPStatusError {
	return provideractivity.HTTPStatusError{Description: "cover art provider returned status", Status: status}
}

func rateLimitError(response *http.Response) *RateLimitError {
	return &RateLimitError{RetryAfter: parseRetryAfter(response.Header.Values("Retry-After"), time.Now())}
}

// Options carries optional cache, resume and request-budget behavior.
type Options struct {
	Reuse  func(context.Context, string, string) (bool, error)
	Resume ResumeHooks
	// ReserveOriginal runs after slot admission and before each original GET.
	// It receives the requested gallery ID, or the proven front original ID
	// (empty when unproven). Only a non-nil reservation and nil error authorize
	// dispatch.
	ReserveOriginal func(ctx context.Context, originalID string) (OriginalRequest, error)
	// ObserveOriginalAttempt reports a body-capable, budgeted exchange that
	// retained proof, even if it timed out or only produced partial bytes.
	ObserveOriginalAttempt func(CanonicalOriginal)
	// DeferOriginal can stop at the canonical redirect, before loading a
	// checkpoint or requesting the original. Cache reuse takes precedence.
	DeferOriginal func(CanonicalOriginal) bool
	// YieldOnRangeRejection reports ErrOriginalRestartRequired after a confirmed
	// exact invalidation instead of doing an immediate unconditional GET. This
	// opt-in mode also exposes RateLimitError for original 429 responses.
	// DownloadFrontWithOptions ignores this option.
	YieldOnRangeRejection bool
	// RequireExactImageRedirects only follows redirects that keep naming the
	// requested numbered original. DownloadFrontWithOptions ignores it.
	RequireExactImageRedirects bool
}

// OriginalRequest is a provisional debit for one provider exchange. Refund
// releases a redirect-only or undispatched debit; Consume settles a dispatched
// debit without any verified original outcome.
type OriginalRequest interface {
	Refund(context.Context) error
	Consume(context.Context) error
}

// OriginalRequestInvalidator settles a dispatched range against its exact
// checkpoint. Only a confirmed live settlement authorizes a fallback.
type OriginalRequestInvalidator interface {
	ConsumeWithInvalidation(context.Context, ResumeWitness) (settled bool, err error)
}

// originalRequestRangeObserver lets a durable caller settle the rejected
// range with its own observation before any separate fallback claim.
type originalRequestRangeObserver interface {
	ConsumeRejectedRange(context.Context, ResumeWitness, *OriginalExchange) (bool, error)
}

type releaseListing struct {
	// Images is a pointer so a missing or null field is distinguishable from an
	// explicit empty array. Only the explicit empty array means "no images".
	Images *[]releaseListingImage `json:"images"`
}

type releaseListingImage struct {
	// ID arrives as a JSON number in current listings and as a string in older
	// ones. The raw token is kept so 64-bit digits are never rounded through
	// float64.
	ID       json.RawMessage `json:"id"`
	Approved *bool           `json:"approved"`
	Front    bool            `json:"front"`
	Back     bool            `json:"back"`
	Types    []string        `json:"types"`
	Comment  string          `json:"comment"`
}

// NewClient uses the official Cover Art Archive endpoint.
func NewClient(client *http.Client) *Client {
	return newClient(client, officialEndpoint, "")
}

func newClient(client *http.Client, endpoint, testHost string) *Client {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	} else {
		clone := *client
		client = &clone
	}
	base := client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	client.Transport = requestPool.Transport(provideractivity.ObserveTransport(base))
	previousRedirect := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 || !allowedRedirect(req.URL, testHost) {
			return errors.New("cover art redirect is not allowlisted")
		}
		if previousRedirect != nil {
			return previousRedirect(req, via)
		}
		return nil
	}
	return &Client{httpClient: client, base: base, endpoint: endpoint}
}

// ListImages returns the approved images for a validated release MBID in
// upstream order. Entries with an explicitly false approval are ignored;
// entries that omit the field are retained. IDs may arrive as legacy JSON
// strings or canonical JSON numbers; both keep their exact decimal digits.
// Duplicate image IDs are skipped. A
// malformed or non-positive ID on an approved entry is a retryable error rather
// than a silent omission, so a broken nonempty listing can never be mistaken
// for a definitive empty one. A missing or null images field is rejected; an
// explicit empty array is a definitive absence. A 404 on the exact request
// yields an empty list, while a 404 reached through a redirect is a temporary
// provider error.
func (c *Client) ListImages(ctx context.Context, releaseMBID string) ([]Image, error) {
	if !validUUID(releaseMBID) {
		return nil, errors.New("invalid cover art release UUID")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint+"/release/"+strings.ToLower(releaseMBID), nil)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, errors.New("create cover art listing request")
	}
	request.Header.Set("Accept", "application/json")
	response, err := c.httpClient.Do(request)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, errors.New("cover art listing request failed")
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode == http.StatusNotFound {
		if !definitiveNotFound(request, response) {
			return nil, provideractivity.HTTPStatusError{Description: "redirected cover art listing returned status", Status: response.StatusCode}
		}
		return []Image{}, nil
	}
	if response.StatusCode == http.StatusTooManyRequests {
		return nil, rateLimitError(response)
	}
	if response.StatusCode != http.StatusOK {
		return nil, coverArtHTTPStatus(response.StatusCode)
	}
	mime := strings.ToLower(strings.TrimSpace(strings.Split(response.Header.Get("Content-Type"), ";")[0]))
	if mime != "application/json" {
		return nil, provideractivity.ResponseFailure{Code: "invalid_response", Message: "cover art provider returned an unsupported listing type"}
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxReleaseListingBytes+1))
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, provideractivity.ResponseFailure{Code: "network_error", Message: "read cover art release listing"}
	}
	if len(raw) > maxReleaseListingBytes {
		return nil, errors.New("cover art release listing is too large")
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, provideractivity.ResponseFailure{Code: "empty_response", Message: "cover art release listing is empty"}
	}
	var listing releaseListing
	if err := json.Unmarshal(raw, &listing); err != nil {
		return nil, provideractivity.ResponseFailure{Code: "invalid_response", Message: "invalid cover art release listing"}
	}
	if listing.Images == nil {
		return nil, errors.New("cover art release listing is missing images")
	}
	if len(*listing.Images) > maxReleaseImages {
		return nil, errors.New("cover art release listing has too many images")
	}
	images := make([]Image, 0, len(*listing.Images))
	seen := make(map[string]struct{}, len(*listing.Images))
	for _, entry := range *listing.Images {
		if entry.Approved != nil && !*entry.Approved {
			continue
		}
		id, ok := listingImageID(entry.ID)
		if !ok {
			return nil, errors.New("cover art release listing has an invalid image ID")
		}
		if _, duplicate := seen[id]; duplicate {
			continue
		}
		seen[id] = struct{}{}
		// Official thumbnails are always JPEG, including for PNG originals, and
		// are addressed by a fixed, derived path. Upstream thumbnail URLs are
		// never fetched or returned.
		originalURL := c.endpoint + "/release/" + strings.ToLower(releaseMBID) + "/" + id
		images = append(images, Image{
			ID:           id,
			Front:        entry.Front,
			Back:         entry.Back,
			Types:        append([]string(nil), entry.Types...),
			Comment:      entry.Comment,
			OriginalURL:  originalURL,
			ThumbnailURL: originalURL + "-250.jpg",
		})
	}
	return images, nil
}

// DownloadFront writes the original PNG/JPEG bytes for releaseUUID to destination.
// On any error the destination may contain partial bytes and must be discarded by
// the caller. The client never creates or owns destination paths.
func (c *Client) DownloadFront(ctx context.Context, releaseUUID string, destination io.Writer) (Result, error) {
	return c.DownloadFrontWithCache(ctx, releaseUUID, destination, nil)
}

// DownloadFrontWithCache lets reuse accept an already verified copy of the
// original named by the exact front endpoint. If reuse declines, the same GET
// follows the redirect and streams the original.
func (c *Client) DownloadFrontWithCache(
	ctx context.Context,
	releaseUUID string,
	destination io.Writer,
	reuse func(ctx context.Context, imageID, mime string) (bool, error),
) (Result, error) {
	return c.DownloadFrontWithOptions(ctx, releaseUUID, destination, Options{Reuse: reuse})
}

// DownloadFrontWithOptions is DownloadFrontWithCache with optional durable
// progress. A reused cached original wins over resume; otherwise the exact
// canonical original may continue from a previously verified prefix.
func (c *Client) DownloadFrontWithOptions(ctx context.Context, releaseUUID string, destination io.Writer, options Options) (Result, error) {
	if !validUUID(releaseUUID) {
		return Result{}, errors.New("invalid cover art release UUID")
	}
	options.YieldOnRangeRejection = false
	options.RequireExactImageRedirects = false
	return c.download(ctx, strings.ToLower(releaseUUID), "front", destination, options)
}

// DownloadImage writes the original PNG/JPEG bytes for one validated numeric
// image ID on a validated release MBID to destination. Only the fixed provider
// path is requested; callers cannot supply a URL. On any error the destination
// may contain partial bytes and must be discarded by the caller.
func (c *Client) DownloadImage(ctx context.Context, releaseMBID, imageID string, destination io.Writer) (Result, error) {
	return c.DownloadImageWithOptions(ctx, releaseMBID, imageID, destination, Options{})
}

// DownloadImageWithOptions is DownloadImage with optional durable progress for
// the exact canonical original.
func (c *Client) DownloadImageWithOptions(ctx context.Context, releaseMBID, imageID string, destination io.Writer, options Options) (Result, error) {
	if !validUUID(releaseMBID) {
		return Result{}, errors.New("invalid cover art release UUID")
	}
	id, ok := positiveImageID(imageID)
	if !ok {
		return Result{}, errors.New("invalid cover art image ID")
	}
	return c.download(ctx, strings.ToLower(releaseMBID), id, destination, options)
}

var errResumeRejected = errors.New("cover art resume was rejected")

func (c *Client) download(
	ctx context.Context,
	mbid, name string,
	destination io.Writer,
	options Options,
) (Result, error) {
	if destination == nil {
		return Result{}, errors.New("cover art destination is unavailable")
	}
	client := *c.httpClient
	if client.Timeout > 0 {
		// Share the full request deadline with a cache lookup in CheckRedirect.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, client.Timeout)
		defer cancel()
		client.Timeout = 0
	}
	result, err := c.downloadAttempt(ctx, &client, mbid, name, destination, options, true)
	if !errors.Is(err, errResumeRejected) {
		return result, err
	}
	// A rejected range never writes to the destination. Settle its own debit
	// and exact checkpoint before attempting one unconditional GET.
	invalidator, ok := result.OriginalRequest.(OriginalRequestInvalidator)
	if !ok || result.Witness == (ResumeWitness{}) {
		return result, err
	}
	var settled bool
	settleErr := settleOriginalRequest(ctx, func(ctx context.Context) error {
		var err error
		if observer, ok := invalidator.(originalRequestRangeObserver); ok {
			settled, err = observer.ConsumeRejectedRange(ctx, result.Witness, result.OriginalExchange)
		} else {
			settled, err = invalidator.ConsumeWithInvalidation(ctx, result.Witness)
		}
		return err
	})
	// Do not retry an uncertain settlement or take action on a stale claim.
	result.OriginalRequest = nil
	result.OriginalExchange = nil
	if settleErr != nil {
		return result, fmt.Errorf("consume rejected cover art range request: %w", settleErr)
	}
	if !settled {
		return result, err
	}
	result.InvalidateResume = false
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if options.YieldOnRangeRejection {
		return result, ErrOriginalRestartRequired
	}
	return c.downloadAttempt(ctx, &client, mbid, name, destination, options, false)
}

func (c *Client) downloadAttempt(
	ctx context.Context,
	client *http.Client,
	mbid, name string,
	destination io.Writer,
	options Options,
	allowResume bool,
) (result Result, failure error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint+"/release/"+mbid+"/"+name, nil)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return Result{}, ctxErr
		}
		return Result{}, errors.New("create cover art request")
	}
	request.Header.Set("Accept", "image/png, image/jpeg")
	if options.Resume.Load != nil {
		// Range offsets and Content-Length describe the identity-coded bytes.
		// Disable transparent compression in the opt-in resume path.
		request.Header.Set("Accept-Encoding", "identity")
	}
	var budget *originalRequestTransport
	var responseBodyElapsed *time.Duration
	defer func() {
		facts := deliverydiagnostic.FactsOf(failure)
		switch facts.Action {
		case deliverydiagnostic.ActionReadCoverBody, deliverydiagnostic.ActionWriteCoverBody:
			if responseBodyElapsed != nil {
				failure = deliverydiagnostic.WithFacts(failure, deliverydiagnostic.Facts{
					DurationMS: new(int(responseBodyElapsed.Milliseconds())), DurationBasis: deliverydiagnostic.DurationBasisResponseBody,
				})
			}
		}
	}()
	if options.ReserveOriginal != nil {
		budget = &originalRequestTransport{base: c.base, reserve: options.ReserveOriginal}
		if name != "front" {
			budget.originalID = name
		}
		client.Transport = requestPool.Transport(budget)
		defer func() {
			result.OriginalRequest = budget.pending
			if budget.pending != nil && !budget.started.IsZero() {
				status := budget.httpStatus
				if status < 200 || status >= 600 || status >= 300 && status < 400 {
					status = 0
				}
				result.OriginalExchange = &OriginalExchange{HTTPStatus: status, Elapsed: time.Since(budget.started)}
			}
		}()
	}
	var originalID, originalMIME string
	var reused, deferred bool
	var mimeContradicted bool
	var reuseErr, resumeErr error
	var resume *Resume
	var witness ResumeWitness
	canonical := func() CanonicalOriginal {
		return CanonicalOriginal{ReleaseMBID: mbid, ID: originalID, MIME: originalMIME}
	}
	defer func() {
		result.Witness = witness
		proven := originalID != "" && !mimeContradicted
		if options.ObserveOriginalAttempt != nil && proven && budget != nil && budget.bodyCapable {
			options.ObserveOriginalAttempt(canonical())
		}
	}()
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		redirectErr := c.httpClient.CheckRedirect(next, via)
		// Only the first response to the exact CAA endpoint can establish
		// identity. Later redirects must keep naming the same file.
		if len(via) > 1 && originalID != "" && !sameArchiveOriginal(next.URL, mbid, originalID, originalMIME) {
			originalID, originalMIME = "", ""
			resume = nil
			witness = ResumeWitness{}
			next.Header.Del("Range")
			next.Header.Del("If-Range")
		}
		if redirectErr != nil {
			return redirectErr
		}
		if options.RequireExactImageRedirects {
			target := next.URL
			if len(via) > 1 {
				target = via[1].URL // The first canonical archive redirect.
			}
			id, mime := archiveOriginal(target, mbid)
			if id != name || !sameArchiveOriginal(next.URL, mbid, name, mime) {
				return errors.New("cover art redirect does not name the requested original")
			}
		}
		if budget != nil {
			// A valid redirect that would be followed, including a canonical
			// redirect short-circuited by reuse, cannot supply the original.
			if err := budget.refund(ctx); err != nil {
				return err
			}
			if name == "front" {
				defer func() { budget.originalID = originalID }()
			}
		}
		if len(via) > 1 {
			if allowResume && resume != nil {
				// Go rebuilds each redirect from the initial request headers, so
				// the Range and If-Range set on the previous hop must be repeated.
				next.Header.Set("Range", fmt.Sprintf("bytes=%d-", len(resume.Data)))
				next.Header.Set("If-Range", resume.ETag)
			}
			return nil
		}
		if next.Response == nil || next.Response.StatusCode != http.StatusTemporaryRedirect {
			return nil
		}
		id, mime := archiveOriginal(next.URL, mbid)
		if id == "" || (name != "front" && name != id) {
			return nil
		}
		originalID, originalMIME = id, mime
		if options.Reuse != nil {
			reused, reuseErr = options.Reuse(ctx, id, mime)
			if reuseErr != nil || reused {
				return http.ErrUseLastResponse
			}
		}
		if options.DeferOriginal != nil && options.DeferOriginal(canonical()) {
			deferred = true
			return http.ErrUseLastResponse
		}
		if options.Resume.Load != nil {
			loaded, found, err := options.Resume.Load(ctx, id, mime)
			if err != nil {
				resumeErr = err
				return http.ErrUseLastResponse
			}
			if found && loaded.Witness.matches(id, mime) {
				witness = loaded.Witness
				if validResume(loaded, id, mime) {
					if !allowResume {
						// Observe the exact generation again for a full save,
						// but never send Range on the fallback.
						loaded.Data = nil
					}
					resume = &loaded
				}
				if allowResume && resume != nil {
					next.Header.Set("Range", fmt.Sprintf("bytes=%d-", len(loaded.Data)))
					next.Header.Set("If-Range", loaded.ETag)
				}
			}
		}
		return nil
	}
	response, err := client.Do(request)
	if err != nil {
		if budget != nil && budget.err != nil {
			// Preserve the callback error (e.g. budget denied) without returning
			// the provider URL that http.Client attaches to its errors.
			return Result{}, budget.err
		}
		cause := errors.New("cover art request failed")
		if ctxErr := ctx.Err(); ctxErr != nil {
			cause = ctxErr
		}
		reason := "invalid_response" // e.g. a rejected redirect, not its HTTP status.
		switch {
		case budget != nil && budget.failure != "":
			reason = budget.failure
		case ctx.Err() != nil:
			reason = coverHTTPFailureReason(ctx.Err())
		case response == nil:
			reason = coverHTTPFailureReason(err)
		}
		return Result{}, deliverydiagnostic.WithFacts(cause, deliverydiagnostic.Facts{
			Reason: reason, Stage: deliverydiagnostic.StageHTTPRequest,
			Action: deliverydiagnostic.ActionProviderRequest, Role: deliverydiagnostic.RoleCoverOriginal,
		})
	}
	defer func() { _ = response.Body.Close() }()
	if originalID != "" && (response.StatusCode == http.StatusOK || response.StatusCode == http.StatusPartialContent) {
		mimeContradicted = responseMIME(response) != originalMIME
	}
	if resumeErr != nil {
		return Result{}, fmt.Errorf("load cover art resume: %w", resumeErr)
	}
	if reuseErr != nil {
		return Result{}, fmt.Errorf("reuse cover art original: %w", reuseErr)
	}
	if reused {
		return Result{Found: true, OriginalID: originalID, MIME: originalMIME, Reused: true}, nil
	}
	if deferred {
		return Result{}, ErrOriginalDeferred
	}
	if response.StatusCode == http.StatusNotFound {
		if !definitiveNotFound(request, response) {
			return Result{}, deliverydiagnostic.WithFacts(errors.New("cover art original not found after redirect"),
				deliverydiagnostic.Facts{Reason: "http_status", Stage: deliverydiagnostic.StageHTTPRequest,
					Action: deliverydiagnostic.ActionProviderRequest, Role: deliverydiagnostic.RoleCoverOriginal, HTTPStatus: http.StatusNotFound})
		}
		return Result{Found: false}, nil
	}
	switch response.StatusCode {
	case http.StatusOK:
		// Never prepend old bytes to a 200. The caller settles any exact
		// invalidation together with the outcome of this request.
		if len(response.Header.Values("Content-Range")) != 0 ||
			(options.Resume.Load != nil && !identityResponse(response)) {
			return Result{OriginalID: originalID, MIME: originalMIME, InvalidateResume: resume != nil},
				errors.New("cover art provider returned an invalid full response")
		}
		started := time.Now()
		result, err := c.finishCompleteResponse(ctx, destination, response, originalID, originalMIME)
		responseBodyElapsed = new(time.Since(started))
		result.InvalidateResume = resume != nil && (!sameCompleteRepresentation(response, *resume) ||
			errors.Is(err, errInvalidImagePrefix))
		return result, err
	case http.StatusPartialContent:
		if resume == nil || !allowResume {
			return Result{}, errors.New("cover art provider returned an unrequested partial response")
		}
		started := time.Now()
		result, err := c.finishResumedResponse(ctx, destination, response, *resume, originalID, originalMIME)
		responseBodyElapsed = new(time.Since(started))
		if errors.Is(err, errResumeRejected) {
			result.InvalidateResume = true
		}
		return result, err
	case http.StatusRequestedRangeNotSatisfiable:
		if resume != nil && allowResume {
			return Result{OriginalID: originalID, MIME: originalMIME, InvalidateResume: true}, errResumeRejected
		}
		return Result{}, coverArtHTTPStatus(response.StatusCode)
	case http.StatusTooManyRequests:
		if options.YieldOnRangeRejection {
			return Result{}, rateLimitError(response)
		}
		return Result{}, coverArtHTTPStatus(response.StatusCode)
	default:
		return Result{}, coverArtHTTPStatus(response.StatusCode)
	}
}

func parseRetryAfter(values []string, now time.Time) time.Time {
	if len(values) != 1 {
		return time.Time{}
	}
	value := strings.TrimSpace(values[0])
	if value == "" {
		return time.Time{}
	}
	if value[0] >= '0' && value[0] <= '9' {
		seconds, err := strconv.ParseUint(value, 10, 64)
		const maxSeconds = uint64((1<<63 - 1) / int64(time.Second))
		if err == nil && seconds > 0 && seconds <= maxSeconds {
			return now.Add(time.Duration(seconds) * time.Second)
		}
	}
	if at, err := http.ParseTime(value); err == nil && at.After(now) {
		return at
	}
	return time.Time{}
}

var errInvalidImagePrefix = errors.New("cover art original is not a supported image")

func (c *Client) finishCompleteResponse(ctx context.Context, destination io.Writer, response *http.Response, originalID, originalMIME string) (Result, error) {
	mime := responseMIME(response)
	etag, total := resumableCompleteMetadata(response)
	if mime != "image/png" && mime != "image/jpeg" {
		return Result{MIME: mime, OriginalID: originalID, ETag: etag, Total: total}, errors.New("cover art provider returned unsupported MIME type")
	}
	if mime != originalMIME {
		originalID = ""
	}
	partial := func(size int64) Result {
		return Result{MIME: mime, Size: size, OriginalID: originalID, ETag: etag, Total: total}
	}
	if response.ContentLength > maxOriginalBytes {
		return partial(0), errors.New("cover art original is too large")
	}
	// Inspect a small prefix before writing anything; the bytes are then streamed
	// unchanged. No image pixel buffer or unbounded in-memory response is created.
	prefix, readErr := io.ReadAll(io.LimitReader(response.Body, 512))
	if readErr != nil {
		if http.DetectContentType(prefix) == mime && validImagePrefix(mime, prefix) {
			// The connection can fail before the 512-byte sniff window closes.
			// Keep an already valid header instead of discarding the whole prefix.
			written, writeErr := io.Copy(destination, bytes.NewReader(prefix))
			if writeErr != nil {
				return partial(written), coverBodyFailure(ctx, writeErr, response.StatusCode, deliverydiagnostic.ActionWriteCoverBody)
			}
			return partial(written), coverBodyFailure(ctx, readErr, response.StatusCode, deliverydiagnostic.ActionReadCoverBody)
		}
		return partial(0), coverBodyFailure(ctx, readErr, response.StatusCode, deliverydiagnostic.ActionReadCoverBody)
	}
	if sniffed := http.DetectContentType(prefix); sniffed != mime || !validImagePrefix(mime, prefix) {
		return partial(0), errInvalidImagePrefix
	}
	hash := sha256.New()
	limit := int64(maxOriginalBytes)
	if total > 0 {
		limit = total
	}
	count, overflow, err := copyBoundedCoverBody(ctx, destination, hash, prefix, response, limit)
	if err != nil {
		return partial(count), err
	}
	if err := ctx.Err(); err != nil {
		return partial(count), coverBodyFailure(ctx, err, response.StatusCode, deliverydiagnostic.ActionReadCoverBody)
	}
	if total > 0 && (count != total || overflow) {
		if overflow {
			return partial(count), incompleteCoverBody(response.StatusCode, count+1, total)
		}
		return partial(count), incompleteCoverBody(response.StatusCode, count, total)
	}
	if overflow {
		return partial(count), errors.New("cover art original is too large")
	}
	return Result{
		Found: true, MIME: mime, Size: count, SHA256: hex.EncodeToString(hash.Sum(nil)),
		OriginalID: originalID, ETag: etag, Total: total,
	}, nil
}

func (c *Client) finishResumedResponse(ctx context.Context, destination io.Writer, response *http.Response, resume Resume, originalID, originalMIME string) (Result, error) {
	partial := func(size int64) Result {
		return Result{MIME: resume.MIME, Size: size, OriginalID: resume.ImageID, ETag: resume.ETag, Total: resume.Total}
	}
	mime := responseMIME(response)
	if mime != resume.MIME || mime != originalMIME || originalID != resume.ImageID {
		return partial(0), errResumeRejected
	}
	if !identityResponse(response) {
		// Content-Range describes the encoded representation; a transparently
		// decoded body cannot be appended to the stored prefix.
		return partial(0), errResumeRejected
	}
	if responseETag(response) != resume.ETag {
		return partial(0), errResumeRejected
	}
	ranges := response.Header.Values("Content-Range")
	if len(ranges) != 1 {
		return partial(0), errResumeRejected
	}
	start, end, total, ok := parseContentRange(ranges[0])
	if !ok || start != int64(len(resume.Data)) || end != resume.Total-1 || total != resume.Total {
		return partial(0), errResumeRejected
	}
	expected := total - start
	if expected <= 0 || total > maxOriginalBytes {
		return partial(0), errResumeRejected
	}
	if response.ContentLength >= 0 && response.ContentLength != expected {
		return partial(0), errResumeRejected
	}
	hash := sha256.New()
	count, overflow, err := copyBoundedCoverBody(ctx, destination, hash, resume.Data, response, total)
	if err != nil {
		return partial(count), err
	}
	if err := ctx.Err(); err != nil {
		return partial(count), coverBodyFailure(ctx, err, response.StatusCode, deliverydiagnostic.ActionReadCoverBody)
	}
	if overflow {
		// If bytes were already written, the caller must discard this output;
		// a fallback cannot safely write into the same destination.
		result := partial(count)
		result.InvalidateResume = true
		return result, incompleteCoverBody(response.StatusCode, count+1, total)
	}
	if count != total {
		return partial(count), incompleteCoverBody(response.StatusCode, count, total)
	}
	return Result{
		Found: true, MIME: resume.MIME, Size: count, SHA256: hex.EncodeToString(hash.Sum(nil)),
		OriginalID: resume.ImageID, ETag: resume.ETag, Total: total,
	}, nil
}

func validResume(resume Resume, imageID, mime string) bool {
	if resume.ImageID != imageID || resume.MIME != mime || len(resume.Data) == 0 ||
		resume.Total <= int64(len(resume.Data)) || resume.Total > maxOriginalBytes {
		return false
	}
	_, ok := strongETagValue(resume.ETag)
	return ok
}

func (w ResumeWitness) matches(imageID, mime string) bool {
	return w.Generation != "" && w.ImageID == imageID && w.MIME == mime
}

func responseMIME(response *http.Response) string {
	values := response.Header.Values("Content-Type")
	if len(values) != 1 {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(strings.Split(values[0], ";")[0]))
}

func responseETag(response *http.Response) string {
	values := response.Header.Values("ETag")
	if len(values) != 1 {
		return ""
	}
	return strongETag(values[0])
}

func identityResponse(response *http.Response) bool {
	values := response.Header.Values("Content-Encoding")
	return !response.Uncompressed &&
		(len(values) == 0 || len(values) == 1 && (values[0] == "" || strings.EqualFold(values[0], "identity")))
}

func responseTotal(response *http.Response) int64 {
	if response == nil || response.ContentLength <= 0 || response.ContentLength > maxOriginalBytes {
		return 0
	}
	return response.ContentLength
}

// resumableCompleteMetadata reports whether a 200 response describes an
// uncompressed, self-consistent original whose strong validator and length may
// label a prefix as resumable. Compressed or ambiguous bodies return no
// metadata so service code never persists a prefix that cannot be ranged.
func resumableCompleteMetadata(response *http.Response) (etag string, total int64) {
	if response == nil || !identityResponse(response) {
		return "", 0
	}
	if len(response.Header.Values("Content-Range")) != 0 {
		return "", 0
	}
	total = responseTotal(response)
	if total <= 0 {
		return "", 0
	}
	return responseETag(response), total
}

func sameCompleteRepresentation(response *http.Response, resume Resume) bool {
	// A strong validator can still prove an unchanged representation when the
	// response omits its length, but an explicitly different length cannot.
	return responseMIME(response) == resume.MIME && responseETag(response) == resume.ETag &&
		(response.ContentLength < 0 || response.ContentLength == resume.Total)
}

func strongETag(value string) string {
	etag, ok := strongETagValue(value)
	if !ok {
		return ""
	}
	return etag
}

func strongETagValue(value string) (string, bool) {
	value = strings.TrimSpace(value)
	if len(value) < 3 || len(value) > 252 || value[0] != '"' || value[len(value)-1] != '"' {
		return "", false
	}
	for index := 1; index < len(value)-1; index++ {
		char := value[index]
		if char < 0x21 || char == 0x7f || char == '"' {
			return "", false
		}
	}
	return value, true
}

// parseContentRange accepts exactly one complete byte range: bytes N-M/T.
func parseContentRange(value string) (start, end, total int64, ok bool) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(value), "bytes ")
	if !ok {
		return 0, 0, 0, false
	}
	rangePart, totalPart, ok := strings.Cut(rest, "/")
	if !ok {
		return 0, 0, 0, false
	}
	startPart, endPart, ok := strings.Cut(rangePart, "-")
	if !ok {
		return 0, 0, 0, false
	}
	start, ok = canonicalDecimal(startPart)
	if !ok {
		return 0, 0, 0, false
	}
	end, ok = canonicalDecimal(endPart)
	if !ok {
		return 0, 0, 0, false
	}
	total, ok = canonicalDecimal(totalPart)
	if !ok || start > end || total <= end || total > maxOriginalBytes {
		return 0, 0, 0, false
	}
	return start, end, total, true
}

func canonicalDecimal(value string) (int64, bool) {
	if value == "" {
		return 0, false
	}
	for _, char := range value {
		if char < '0' || char > '9' {
			return 0, false
		}
	}
	number, err := strconv.ParseInt(value, 10, 64)
	if err != nil || strconv.FormatInt(number, 10) != value {
		return 0, false
	}
	return number, true
}

// CAA's exact release redirect names the same immutable Archive.org file as
// the numeric gallery ID. Do not infer identity from listings' front flags,
// alternate hosts, thumbnail paths or URLs for a different release.
func archiveOriginal(target *url.URL, mbid string) (id, mime string) {
	if !archiveOriginalURL(target) || target.Host != "archive.org" {
		return "", ""
	}
	prefix := "/download/mbid-" + mbid + "/mbid-" + mbid + "-"
	name, ok := strings.CutPrefix(target.EscapedPath(), prefix)
	if !ok {
		return "", ""
	}
	candidate, extension, ok := strings.Cut(name, ".")
	if !ok {
		return "", ""
	}
	id, ok = positiveImageID(candidate)
	if !ok {
		return "", ""
	}
	switch extension {
	case "jpg":
		return id, "image/jpeg"
	case "png":
		return id, "image/png"
	default:
		return "", ""
	}
}

// Archive.org redirects the canonical /download path to an item on a storage
// node, typically /<shard>/items/<bucket>/<filename>. An allowed redirect can
// still point at an unrelated file; download it normally but do not certify it.
func sameArchiveOriginal(target *url.URL, mbid, id, mime string) bool {
	if !archiveOriginalURL(target) {
		return false
	}
	ext := ".jpg"
	if mime == "image/png" {
		ext = ".png"
	}
	resource := "mbid-" + mbid + "/mbid-" + mbid + "-" + id + ext
	path := target.EscapedPath()
	if target.Host == "archive.org" && path == "/download/"+resource {
		return true
	}
	if !strings.HasSuffix(target.Host, ".archive.org") {
		return false
	}
	base, ok := strings.CutSuffix(path, "/items/"+resource)
	if !ok {
		return false
	}
	if base == "" {
		return true
	}
	shard, ok := strings.CutPrefix(base, "/")
	return ok && shard != "" && strings.Trim(shard, "0123456789") == ""
}

func archiveOriginalURL(target *url.URL) bool {
	return target != nil && target.Scheme == "https" && target.User == nil &&
		target.RawQuery == "" && !target.ForceQuery && target.Fragment == ""
}

func copyTo(ctx context.Context, dst io.Writer, hash io.Writer, prefix []byte, body io.Reader, status int) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, coverBodyFailure(ctx, err, status, deliverydiagnostic.ActionReadCoverBody)
	}
	writer := coverBodyWriter{ctx: ctx, writer: io.MultiWriter(dst, hash), status: status}
	written, err := io.Copy(writer, bytes.NewReader(prefix))
	if err != nil {
		return written, err
	}
	if err := ctx.Err(); err != nil {
		return written, coverBodyFailure(ctx, err, status, deliverydiagnostic.ActionReadCoverBody)
	}
	rest, err := io.Copy(writer, coverBodyReader{ctx: ctx, reader: body, status: status})
	return written + rest, err
}

// copyBoundedCoverBody probes for excess bytes without writing beyond the
// declared total or the original size limit.
func copyBoundedCoverBody(
	ctx context.Context,
	dst, hash io.Writer,
	prefix []byte,
	response *http.Response,
	limit int64,
) (count int64, overflow bool, err error) {
	if int64(len(prefix)) > limit {
		return 0, true, nil
	}
	count, err = copyTo(ctx, dst, hash, prefix, io.LimitReader(response.Body, limit-int64(len(prefix))), response.StatusCode)
	if err != nil || count < limit {
		return count, false, err
	}
	reader := coverBodyReader{ctx: ctx, reader: response.Body, status: response.StatusCode}
	extra, err := io.ReadAll(io.LimitReader(reader, 1))
	return count, len(extra) != 0, err
}

type coverBodyReader struct {
	ctx    context.Context
	reader io.Reader
	status int
}

func (r coverBodyReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, coverBodyFailure(r.ctx, err, r.status, deliverydiagnostic.ActionReadCoverBody)
	}
	n, err := r.reader.Read(p)
	if err != nil && err != io.EOF {
		err = coverBodyFailure(r.ctx, err, r.status, deliverydiagnostic.ActionReadCoverBody)
	}
	return n, err
}

type coverBodyWriter struct {
	ctx    context.Context
	writer io.Writer
	status int
}

func (w coverBodyWriter) Write(p []byte) (int, error) {
	n, err := w.writer.Write(p)
	if err != nil {
		err = coverBodyFailure(w.ctx, err, w.status, deliverydiagnostic.ActionWriteCoverBody)
	}
	return n, err
}

func coverBodyFailure(ctx context.Context, err error, status int, action deliverydiagnostic.Action) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		err = ctxErr
	}
	facts := deliverydiagnostic.Facts{
		Stage: deliverydiagnostic.StageProcessingResponse, Action: action, Role: deliverydiagnostic.RoleCoverOriginal, HTTPStatus: status,
	}
	if action == deliverydiagnostic.ActionReadCoverBody {
		facts.Reason = coverHTTPFailureReason(err)
	} else if errors.Is(err, context.Canceled) {
		facts.Reason = "cancelled"
	}
	return deliverydiagnostic.WithFacts(err, facts)
}

func coverHTTPFailureReason(err error) string {
	var timeout interface{ Timeout() bool }
	switch {
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &timeout) && timeout.Timeout():
		return "http_deadline"
	default:
		return "network_error"
	}
}

func incompleteCoverBody(status int, count, total int64) error {
	return deliverydiagnostic.WithFacts(fmt.Errorf("cover art original body ended at %d of %d bytes", count, total), deliverydiagnostic.Facts{
		Reason: "invalid_response", Stage: deliverydiagnostic.StageProcessingResponse,
		Action: deliverydiagnostic.ActionReadCoverBody, Role: deliverydiagnostic.RoleCoverOriginal, HTTPStatus: status,
	})
}

// definitiveNotFound reports whether a 404 came from the exact request the
// client issued. Cover Art Archive may redirect originals to archive.org, and a
// 404 from such a redirect is a temporary provider error rather than an absence.
func definitiveNotFound(original *http.Request, response *http.Response) bool {
	if original == nil || original.URL == nil || response == nil || response.Request == nil || response.Request.URL == nil {
		return false
	}
	return response.Request.Response == nil && original.URL.String() == response.Request.URL.String()
}

// listingImageID extracts an archive.org file ID from either the legacy JSON
// string form or the canonical JSON number form. json.Number keeps the exact
// decimal literal, so 64-bit IDs are never rounded through float64.
func listingImageID(raw json.RawMessage) (string, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return "", false
	}
	if raw[0] == '"' {
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return "", false
		}
		return positiveImageID(value)
	}
	var number json.Number
	if err := json.Unmarshal(raw, &number); err != nil {
		return "", false
	}
	return positiveImageID(number.String())
}

// positiveImageID accepts only the canonical decimal form of a positive
// archive.org file ID. This rejects zero, signs, whitespace, path separators and
// non-canonical leading zeros while keeping deduplication unambiguous.
func positiveImageID(value string) (string, bool) {
	if value == "" {
		return "", false
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return "", false
		}
	}
	id, err := strconv.ParseUint(value, 10, 64)
	if err != nil || id == 0 || strconv.FormatUint(id, 10) != value {
		return "", false
	}
	return value, true
}

func validImagePrefix(mime string, data []byte) bool {
	if mime == "image/png" {
		return len(data) >= 8 && string(data[:8]) == "\x89PNG\r\n\x1a\n"
	}
	return len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff
}

func validUUID(value string) bool {
	if len(value) != 36 || value[8] != '-' || value[13] != '-' || value[18] != '-' || value[23] != '-' {
		return false
	}
	_, err := uuid.Parse(value)
	return err == nil
}

func allowedRedirect(u *url.URL, testHost string) bool {
	if u == nil || u.Scheme != "https" || u.User != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "coverartarchive.org" || host == "archive.org" || strings.HasSuffix(host, ".archive.org") {
		return u.Port() == "" || u.Port() == "443"
	}
	return testHost != "" && strings.EqualFold(u.Host, testHost)
}
