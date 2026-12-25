// Package artistphoto resolves artist photographs from MusicBrainz URL
// relationships to Wikimedia Commons and Wikidata.
package artistphoto

import (
	"context"
	"encoding/json"
	"errors"
	"html"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/applemusic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/artwork"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/providerpool"
	"github.com/ruckus/MusicEnreachment/backend/internal/mediacache"
	"github.com/ruckus/MusicEnreachment/backend/internal/provideractivity"
)

var requestPool = providerpool.New(1, 0)

// RequestPoolUsage reports the shared Wikimedia transport budget.
func RequestPoolUsage() (busy, limit, waiting int) { return requestPool.Usage() }

// SetRequestPoolObserver observes changes to the shared transport budget.
func SetRequestPoolObserver(observer func()) { requestPool.SetChangeObserver(observer) }

const (
	commonsAPIEndpoint  = "https://commons.wikimedia.org/w/api.php"
	wikidataAPIEndpoint = "https://www.wikidata.org/w/api.php"

	requestTimeout        = 10 * time.Second
	maxResponseBytes      = 1 << 20
	maxImageBytes         = 1 << 20
	thumbnailWidth        = 330
	thumbnailHeight       = 330
	maxOriginalDimension  = 400
	maxRedirects          = 3
	maxExplicitCandidates = 2
	maxWikidataCandidates = 2
	maxAttributionRunes   = 512

	// Only direct, live Apple Music relationships are eligible.
	maxAppleMusicCandidates = 2
	// appleMusicArtistTimeout bounds one Apple attempt inside the service's
	// 15-second resolution budget so Commons still has time to answer.
	appleMusicArtistTimeout = 5 * time.Second
	// maxArtistPhotoPixels mirrors the service persistence cap so a hostile
	// header cannot force a large decode before the photo is rejected.
	maxArtistPhotoPixels = 36_000_000
)

// Photo provider identities stored with the attribution. Wikimedia Commons
// remains the fallback; Apple Music only contributes the image and its page URL.
const (
	PhotoProviderWikimediaCommons = "wikimedia_commons"
	PhotoProviderAppleMusic       = "apple_music"
)

var rasterMIMEs = map[string]bool{
	"image/jpeg": true,
	"image/png":  true,
	"image/webp": true,
	"image/gif":  true,
	"image/tiff": true,
	"image/bmp":  true,
}

// downloadableMIMEs are the bounded raster formats the application is willing
// to persist and serve. TIFF and BMP remain valid Commons metadata but are not
// stored as artist tiles.
var downloadableMIMEs = map[string]bool{
	"image/jpeg": true,
	"image/png":  true,
	"image/webp": true,
	"image/gif":  true,
}

var rasterExtensions = map[string]bool{
	".jpg":  true,
	".jpeg": true,
	".png":  true,
	".webp": true,
	".gif":  true,
}

// Photo is the resolved, client-safe photograph attribution. ImageURL is the
// bounded thumbnail when a valid one is reported and otherwise the bounded
// original; it and SourceURL are always HTTPS URLs on a validated provider
// host. OriginalURL, when present, is a validated HTTPS Wikimedia original and
// is kept internal for full-resolution acquisition. Author and License contain
// plain text only.
//
// Provider identifies who supplied the photo. DownloadedImage carries bytes
// that a provider returned directly (Apple Music); the service persists them
// and never serializes them through the API.
type Photo struct {
	ImageURL        string           `json:"image_url"`
	OriginalURL     string           `json:"-"`
	SourceURL       string           `json:"source_url"`
	Author          string           `json:"author"`
	License         string           `json:"license"`
	LicenseURL      string           `json:"license_url,omitempty"`
	Provider        string           `json:"-"`
	DownloadedImage *DownloadedImage `json:"-"`
}

// DownloadedImage is an already-fetched provider image together with its
// declared media type.
type DownloadedImage struct {
	Data []byte
	MIME string
}

var _ domain.ArtistImageProvider[[]musicbrainz.ArtistURLRelation] = (*Resolver)(nil)

// Resolver uses only live relationships on the exact MusicBrainz artist.
type Resolver struct {
	client           *http.Client
	commonsEndpoint  string
	wikidataEndpoint string
	testHosts        map[string]bool
	appleMusic       domain.ArtistImageProvider[string]
	findApple        func(context.Context, string, domain.CatalogMode) ([]domain.ArtistImage, error)
	findCommons      func(context.Context, []musicbrainz.ArtistURLRelation, domain.CatalogMode) ([]domain.ArtistImage, error)
	// appleMusicTimeout is a field so tests can shorten the bounded attempt.
	appleMusicTimeout time.Duration
}

// NewResolver builds a resolver from the caller's HTTP client. The client is
// cloned and bounded by an integration timeout; redirects are restricted to
// the same HTTPS origin.
func NewResolver(client *http.Client) *Resolver {
	return newResolver(client, commonsAPIEndpoint, wikidataAPIEndpoint)
}

