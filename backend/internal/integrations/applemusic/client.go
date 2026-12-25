// Package applemusic retrieves public album and artist artwork from Apple
// Music page artwork templates. It does not use credentials, Apple APIs or name
// search: callers must supply an exact music.apple.com album or artist page URL,
// normally from an exact MusicBrainz URL relationship.
package applemusic

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/url"
	pathpkg "path"
	"strconv"
	"strings"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/providerpool"
	"github.com/ruckus/MusicEnreachment/backend/internal/provideractivity"
)

var requestPool = providerpool.New(1, 0)

// ErrArtworkNotFound means the exact page or rendition returned HTTP 404.
var ErrArtworkNotFound = errors.New("apple music artwork not found")

// RequestPoolUsage reports the shared Apple Music transport budget.
func RequestPoolUsage() (busy, limit, waiting int) { return requestPool.Usage() }

// SetRequestPoolObserver observes changes to the shared transport budget.
func SetRequestPoolObserver(observer func()) { requestPool.SetChangeObserver(observer) }

const (
	defaultTimeout = 20 * time.Second
	maxRedirects   = 5

	// maxPageBytes bounds the public HTML read before structured data parsing.
	maxPageBytes = 2 << 20
	// maxImageBytes bounds the artwork body. The largest supported rendition is
	// a 3000 px JPEG; a whole artist portrait at 2048 px is well below this.
	maxImageBytes = 32 << 20
	// maxImageDimension rejects absurd advertised or decoded dimensions before
	// any pixel decoding happens.
	maxImageDimension = 10000

	albumRenditionSize  = 3000
	artistRenditionSize = 2048
)

// Image is one downloaded Apple Music artwork rendition. SourceURL is the
// final HTTPS Apple CDN URL used for the bytes, not the MusicBrainz page URL.
type Image = domain.ImageData

var _ domain.CoverProvider[Image] = (*Client)(nil)
var _ domain.ArtistImageProvider[string] = (*Client)(nil)

// Client downloads public Apple Music artwork. It is safe for concurrent use
// when the caller's underlying http.Client is safe for concurrent use.
type Client struct {
	httpClient *http.Client
}

// NewClient creates an Apple Music artwork client. A nil client uses a bounded
// default HTTP timeout; a supplied client is copied so this package never
// mutates the caller's redirect policy.
func NewClient(client *http.Client) *Client {
	if client == nil {
		client = &http.Client{Timeout: defaultTimeout}
	} else {
		clone := *client
		client = &clone
	}
	client.Transport = requestPool.Transport(provideractivity.ObserveTransport(client.Transport))
	return &Client{httpClient: client}
}

func (c *Client) findArtwork(ctx context.Context, rawURL string, want PageKind) (artworkCandidate, error) {
	if err := ctx.Err(); err != nil {
		return artworkCandidate{}, err
	}
	page, ok := ParsePageURL(rawURL)
	if !ok || page.Kind != want {
		return artworkCandidate{}, fmt.Errorf("invalid Apple Music %s URL", want)
	}
	document, err := c.fetchPage(ctx, page)
	if err != nil {
		return artworkCandidate{}, err
	}
	return artworkFromPage(document, page)
}

func (art artworkCandidate) descriptor() domain.Image {
	image := domain.Image{OriginalURL: art.URL, Width: art.MaxWidth, Height: art.MaxHeight}
	if source, ok := parseArtworkURL(art.URL); ok {
		switch strings.ToLower(pathpkg.Ext(source.Path)) {
		case ".jpg", ".jpeg":
			image.Format = "jpeg"
		case ".png":
			image.Format = "png"
		}
	}
	return image
}

func (c *Client) FindCovers(ctx context.Context, pageURL string) ([]domain.Cover, error) {
	art, err := c.findArtwork(ctx, pageURL, AlbumPage)
	if errors.Is(err, ErrArtworkNotFound) {
		return []domain.Cover{}, nil
	}
	if err != nil {
		return nil, err
	}
	return []domain.Cover{{Image: art.descriptor(), ReleaseID: pageURL, Front: true, RequiresSquare: art.RequiresSquare, Types: []string{"Front"}}}, nil
}