// WithAppleMusic enables lookup by exact artist page.
func (r *Resolver) WithAppleMusic(downloader domain.ArtistImageProvider[string]) *Resolver {
	r.appleMusic = downloader
	return r
}

func (r *Resolver) WithMediaCache(cache *mediacache.Cache) *Resolver {
	if r.appleMusic != nil {
		r.findApple = mediacache.Bind(cache, "artist_images", "apple_music", r.appleMusic.FindArtistImages)
	}
	r.findCommons = mediacache.Bind(cache, "artist_images", "wikimedia", r.FindArtistImages)
	return r
}

func newResolver(client *http.Client, commonsEndpoint, wikidataEndpoint string, testHosts ...string) *Resolver {
	if client == nil {
		client = &http.Client{}
	}
	clone := *client
	clone.Timeout = requestTimeout
	clone.Transport = requestPool.Transport(provideractivity.ObserveTransport(clone.Transport))
	resolver := &Resolver{
		client:            &clone,
		commonsEndpoint:   commonsEndpoint,
		wikidataEndpoint:  wikidataEndpoint,
		testHosts:         make(map[string]bool, len(testHosts)),
		appleMusicTimeout: appleMusicArtistTimeout,
	}
	for _, host := range testHosts {
		resolver.testHosts[strings.ToLower(host)] = true
	}
	previousRedirect := clone.CheckRedirect
	clone.CheckRedirect = func(request *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirects || !resolver.redirectAllowed(request, via) {
			return errors.New("wikimedia redirect is not allowlisted")
		}
		if previousRedirect != nil {
			return previousRedirect(request, via)
		}
		return nil
	}
	return resolver
}

// FindAppleArtistImages and FindCommonsArtistImages return metadata only.
// Neither needs a MusicBrainz lookup, including on a cache-only miss.
func (r *Resolver) FindAppleArtistImages(ctx context.Context, page string, mode domain.CatalogMode) ([]domain.ArtistImage, error) {
	if r.findApple != nil {
		return r.findApple(ctx, page, mode)
	}
	if mode == domain.CacheOnly {
		return nil, mediacache.ErrMiss
	}
	if r.appleMusic == nil {
		return nil, mediacache.ErrDisabled
	}
	return r.appleMusic.FindArtistImages(ctx, page)
}

func (r *Resolver) FindCommonsArtistImages(ctx context.Context, relations []musicbrainz.ArtistURLRelation, mode domain.CatalogMode) ([]domain.ArtistImage, error) {
	if r.findCommons != nil {
		return r.findCommons(ctx, relations, mode)
	}
	if mode == domain.CacheOnly {
		return nil, mediacache.ErrMiss
	}
	return r.FindArtistImages(ctx, relations)
}

// ResolveProvider selects one provider for a single ordered service attempt.
func (r *Resolver) ResolveProvider(ctx context.Context, relations []musicbrainz.ArtistURLRelation, code string) (*Photo, error) {
	switch code {
	case "apple_music":
		return r.appleMusicPhoto(ctx, relations)
	case "wikimedia":
		images, err := r.FindCommonsArtistImages(ctx, relations, domain.Default)
		if err != nil || len(images) == 0 {
			return nil, err
		}
		image := images[0]
		url := image.ThumbnailURL
		if url == "" {
			url = image.OriginalURL
		}
		return &Photo{
			ImageURL: url, OriginalURL: image.OriginalURL, SourceURL: image.SourceURL,
			Author: image.Author, License: image.License, LicenseURL: image.LicenseURL,
		}, nil
	default:
		return nil, errors.New("unknown artist image provider")
	}
}

func (r *Resolver) FindArtistImages(ctx context.Context, relations []musicbrainz.ArtistURLRelation) ([]domain.ArtistImage, error) {
	var fileTitles []string
	wikidataID := ""
	for _, relation := range relations {
		if relation.Ended {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(relation.Type)) {
		case "image":
			if len(fileTitles) < maxExplicitCandidates {
				if title, ok := commonsFileTitle(relation.URL); ok {
					fileTitles = append(fileTitles, title)
				}
			}
		case "wikidata":
			if wikidataID == "" {
				if id, ok := wikidataEntityID(relation.URL); ok {
					wikidataID = id
				}
			}
		}
	}
	images := make([]domain.ArtistImage, 0, len(fileTitles))
	for _, title := range fileTitles {
		image, err := r.commonsPhoto(ctx, title)
		if err != nil {
			// A failed additional candidate cannot invalidate a verified portrait.
			if len(images) != 0 && ctx.Err() == nil {
				return images, nil
			}
			return nil, err
		}
		if image != nil {
			images = append(images, *image)
		}
	}
	if len(images) != 0 || wikidataID == "" {
		return images, nil
	}
	filenames, err := r.wikidataImageFilenames(ctx, wikidataID)
	if err != nil {
		return nil, err
	}
	for _, filename := range filenames {
		title, ok := normalizeFileTitle("File:" + filename)
		if !ok {
			continue
		}
		photo, err := r.commonsPhoto(ctx, title)
		if err != nil {
			return nil, err
		}
		if photo != nil {
			return []domain.ArtistImage{*photo}, nil
		}
	}
	return images, nil
}

// Bound the entire Apple attempt so the next provider still has time.
func (r *Resolver) appleMusicPhoto(ctx context.Context, relations []musicbrainz.ArtistURLRelation) (*Photo, error) {
	if r.appleMusic == nil {
		return nil, nil
	}
	appleCtx, cancel := context.WithTimeout(ctx, r.appleMusicTimeout)
	defer cancel()
	var failure error
	for _, pageURL := range appleMusicArtistURLs(relations) {
		images, err := r.FindAppleArtistImages(appleCtx, pageURL, domain.Default)
		if err != nil {
			failure = err
			continue
		}
		for _, candidate := range images {
			image, err := r.appleMusic.DownloadArtistImage(appleCtx, candidate)
			if err != nil {
				if !errors.Is(err, applemusic.ErrArtworkNotFound) {
					failure = err
				}
				continue
			}
			photo, err := appleMusicArtistPhoto(pageURL, image)
			if err == nil {
				return photo, nil
			}
			failure = err
		}
	}
	return nil, failure
}

func appleMusicArtistURLs(relations []musicbrainz.ArtistURLRelation) []string {
	candidates := make([]string, 0, maxAppleMusicCandidates)
	for _, relation := range relations {
		if relation.Ended {
			continue
		}
		pageURL, ok := appleMusicArtistURL(relation.URL)
		if !ok {
			continue
		}
		duplicate := false
		for _, existing := range candidates {
			if existing == pageURL {
				duplicate = true
				break
			}
		}
		if !duplicate {
			candidates = append(candidates, pageURL)
		}
		if len(candidates) >= maxAppleMusicCandidates {
			break
		}
	}
	return candidates
}

func appleMusicArtistPhoto(pageURL string, image applemusic.Image) (*Photo, error) {
	if len(image.Data) == 0 || len(image.Data) > MaxOriginalBytes {
		return nil, errors.New("apple music artist image exceeds the size limit")
	}
	mime := strings.ToLower(strings.TrimSpace(strings.Split(image.MIME, ";")[0]))
	if !downloadableMIMEs[mime] {
		return nil, errors.New("apple music artist image has an unsupported content type")
	}
	format, width, height, err := artwork.Inspect(image.Data)
	if err != nil || mime != "image/"+format {
		return nil, errors.New("apple music artist image is invalid")
	}
	if width*height > maxArtistPhotoPixels {
		return nil, errors.New("apple music artist image is too large")
	}
	if err := artwork.ValidateEncoding(image.Data, format); err != nil {
		return nil, errors.New("apple music artist image is invalid")
	}
	// Image.SourceURL identifies the CDN artwork rendition, not the artist page.
	// Provenance stays the exact normalized MusicBrainz relationship page.
	return &Photo{
		ImageURL: pageURL, SourceURL: pageURL,
		Provider: PhotoProviderAppleMusic,
		DownloadedImage: &DownloadedImage{
			Data: append([]byte(nil), image.Data...), MIME: mime,
		},
	}, nil
}

// appleMusicArtistURL accepts only a canonical direct artist page on the public
// Apple Music host. Album, playlist and arbitrary redirect URLs never qualify.
func appleMusicArtistURL(raw string) (string, bool) {
	return applemusic.NormalizeArtistURL(raw)
}

// Image is one bounded provider image with its declared media type. Bytes are
// never returned from a partially read or oversized response.
type Image struct {
	Data []byte
	MIME string
}

func (r *Resolver) DownloadArtistImage(ctx context.Context, image domain.ArtistImage) (domain.ImageData, error) {
	var result Image
	var err error
	if image.OriginalURL != "" {
		result, err = r.DownloadOriginal(ctx, image.OriginalURL)
	} else {
		result, err = r.DownloadImage(ctx, image.ThumbnailURL)
	}
	return domain.ImageData{Data: result.Data, MIME: result.MIME}, err
}

// MaxOriginalBytes bounds full-resolution Commons original downloads. Sixteen
// mebibytes accommodates multi-megapixel portraits while keeping a single
// response well below process memory pressure.
const MaxOriginalBytes = 16 << 20

// ErrOriginalTooLarge reports that a Commons original exceeded
// MaxOriginalBytes. Callers may use it to fall back to the already-resolved
// bounded thumbnail. Other download failures deliberately do not match it.
var ErrOriginalTooLarge = errors.New("wikimedia original image exceeds the size limit")