func (c *Client) DownloadCover(ctx context.Context, cover domain.Cover) (Image, error) {
	return c.fetchImage(ctx, artworkCandidate{
		URL: cover.OriginalURL, MaxWidth: cover.Width, MaxHeight: cover.Height,
		RequiresSquare: cover.RequiresSquare,
	})
}

func (c *Client) FindArtistImages(ctx context.Context, pageURL string) ([]domain.ArtistImage, error) {
	art, err := c.findArtwork(ctx, pageURL, ArtistPage)
	if errors.Is(err, ErrArtworkNotFound) {
		return []domain.ArtistImage{}, nil
	}
	if err != nil {
		return nil, err
	}
	return []domain.ArtistImage{{Image: art.descriptor(), SourceURL: pageURL, Purpose: "photo"}}, nil
}

func (c *Client) DownloadArtistImage(ctx context.Context, image domain.ArtistImage) (Image, error) {
	return c.fetchImage(ctx, artworkCandidate{URL: image.OriginalURL, MaxWidth: image.Width, MaxHeight: image.Height})
}

func (page PageKind) String() string {
	if page == AlbumPage {
		return "album"
	}
	return "artist"
}

type artworkCandidate struct {
	URL            string
	MaxWidth       int
	MaxHeight      int
	RequiresSquare bool
}

func (c *Client) fetchPage(ctx context.Context, page Page) ([]byte, error) {
	httpClient := c.withRedirectPolicy(func(next *http.Request, _ []*http.Request) error {
		nextPage, ok := parsePageURL(next.URL)
		if !ok || nextPage.Kind != page.Kind || nextPage.Storefront != page.Storefront || nextPage.ID != page.ID {
			return errors.New("apple music page redirect changes identity")
		}
		return nil
	})
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, page.URL, nil)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, errors.New("create Apple Music page request")
	}
	request.Header.Set("Accept", "text/html,application/xhtml+xml")
	response, err := httpClient.Do(request)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, errors.New("apple music page request failed")
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("apple music page not found: %w", ErrArtworkNotFound)
	}
	if response.StatusCode != http.StatusOK {
		return nil, provideractivity.HTTPStatusError{Description: "apple music page returned status", Status: response.StatusCode}
	}
	if !isHTMLContentType(response.Header.Get("Content-Type")) {
		return nil, errors.New("apple music page returned an unsupported content type")
	}
	if response.ContentLength > maxPageBytes {
		return nil, errors.New("apple music page is too large")
	}
	document, err := io.ReadAll(io.LimitReader(response.Body, maxPageBytes+1))
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, errors.New("read Apple Music page")
	}
	if len(document) > maxPageBytes {
		return nil, errors.New("apple music page is too large")
	}
	return document, nil
}

func (c *Client) fetchImage(ctx context.Context, artwork artworkCandidate) (Image, error) {
	source, ok := parseArtworkURL(artwork.URL)
	if !ok {
		return Image{}, errors.New("apple music artwork URL is not allowlisted")
	}
	httpClient := c.withRedirectPolicy(func(next *http.Request, _ []*http.Request) error {
		target, ok := parseArtworkURL(next.URL.String())
		if !ok || target.EscapedPath() != source.EscapedPath() {
			return errors.New("apple music artwork redirect changes identity")
		}
		return nil
	})
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, source.String(), nil)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return Image{}, ctxErr
		}
		return Image{}, errors.New("create Apple Music artwork request")
	}
	request.Header.Set("Accept", "image/jpeg, image/png")
	response, err := httpClient.Do(request)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return Image{}, ctxErr
		}
		return Image{}, errors.New("apple music artwork request failed")
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode == http.StatusNotFound {
		return Image{}, fmt.Errorf("apple music artwork returned status 404: %w", ErrArtworkNotFound)
	}
	if response.StatusCode != http.StatusOK {
		return Image{}, provideractivity.HTTPStatusError{Description: "apple music artwork returned status", Status: response.StatusCode}
	}
	contentType := strings.ToLower(strings.TrimSpace(strings.Split(response.Header.Get("Content-Type"), ";")[0]))
	if contentType != "image/jpeg" && contentType != "image/png" {
		return Image{}, errors.New("apple music artwork returned an unsupported MIME type")
	}
	if response.ContentLength > maxImageBytes {
		return Image{}, errors.New("apple music artwork is too large")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxImageBytes+1))
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return Image{}, ctxErr
		}
		return Image{}, errors.New("read Apple Music artwork")
	}
	if len(data) > maxImageBytes {
		return Image{}, errors.New("apple music artwork is too large")
	}
	if err := validateImage(data, contentType, artwork); err != nil {
		return Image{}, err
	}
	sourceURL := source.String()
	if response.Request != nil && response.Request.URL != nil {
		if final, ok := parseArtworkURL(response.Request.URL.String()); ok {
			sourceURL = final.String()
		}
	}
	return Image{Data: data, MIME: contentType, SourceURL: sourceURL}, nil
}