var errImageTooLarge = errors.New("wikimedia image exceeds the size limit")

// DownloadImage fetches one already-resolved Commons image. The URL is
// re-validated against the fixed Wikimedia hosts and the resolver's redirect
// policy, and the response is bounded by maxImageBytes. It remains the
// compatibility fallback for callers that only need the small projection.
func (r *Resolver) DownloadImage(ctx context.Context, rawURL string) (Image, error) {
	target, ok := r.allowedImageURL(rawURL)
	if !ok {
		return Image{}, errors.New("invalid wikimedia image URL")
	}
	return r.downloadImage(ctx, target, maxImageBytes)
}

// DownloadOriginal fetches the full-resolution Commons original referenced by
// a validated Photo.OriginalURL. Thumbnail URLs are rejected. The response is
// bounded by MaxOriginalBytes and follows the same host and redirect policy as
// DownloadImage.
func (r *Resolver) DownloadOriginal(ctx context.Context, rawURL string) (Image, error) {
	target, ok := r.allowedOriginalURL(rawURL)
	if !ok {
		return Image{}, errors.New("invalid wikimedia original image URL")
	}
	image, err := r.downloadImage(ctx, target, MaxOriginalBytes)
	if errors.Is(err, errImageTooLarge) {
		return Image{}, ErrOriginalTooLarge
	}
	return image, err
}

func (r *Resolver) downloadImage(ctx context.Context, target *url.URL, limit int64) (Image, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return Image{}, errors.New("create wikimedia image request")
	}
	request.Header.Set("User-Agent", musicbrainz.UserAgent)
	request.Header.Set("Accept", "image/png,image/jpeg,image/webp,image/gif")
	response, err := r.client.Do(request)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return Image{}, ctxErr
		}
		return Image{}, errors.New("wikimedia image request failed")
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return Image{}, provideractivity.HTTPStatusError{Description: "wikimedia image returned HTTP", Status: response.StatusCode}
	}
	mime := strings.ToLower(strings.TrimSpace(strings.Split(response.Header.Get("Content-Type"), ";")[0]))
	if !downloadableMIMEs[mime] {
		return Image{}, errors.New("wikimedia image returned an unexpected content type")
	}
	if response.ContentLength > limit {
		return Image{}, errImageTooLarge
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return Image{}, ctxErr
		}
		return Image{}, errors.New("read wikimedia image response")
	}
	if len(data) == 0 {
		return Image{}, errors.New("wikimedia image response is empty")
	}
	if int64(len(data)) > limit {
		return Image{}, errImageTooLarge
	}
	if err := ctx.Err(); err != nil {
		return Image{}, err
	}
	return Image{Data: data, MIME: mime}, nil
}

func (r *Resolver) allowedImageURL(raw string) (*url.URL, bool) {
	value, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || value.User != nil || value.Fragment != "" {
		return nil, false
	}
	query := value.Query()
	for key := range query {
		if strings.HasPrefix(strings.ToLower(key), "utm_") {
			query.Del(key)
		}
	}
	if len(query) != 0 || path.Clean(value.Path) != value.Path || !rasterExtensions[strings.ToLower(path.Ext(value.Path))] {
		return nil, false
	}
	value.RawQuery = ""
	if !strings.HasPrefix(value.Path, "/wikipedia/commons/") {
		return nil, false
	}
	if r.isTestHost(value) {
		if value.Scheme == "http" || value.Scheme == "https" {
			return value, true
		}
		return nil, false
	}
	if value.Scheme != "https" || (value.Port() != "" && value.Port() != "443") {
		return nil, false
	}
	switch strings.ToLower(value.Hostname()) {
	case "upload.wikimedia.org":
		return value, true
	case "thumb.wikimedia.org":
		if strings.HasPrefix(value.Path, "/wikipedia/commons/thumb/") {
			return value, true
		}
	}
	return nil, false
}

func (r *Resolver) allowedOriginalURL(raw string) (*url.URL, bool) {
	value, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || value.User != nil || value.Fragment != "" {
		return nil, false
	}
	query := value.Query()
	for key := range query {
		if strings.HasPrefix(strings.ToLower(key), "utm_") {
			query.Del(key)
		}
	}
	if len(query) != 0 || path.Clean(value.Path) != value.Path || !rasterExtensions[strings.ToLower(path.Ext(value.Path))] {
		return nil, false
	}
	value.RawQuery = ""
	if !strings.HasPrefix(value.Path, "/wikipedia/commons/") || strings.Contains(value.Path, "/thumb/") {
		return nil, false
	}
	if r.isTestHost(value) {
		if value.Scheme == "http" || value.Scheme == "https" {
			return value, true
		}
		return nil, false
	}
	if value.Scheme != "https" || (value.Port() != "" && value.Port() != "443") {
		return nil, false
	}
	if !strings.EqualFold(value.Hostname(), "upload.wikimedia.org") {
		return nil, false
	}
	return value, true
}

func (r *Resolver) commonsPhoto(ctx context.Context, fileTitle string) (*domain.ArtistImage, error) {
	title, ok := normalizeFileTitle(fileTitle)
	if !ok {
		return nil, errors.New("invalid wikimedia commons file title")
	}
	query := url.Values{}
	query.Set("action", "query")
	query.Set("format", "json")
	query.Set("formatversion", "2")
	query.Set("prop", "imageinfo")
	query.Set("iiprop", "url|size|extmetadata|mime")
	query.Set("iiurlwidth", strconv.Itoa(thumbnailWidth))
	query.Set("iiurlheight", strconv.Itoa(thumbnailHeight))
	query.Set("redirects", "1")
	query.Set("titles", title)
	var response commonsResponse
	if err := r.getJSON(ctx, r.commonsEndpoint, query, &response); err != nil {
		return nil, err
	}
	if apiErrorPresent(response.Error) {
		return nil, errors.New("wikimedia commons returned an error")
	}
	if len(response.Query.Pages) != 1 {
		return nil, errors.New("invalid wikimedia commons response")
	}
	page := response.Query.Pages[0]
	if page.Missing || len(page.ImageInfo) == 0 {
		return nil, nil
	}
	if _, ok := normalizeFileTitle(page.Title); !ok {
		return nil, errors.New("invalid wikimedia commons page title")
	}
	return photoFromCommons(page.ImageInfo[0])
}

func photoFromCommons(info commonsImageInfo) (*domain.ArtistImage, error) {
	mime := strings.ToLower(strings.TrimSpace(info.MIME))
	if !rasterMIMEs[mime] {
		return nil, nil
	}
	var originalURL string
	if downloadableMIMEs[mime] {
		originalURL, _ = normalizeOriginalImageURL(info.URL)
	}
	imageURL, thumbOK, thumbErr := commonsImageURL(info)
	if !thumbOK {
		if originalURL == "" {
			return nil, thumbErr
		}
		// Only the validated original is needed for local resizing; a missing
		// or unusable provider thumbnail must not disqualify it.
		imageURL = originalURL
	}
	sourceURL, ok := normalizeCommonsSourceURL(info.DescriptionURL)
	if !ok {
		return nil, errors.New("invalid wikimedia source URL")
	}
	license := licenseText(info.ExtMetadata)
	if license == "" {
		return nil, nil
	}
	author := authorText(info.ExtMetadata)
	if attributionRequired(info.ExtMetadata) && author == "" {
		return nil, nil
	}
	if imageURL == originalURL {
		imageURL = ""
	}
	return &domain.ArtistImage{
		Purpose: "photo",
		Image: domain.Image{
			OriginalURL: originalURL, ThumbnailURL: imageURL,
			Width: info.Width, Height: info.Height, SizeBytes: info.Size, Format: strings.TrimPrefix(mime, "image/"),
		},
		SourceURL:  sourceURL,
		Author:     author,
		License:    license,
		LicenseURL: normalizeLicenseURL(metadataString(info.ExtMetadata, "LicenseUrl")),
	}, nil
}

func commonsImageURL(info commonsImageInfo) (string, bool, error) {
	thumb := strings.TrimSpace(info.ThumbURL)
	if thumb != "" {
		value, ok := normalizeThumbnailURL(thumb)
		if !ok {
			return "", false, errors.New("invalid wikimedia thumbnail URL")
		}
		if !validThumbnailDimensions(info, thumb) {
			return "", false, nil
		}
		return value, true, nil
	}
	if !boundedOriginalDimensions(info.Width, info.Height) {
		return "", false, nil
	}
	value, ok := normalizeOriginalImageURL(info.URL)
	if !ok {
		return "", false, nil
	}
	return value, true, nil
}

func validThumbnailDimensions(info commonsImageInfo, thumbURL string) bool {
	if !boundedThumbnailDimensions(info.ThumbWidth, info.ThumbHeight) {
		return false
	}
	if thumbnailUnscaled(thumbURL) {
		return boundedOriginalDimensions(info.Width, info.Height)
	}
	return true
}

func boundedThumbnailDimensions(width, height int) bool {
	return width > 0 && height > 0 && width <= thumbnailWidth && height <= thumbnailHeight
}

func boundedOriginalDimensions(width, height int) bool {
	return width > 0 && height > 0 && width <= maxOriginalDimension && height <= maxOriginalDimension
}

func thumbnailUnscaled(raw string) bool {
	value, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	return strings.EqualFold(value.Query().Get("utm_content"), "thumbnail_unscaled")
}