func artworkFromPage(document []byte, page Page) (artworkCandidate, error) {
	parsed := parseHTMLDocument(document)
	kind := page.kindPath()
	if template, ok := findTargetArtwork(parsed, kind, page.ID); ok {
		rendered, maxWidth, maxHeight, ok := renderArtworkTemplate(template, page.Kind)
		if !ok {
			return artworkCandidate{}, errors.New("apple music page has an invalid artwork template")
		}
		if _, ok := parseArtworkURL(rendered); !ok {
			return artworkCandidate{}, errors.New("apple music page artwork URL is not allowlisted")
		}
		if strings.Contains(template.URL, "{w}") {
			size := renditionSize(page.Kind, maxWidth, maxHeight)
			maxWidth, maxHeight = size, size
		}
		return artworkCandidate{URL: rendered, MaxWidth: maxWidth, MaxHeight: maxHeight}, nil
	}
	if pageMetadataMatchesIdentity(parsed, page) {
		for _, candidate := range fallbackArtworkURLs(parsed, page) {
			if _, ok := parseArtworkURL(candidate); ok {
				// Album share cards can be wide banners rather than covers.
				return artworkCandidate{URL: strings.TrimSpace(candidate), RequiresSquare: page.Kind == AlbumPage}, nil
			}
		}
	}
	return artworkCandidate{}, errors.New("apple music page has no usable artwork")
}

func renderArtworkTemplate(template artworkDictionary, kind PageKind) (string, int, int, bool) {
	rendered := strings.TrimSpace(template.URL)
	if rendered == "" || len(rendered) > maxPageURLBytes*2 {
		return "", 0, 0, false
	}
	format := templateFileFormat(rendered)
	width, height := template.Width, template.Height
	if width < 0 {
		width = 0
	}
	if height < 0 {
		height = 0
	}
	if width > maxImageDimension {
		width = maxImageDimension
	}
	if height > maxImageDimension {
		height = maxImageDimension
	}
	hasWidth := strings.Contains(rendered, "{w}")
	hasHeight := strings.Contains(rendered, "{h}")
	if hasWidth != hasHeight {
		return "", 0, 0, false
	}
	if hasWidth {
		size := renditionSize(kind, width, height)
		rendered = strings.ReplaceAll(rendered, "{w}", strconv.Itoa(size))
		rendered = strings.ReplaceAll(rendered, "{h}", strconv.Itoa(size))
	}
	rendered = strings.ReplaceAll(rendered, "{c}", "cc")
	rendered = strings.ReplaceAll(rendered, "{f}", format)
	if strings.ContainsAny(rendered, "{}") {
		return "", 0, 0, false
	}
	if !hasWidth && !hasHeight && !strings.Contains(template.URL, "{f}") && !strings.Contains(template.URL, "{c}") {
		// A direct URL is acceptable, but it has no advertised template limit.
		return rendered, 0, 0, true
	}
	return rendered, width, height, true
}