func licenseText(values map[string]metadataValue) string {
	for _, key := range []string{"LicenseShortName", "UsageTerms", "License"} {
		value := plainText(metadataString(values, key))
		if usableLicense(value) {
			return value
		}
	}
	return ""
}

func usableLicense(value string) bool {
	normalized := strings.ToLower(strings.TrimSpace(value))
	if normalized == "" || strings.Contains(normalized, "unknown") {
		return false
	}
	switch normalized {
	case "no license", "not specified", "n/a", "none":
		return false
	default:
		return true
	}
}

func attributionRequired(values map[string]metadataValue) bool {
	switch strings.ToLower(strings.TrimSpace(metadataString(values, "AttributionRequired"))) {
	case "true", "1", "yes":
		return true
	default:
		return false
	}
}

func authorText(values map[string]metadataValue) string {
	for _, key := range []string{"Attribution", "Artist"} {
		value := plainText(metadataString(values, key))
		if usableAuthor(value) {
			return value
		}
	}
	return ""
}

func usableAuthor(author string) bool {
	normalized := strings.ToLower(strings.TrimSpace(author))
	if normalized == "" {
		return false
	}
	switch normalized {
	case "unknown", "unknown author", "n/a", "none":
		return false
	default:
		return true
	}
}

func (r *Resolver) wikidataImageFilenames(ctx context.Context, entityID string) ([]string, error) {
	query := url.Values{}
	query.Set("action", "wbgetclaims")
	query.Set("format", "json")
	query.Set("entity", entityID)
	query.Set("property", "P18")
	var response wikidataResponse
	if err := r.getJSON(ctx, r.wikidataEndpoint, query, &response); err != nil {
		return nil, err
	}
	if apiErrorPresent(response.Error) {
		var apiErr struct {
			Code string `json:"code"`
		}
		if json.Unmarshal(response.Error, &apiErr) == nil && apiErr.Code == "no-such-entity" {
			return nil, nil
		}
		return nil, errors.New("wikidata returned an error")
	}
	statements, err := parseWikidataClaims(response.Claims)
	if err != nil {
		return nil, err
	}
	var preferred, normal []string
	for _, claim := range statements {
		if claim.MainSnak.SnakType != "value" || claim.MainSnak.DataValue == nil {
			continue
		}
		var filename string
		if json.Unmarshal(claim.MainSnak.DataValue.Value, &filename) != nil || !validFilename(filename) {
			continue
		}
		switch claim.Rank {
		case "preferred":
			preferred = append(preferred, filename)
		case "normal":
			normal = append(normal, filename)
		}
	}
	filenames := append(preferred, normal...)
	if len(filenames) > maxWikidataCandidates {
		filenames = filenames[:maxWikidataCandidates]
	}
	return filenames, nil
}

func parseWikidataClaims(raw json.RawMessage) ([]wikidataStatement, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err == nil {
		p18, ok := fields["P18"]
		if !ok || strings.TrimSpace(string(p18)) == "null" {
			return nil, nil
		}
		var statements []wikidataStatement
		if err := json.Unmarshal(p18, &statements); err != nil {
			return nil, errors.New("invalid wikidata claims response")
		}
		return statements, nil
	}
	var array []json.RawMessage
	if err := json.Unmarshal(raw, &array); err == nil {
		// wbgetclaims may return an empty array instead of an object when the
		// entity has no claims at all.
		return nil, nil
	}
	return nil, errors.New("invalid wikidata claims response")
}

func (r *Resolver) getJSON(ctx context.Context, endpoint string, query url.Values, target any) error {
	endpointURL, err := url.Parse(endpoint)
	if err != nil || !r.allowedRequestURL(endpointURL) {
		return errors.New("invalid wikimedia endpoint")
	}
	endpointURL.RawQuery = query.Encode()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpointURL.String(), nil)
	if err != nil {
		return errors.New("create wikimedia request")
	}
	request.Header.Set("User-Agent", musicbrainz.UserAgent)
	request.Header.Set("Accept", "application/json")
	response, err := r.client.Do(request)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return errors.New("wikimedia request failed")
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return provideractivity.HTTPStatusError{Description: "wikimedia returned HTTP", Status: response.StatusCode}
	}
	contentType := strings.ToLower(strings.TrimSpace(strings.Split(response.Header.Get("Content-Type"), ";")[0]))
	if contentType != "application/json" && !strings.HasSuffix(contentType, "+json") {
		return errors.New("wikimedia returned an unexpected content type")
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return errors.New("read wikimedia response")
	}
	if len(body) > maxResponseBytes {
		return errors.New("wikimedia response exceeds size limit")
	}
	if err := json.Unmarshal(body, target); err != nil {
		return errors.New("invalid wikimedia response")
	}
	return nil
}

func (r *Resolver) allowedRequestURL(value *url.URL) bool {
	if value == nil || value.User != nil || value.Fragment != "" || value.RawQuery != "" {
		return false
	}
	if r.isTestHost(value) {
		return value.Scheme == "http" || value.Scheme == "https"
	}
	if value.Scheme != "https" || (value.Port() != "" && value.Port() != "443") {
		return false
	}
	switch strings.ToLower(value.Hostname()) {
	case "commons.wikimedia.org", "www.wikidata.org":
		return true
	default:
		return false
	}
}

func (r *Resolver) redirectAllowed(request *http.Request, via []*http.Request) bool {
	if request == nil || request.URL == nil || request.URL.User != nil || request.URL.Fragment != "" || len(via) == 0 || via[0].URL == nil {
		return false
	}
	if r.isTestHost(request.URL) {
		return request.URL.Scheme == "http" || request.URL.Scheme == "https"
	}
	return request.URL.Scheme == "https" &&
		(request.URL.Port() == "" || request.URL.Port() == "443") &&
		strings.EqualFold(request.URL.Hostname(), via[0].URL.Hostname())
}

func (r *Resolver) isTestHost(value *url.URL) bool {
	return value != nil && r.testHosts[strings.ToLower(value.Host)]
}

func commonsFileTitle(raw string) (string, bool) {
	value, err := url.Parse(raw)
	if err != nil || value.Scheme != "https" || !strings.EqualFold(value.Hostname(), "commons.wikimedia.org") ||
		(value.Port() != "" && value.Port() != "443") || value.User != nil || value.RawQuery != "" || value.Fragment != "" {
		return "", false
	}
	const prefix = "/wiki/File:"
	if !strings.HasPrefix(value.Path, prefix) {
		return "", false
	}
	name := strings.TrimPrefix(value.Path, prefix)
	if name == "" || strings.ContainsAny(name, "/\\") {
		return "", false
	}
	return normalizeFileTitle("File:" + name)
}

func wikidataEntityID(raw string) (string, bool) {
	value, err := url.Parse(raw)
	if err != nil || value.Scheme != "https" || !strings.EqualFold(value.Hostname(), "www.wikidata.org") ||
		(value.Port() != "" && value.Port() != "443") || value.User != nil || value.RawQuery != "" || value.Fragment != "" {
		return "", false
	}
	var id string
	switch {
	case strings.HasPrefix(value.Path, "/wiki/"):
		id = strings.TrimPrefix(value.Path, "/wiki/")
	case strings.HasPrefix(value.Path, "/entity/"):
		id = strings.TrimPrefix(value.Path, "/entity/")
	default:
		return "", false
	}
	if !validEntityID(id) {
		return "", false
	}
	return id, true
}

func validEntityID(value string) bool {
	if len(value) < 2 || len(value) > 20 || value[0] != 'Q' || value[1] == '0' {
		return false
	}
	for _, character := range value[1:] {
		if character < '0' || character > '9' {
			return false
		}
	}
	return true
}

func validFilename(value string) bool {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > 255 || value == "." || value == ".." || strings.ContainsAny(value, "/\\\x00") {
		return false
	}
	for _, character := range value {
		if unicode.IsControl(character) {
			return false
		}
	}
	return true
}

func normalizeFileTitle(value string) (string, bool) {
	value = strings.TrimSpace(value)
	if !strings.HasPrefix(value, "File:") {
		return "", false
	}
	name := strings.TrimSpace(strings.TrimPrefix(value, "File:"))
	if !validFilename(name) {
		return "", false
	}
	return "File:" + name, true
}

func normalizeThumbnailURL(raw string) (string, bool) {
	value, ok := parseWikimediaImageURL(raw)
	if !ok {
		return "", false
	}
	host := strings.ToLower(value.Hostname())
	if thumbnailUnscaled(raw) {
		// Commons returns the original file URL, rather than a /thumb/ URL,
		// when the requested box is at least as large as the source image.
		switch host {
		case "upload.wikimedia.org":
			if !strings.HasPrefix(value.Path, "/wikipedia/commons/") || strings.Contains(value.Path, "/thumb/") {
				return "", false
			}
		case "thumb.wikimedia.org":
			if !strings.HasPrefix(value.Path, "/wikipedia/commons/thumb/") {
				return "", false
			}
		default:
			return "", false
		}
		return value.String(), true
	}
	switch host {
	case "upload.wikimedia.org", "thumb.wikimedia.org":
		if !strings.HasPrefix(value.Path, "/wikipedia/commons/thumb/") {
			return "", false
		}
	default:
		return "", false
	}
	return value.String(), true
}

func normalizeOriginalImageURL(raw string) (string, bool) {
	value, ok := parseWikimediaImageURL(raw)
	if !ok || !strings.EqualFold(value.Hostname(), "upload.wikimedia.org") {
		return "", false
	}
	if !strings.HasPrefix(value.Path, "/wikipedia/commons/") || strings.Contains(value.Path, "/thumb/") {
		return "", false
	}
	return value.String(), true
}