func renditionSize(kind PageKind, maxWidth, maxHeight int) int {
	size := albumRenditionSize
	if kind == ArtistPage {
		size = artistRenditionSize
	}
	if maxWidth > 0 && maxWidth < size {
		size = maxWidth
	}
	if maxHeight > 0 && maxHeight < size {
		size = maxHeight
	}
	return size
}

func templateFileFormat(template string) string {
	prefix := template
	if index := strings.Index(prefix, "/{w}"); index >= 0 {
		prefix = prefix[:index]
	}
	switch strings.ToLower(pathpkg.Ext(prefix)) {
	case ".png":
		return "png"
	case ".jpg", ".jpeg":
		return "jpg"
	default:
		// Apple's CDN also serves the requested rendition as JPEG when the
		// source is another format, and this package accepts only JPEG/PNG.
		return "jpg"
	}
}

func isHTMLContentType(value string) bool {
	mime := strings.ToLower(strings.TrimSpace(strings.Split(value, ";")[0]))
	return mime == "text/html" || mime == "application/xhtml+xml"
}

func parseArtworkURL(raw string) (*url.URL, bool) {
	value, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || value.Scheme != "https" || value.Opaque != "" || value.User != nil ||
		value.Fragment != "" || value.RawQuery != "" || value.ForceQuery {
		return nil, false
	}
	if !isAppleArtworkHost(value.Hostname()) || (value.Port() != "" && value.Port() != "443") {
		return nil, false
	}
	if len(value.Path) > maxPageURLBytes*2 || !strings.HasPrefix(value.Path, "/image/thumb/") ||
		pathpkg.Clean(value.Path) != value.Path {
		return nil, false
	}
	return value, true
}

// isAppleArtworkHost accepts the exact Apple artwork CDN shards used by public
// Apple Music pages, for example is1-ssl.mzstatic.com. A redirect may move to
// another shard, but never to another mzstatic.com subdomain.
func isAppleArtworkHost(host string) bool {
	host = strings.ToLower(host)
	label, ok := strings.CutSuffix(host, ".mzstatic.com")
	if !ok || !strings.HasPrefix(label, "is") {
		return false
	}
	shard, ok := strings.CutSuffix(label[2:], "-ssl")
	if !ok || shard == "" {
		return false
	}
	for index := 0; index < len(shard); index++ {
		if shard[index] < '0' || shard[index] > '9' {
			return false
		}
	}
	return true
}

func validateImage(data []byte, contentType string, candidate artworkCandidate) error {
	if len(data) == 0 {
		return errors.New("apple music artwork is empty")
	}
	if sniffed := http.DetectContentType(data); sniffed != contentType {
		return errors.New("apple music artwork bytes do not match the declared MIME type")
	}
	var width, height int
	switch contentType {
	case "image/jpeg":
		config, err := jpeg.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			return errors.New("apple music artwork is not a valid JPEG")
		}
		width, height = config.Width, config.Height
	case "image/png":
		config, err := png.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			return errors.New("apple music artwork is not a valid PNG")
		}
		width, height = config.Width, config.Height
	default:
		return errors.New("apple music artwork returned an unsupported MIME type")
	}
	if width <= 0 || height <= 0 || width > maxImageDimension || height > maxImageDimension {
		return errors.New("apple music artwork has unsupported dimensions")
	}
	if candidate.RequiresSquare && width != height {
		return errors.New("apple music page returned a share banner instead of album artwork")
	}
	if candidate.MaxWidth > 0 && width > candidate.MaxWidth {
		return errors.New("apple music artwork exceeds the advertised width")
	}
	if candidate.MaxHeight > 0 && height > candidate.MaxHeight {
		return errors.New("apple music artwork exceeds the advertised height")
	}
	return nil
}

func (c *Client) withRedirectPolicy(policy func(*http.Request, []*http.Request) error) *http.Client {
	client := *c.httpClient
	previous := client.CheckRedirect
	client.CheckRedirect = func(request *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirects {
			return errors.New("too many Apple Music redirects")
		}
		if err := policy(request, via); err != nil {
			return err
		}
		if previous != nil {
			return previous(request, via)
		}
		return nil
	}
	return &client
}