func parseWikimediaImageURL(raw string) (*url.URL, bool) {
	value, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || value.Scheme != "https" || (value.Port() != "" && value.Port() != "443") ||
		value.User != nil || value.Fragment != "" {
		return nil, false
	}
	query := value.Query()
	for key := range query {
		if strings.HasPrefix(strings.ToLower(key), "utm_") {
			query.Del(key)
		}
	}
	if len(query) != 0 {
		return nil, false
	}
	value.RawQuery = ""
	if path.Clean(value.Path) != value.Path || !rasterExtensions[strings.ToLower(path.Ext(value.Path))] {
		return nil, false
	}
	return value, true
}

func normalizeCommonsSourceURL(raw string) (string, bool) {
	value, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || value.Scheme != "https" || !strings.EqualFold(value.Hostname(), "commons.wikimedia.org") ||
		(value.Port() != "" && value.Port() != "443") || value.User != nil || value.RawQuery != "" || value.Fragment != "" {
		return "", false
	}
	const prefix = "/wiki/File:"
	if !strings.HasPrefix(value.Path, prefix) || len(value.Path) <= len(prefix) || path.Clean(value.Path) != value.Path {
		return "", false
	}
	return value.String(), true
}

func normalizeLicenseURL(raw string) string {
	value, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (value.Scheme != "https" && value.Scheme != "http") || !strings.EqualFold(value.Hostname(), "creativecommons.org") ||
		(value.Port() != "" && value.Port() != "443") || value.User != nil || value.RawQuery != "" || value.Fragment != "" {
		return ""
	}
	if !strings.HasPrefix(value.Path, "/licenses/") && !strings.HasPrefix(value.Path, "/publicdomain/") {
		return ""
	}
	value.Scheme = "https"
	return value.String()
}

func apiErrorPresent(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	return trimmed != "" && trimmed != "null" && trimmed != "{}"
}

type metadataValue struct {
	Value json.RawMessage `json:"value"`
}

func metadataString(values map[string]metadataValue, keys ...string) string {
	for _, key := range keys {
		entry, ok := values[key]
		if !ok {
			continue
		}
		var value string
		if json.Unmarshal(entry.Value, &value) != nil || strings.TrimSpace(value) == "" {
			continue
		}
		return value
	}
	return ""
}

func plainText(value string) string {
	value = html.UnescapeString(html.UnescapeString(value))
	value = stripTags(value)
	var builder strings.Builder
	for _, character := range value {
		if unicode.IsControl(character) || unicode.Is(unicode.Cf, character) {
			builder.WriteRune(' ')
			continue
		}
		builder.WriteRune(character)
	}
	text := strings.Join(strings.Fields(builder.String()), " ")
	runes := []rune(text)
	if len(runes) > maxAttributionRunes {
		text = string(runes[:maxAttributionRunes])
	}
	return strings.TrimSpace(text)
}

func stripTags(value string) string {
	var builder strings.Builder
	inTag := false
	var quote rune
	for _, character := range value {
		if inTag {
			if quote != 0 {
				if character == quote {
					quote = 0
				}
				continue
			}
			switch character {
			case '"', '\'':
				quote = character
			case '>':
				inTag = false
				builder.WriteRune(' ')
			}
			continue
		}
		if character == '<' {
			inTag = true
			continue
		}
		builder.WriteRune(character)
	}
	return builder.String()
}

type commonsResponse struct {
	Error json.RawMessage `json:"error"`
	Query struct {
		Pages []commonsPage `json:"pages"`
	} `json:"query"`
}

type commonsPage struct {
	Title     string             `json:"title"`
	Missing   bool               `json:"missing"`
	ImageInfo []commonsImageInfo `json:"imageinfo"`
}

type commonsImageInfo struct {
	Size           int64                    `json:"size"`
	ThumbURL       string                   `json:"thumburl"`
	URL            string                   `json:"url"`
	DescriptionURL string                   `json:"descriptionurl"`
	MIME           string                   `json:"mime"`
	Width          int                      `json:"width"`
	Height         int                      `json:"height"`
	ThumbWidth     int                      `json:"thumbwidth"`
	ThumbHeight    int                      `json:"thumbheight"`
	ExtMetadata    map[string]metadataValue `json:"extmetadata"`
}

type wikidataResponse struct {
	Error  json.RawMessage `json:"error"`
	Claims json.RawMessage `json:"claims"`
}

type wikidataStatement struct {
	Rank     string `json:"rank"`
	MainSnak struct {
		SnakType  string `json:"snaktype"`
		DataValue *struct {
			Value json.RawMessage `json:"value"`
		} `json:"datavalue"`
	} `json:"mainsnak"`
}
