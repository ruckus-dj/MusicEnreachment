package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/artwork"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

var ErrLibraryArtistPhotoUnavailable = errors.New("library artist photo is temporarily unavailable")

var ErrLibraryArtistPhotoNotFound = errors.New("library artist photo not found")

var ErrArtistPhotoOriginalTooLarge = errors.New("artist photo original exceeds the size limit")

func IsLibraryArtistPhotoUnavailable(err error) bool {
	return errors.Is(err, ErrLibraryArtistPhotoUnavailable)
}

func IsLibraryArtistPhotoNotFound(err error) bool {
	return errors.Is(err, ErrLibraryArtistPhotoNotFound)
}

const (
	// Library artist photos are optional enrichment. Successful and absent
	// results are cached for hours, while a transient provider failure only
	// pauses new outbound requests briefly.
	libraryArtistPhotoSuccessTTL     = 24 * time.Hour
	libraryArtistPhotoNoPhotoTTL     = persistence.LibraryArtistPhotoNoPhotoTTL
	libraryArtistPhotoFailurePause   = time.Minute
	libraryArtistPhotoCacheCapacity  = 512
	libraryArtistPhotoConcurrency    = 2
	libraryArtistPhotoTimeout        = 15 * time.Second
	libraryArtistPhotoTileDimension  = 330
	libraryArtistPhotoOriginalPixels = 36_000_000
)

// LibraryArtistPhoto is the detached photo projection returned to clients. It
// is deliberately independent of the resolver implementation so the service can
// be tested without outbound HTTP.
type LibraryArtistPhoto struct {
	ImageURL    string  `json:"image_url"`
	OriginalURL string  `json:"-"`
	SourceURL   string  `json:"source_url"`
	Author      string  `json:"author"`
	License     string  `json:"license"`
	LicenseURL  *string `json:"license_url,omitempty"`

	// Provider identifies the attribution source. ProviderImage carries bytes
	// returned directly by a provider (Apple Music) until persist stores them;
	// neither field is part of the client contract.
	Provider      string                    `json:"-"`
	ProviderImage *ArtistPhotoProviderImage `json:"-"`
}

// ArtistPhotoProviderImage is a transient provider-downloaded artist image.
type ArtistPhotoProviderImage struct {
	Data []byte
	MIME string
}

// LibraryArtistPhotoResponse is empty when no verified photo exists. The photo
// key is omitted instead of being null so clients can distinguish "looked up,
// nothing found" from a failed lookup.
type LibraryArtistPhotoResponse struct {
	Photo *LibraryArtistPhoto `json:"photo,omitempty"`
}

// ArtistPhotoResolver resolves one MusicBrainz artist into a photo. A nil photo
// with a nil error means the provider has no usable photo.
type ArtistPhotoResolver interface {
	Resolve(context.Context, []musicbrainz.ArtistURLRelation, string, string) (*LibraryArtistPhoto, error)
}

// ArtistPhotoImageDownloader fetches the bounded provider thumbnail for an
// already-resolved photo. Implementations must re-validate the URL instead of
// following an arbitrary client-supplied address.
type ArtistPhotoImageDownloader interface {
	DownloadImage(context.Context, string) ([]byte, string, error)
}

// ArtistPhotoOriginalDownloader fetches a bounded original from an already
// validated provider URL. It must independently check the target again.
type ArtistPhotoOriginalDownloader interface {
	DownloadOriginal(context.Context, string) ([]byte, string, error)
}

// LibraryArtistPhotoImage is one durable thumbnail served from the same origin.
type LibraryArtistPhotoImage struct {
	MIME string
	Data []byte
}

type libraryArtistPhotoStore interface {
	ReadLibraryArtistPhoto(context.Context, string, string) (persistence.LibraryArtistPhotoRecord, error)
	SaveLibraryArtistPhoto(context.Context, persistence.LibraryArtistPhotoRecord) error
}

type libraryArtistPhotoRepository interface {
	ReadLibraryArtistPhotoBinding(context.Context, uuid.UUID) (persistence.LibraryArtistPhotoBinding, error)
}

type libraryArtistPhotoSettings interface {
	imagePolicyReader
	GetMusicBrainzConfig(context.Context) (settings.MusicBrainzConfig, error)
}

type libraryArtistPhotoProviderFactory interface {
	LookupArtistURLRelationsForConfig(context.Context, settings.MusicBrainzConfig, string) ([]musicbrainz.ArtistURLRelation, error)
}

type libraryArtistPhotoResult struct {
	photo *LibraryArtistPhoto
	err   error
}

type libraryArtistPhotoCacheEntry struct {
	photo     *LibraryArtistPhoto
	err       error
	expiresAt time.Time
}

type libraryArtistPhotoFlight struct {
	done   chan struct{}
	result libraryArtistPhotoResult
}

type libraryArtistPhotoCache struct {
	mu      sync.Mutex
	entries map[string]libraryArtistPhotoCacheEntry
	flights map[string]*libraryArtistPhotoFlight
	limit   int
}

func newLibraryArtistPhotoCache(limit int) *libraryArtistPhotoCache {
	if limit < 1 {
		limit = libraryArtistPhotoCacheCapacity
	}
	return &libraryArtistPhotoCache{
		entries: make(map[string]libraryArtistPhotoCacheEntry),
		flights: make(map[string]*libraryArtistPhotoFlight),
		limit:   limit,
	}
}

func (cache *libraryArtistPhotoCache) get(key string, now time.Time) (libraryArtistPhotoResult, bool) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	return cache.getLocked(key, now)
}

func (cache *libraryArtistPhotoCache) getLocked(key string, now time.Time) (libraryArtistPhotoResult, bool) {
	entry, ok := cache.entries[key]
	if !ok {
		return libraryArtistPhotoResult{}, false
	}
	if !now.Before(entry.expiresAt) {
		delete(cache.entries, key)
		return libraryArtistPhotoResult{}, false
	}
	return libraryArtistPhotoResult{photo: cloneLibraryArtistPhoto(entry.photo), err: entry.err}, true
}

func (cache *libraryArtistPhotoCache) put(key string, photo *LibraryArtistPhoto, err error, now time.Time, ttl time.Duration) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if _, exists := cache.entries[key]; !exists && len(cache.entries) >= cache.limit {
		cache.evictLocked(now)
	}
	cache.entries[key] = libraryArtistPhotoCacheEntry{
		photo: cloneLibraryArtistPhoto(photo), err: err, expiresAt: now.Add(ttl),
	}
}

// evictLocked removes expired entries first, then the entry closest to expiry.
// The bounded map is intentionally small and eviction runs only on insertion.
func (cache *libraryArtistPhotoCache) evictLocked(now time.Time) {
	for key, entry := range cache.entries {
		if !now.Before(entry.expiresAt) {
			delete(cache.entries, key)
		}
	}
	for len(cache.entries) >= cache.limit {
		var oldestKey string
		var oldest time.Time
		for key, entry := range cache.entries {
			if oldestKey == "" || entry.expiresAt.Before(oldest) {
				oldestKey, oldest = key, entry.expiresAt
			}
		}
		if oldestKey == "" {
			return
		}
		delete(cache.entries, oldestKey)
	}
}

// LibraryArtistPhotos reads a locally stored photo for a validated MusicBrainz
// artist link. Background resolution is explicit through Resolve and never runs
// from a read API.
type LibraryArtistPhotos struct {
	repository    libraryArtistPhotoRepository
	configuration libraryArtistPhotoSettings
	providers     libraryArtistPhotoProviderFactory
	resolver      ArtistPhotoResolver

	now   func() time.Time
	cache *libraryArtistPhotoCache
	slots chan struct{}
	// timeout bounds the whole in-memory resolution, including single-flight
	// and semaphore waits. It is a field so tests can shorten it.
	timeout time.Duration
}

func NewLibraryArtistPhotos(
	repository libraryArtistPhotoRepository,
	configuration libraryArtistPhotoSettings,
	providers libraryArtistPhotoProviderFactory,
	resolver ArtistPhotoResolver,
) *LibraryArtistPhotos {
	return &LibraryArtistPhotos{
		repository: repository, configuration: configuration, providers: providers, resolver: resolver,
		now: time.Now, cache: newLibraryArtistPhotoCache(libraryArtistPhotoCacheCapacity),
		slots: make(chan struct{}, libraryArtistPhotoConcurrency), timeout: libraryArtistPhotoTimeout,
	}
}

// Read returns the optional artist photo that is already stored locally. It
// never resolves provider metadata, downloads an image, or enqueues work.
// Opening an artist card therefore cannot depend on a provider response.
func (service *LibraryArtistPhotos) Read(ctx context.Context, artistID uuid.UUID) (LibraryArtistPhotoResponse, error) {
	if err := ctx.Err(); err != nil {
		return LibraryArtistPhotoResponse{}, err
	}
	if service == nil || service.repository == nil || service.configuration == nil {
		return LibraryArtistPhotoResponse{}, errors.New("library artist photos are unavailable")
	}
	if artistID == uuid.Nil {
		return LibraryArtistPhotoResponse{}, ErrLibraryArtistNotFound
	}
	artist, err := service.repository.ReadLibraryArtistPhotoBinding(ctx, artistID)
	if err != nil {
		return LibraryArtistPhotoResponse{}, fmt.Errorf("read library artist photo: %w", err)
	}
	if !artist.ArtistExists {
		return LibraryArtistPhotoResponse{}, ErrLibraryArtistNotFound
	}
	mbid := validatedMusicBrainzArtistMBID(artist.ProviderKeys)
	if mbid == "" {
		return LibraryArtistPhotoResponse{}, nil
	}
	config, err := service.configuration.GetMusicBrainzConfig(ctx)
	if err != nil {
		return LibraryArtistPhotoResponse{}, fmt.Errorf("%w: read MusicBrainz configuration: %w", ErrLibraryArtistPhotoUnavailable, err)
	}
	if config.Identity == "" {
		return LibraryArtistPhotoResponse{}, nil
	}
	photo, found, err := service.readStoredPhoto(ctx, config.Identity, mbid)
	if err != nil {
		return LibraryArtistPhotoResponse{}, err
	}
	if !found {
		return LibraryArtistPhotoResponse{}, nil
	}
	return LibraryArtistPhotoResponse{Photo: photo}, nil
}

// Resolve performs the background provider lookup for one exact artist and
// persists the verified photo. The durable photo worker uses it; any explicit
// refresh must use it too instead of a read API. A stored photo is returned
// without contacting a provider.
// ResolveBoundArtistPhoto rechecks the exact binding at the provider boundary.
// A relink between the worker's eligibility read and this call is not a request
// to download a different artist.
func (service *LibraryArtistPhotos) ResolveBoundArtistPhoto(ctx context.Context, artistID uuid.UUID, expectedMBID string) (LibraryArtistPhotoResponse, error) {
	if validatedMusicBrainzArtistMBID([]string{expectedMBID}) != expectedMBID || expectedMBID == "" {
		return LibraryArtistPhotoResponse{}, errors.New("artist photo binding identity is invalid")
	}
	return service.resolveArtistPhoto(ctx, artistID, expectedMBID)
}

func (service *LibraryArtistPhotos) resolveArtistPhoto(ctx context.Context, artistID uuid.UUID, expectedMBID string) (LibraryArtistPhotoResponse, error) {
	if err := ctx.Err(); err != nil {
		return LibraryArtistPhotoResponse{}, err
	}
	if service == nil || service.repository == nil || service.configuration == nil ||
		service.providers == nil || service.resolver == nil ||
		service.cache == nil || service.slots == nil || service.now == nil {
		return LibraryArtistPhotoResponse{}, errors.New("library artist photos are unavailable")
	}
	if artistID == uuid.Nil {
		return LibraryArtistPhotoResponse{}, ErrLibraryArtistNotFound
	}
	artist, err := service.repository.ReadLibraryArtistPhotoBinding(ctx, artistID)
	if err != nil {
		return LibraryArtistPhotoResponse{}, fmt.Errorf("resolve library artist photo: %w", err)
	}
	if !artist.ArtistExists {
		if expectedMBID != "" {
			return LibraryArtistPhotoResponse{}, nil
		}
		return LibraryArtistPhotoResponse{}, ErrLibraryArtistNotFound
	}
	mbid := validatedMusicBrainzArtistMBID(artist.ProviderKeys)
	if mbid == "" || expectedMBID != "" && mbid != expectedMBID {
		return LibraryArtistPhotoResponse{}, nil
	}
	config, err := service.configuration.GetMusicBrainzConfig(ctx)
	if err != nil {
		return LibraryArtistPhotoResponse{}, fmt.Errorf("%w: read MusicBrainz configuration: %w", ErrLibraryArtistPhotoUnavailable, err)
	}
	if config.Identity == "" {
		return LibraryArtistPhotoResponse{}, fmt.Errorf("%w: MusicBrainz configuration is not saved", ErrLibraryArtistPhotoUnavailable)
	}
	if photo, found, err := service.readStoredPhoto(ctx, config.Identity, mbid); err != nil {
		return LibraryArtistPhotoResponse{}, err
	} else if found {
		return LibraryArtistPhotoResponse{Photo: photo}, nil
	}
	result := service.resolve(ctx, config, mbid)
	if result.err != nil {
		return LibraryArtistPhotoResponse{}, fmt.Errorf("%w: %w", ErrLibraryArtistPhotoUnavailable, result.err)
	}
	if result.photo == nil {
		return LibraryArtistPhotoResponse{}, nil
	}
	return LibraryArtistPhotoResponse{Photo: cloneLibraryArtistPhoto(result.photo)}, nil
}

// Image reads only the durable thumbnail for one local artist. It never resolves
// provider metadata or downloads an image.
func (service *LibraryArtistPhotos) Image(ctx context.Context, artistID uuid.UUID) (LibraryArtistPhotoImage, error) {
	if err := ctx.Err(); err != nil {
		return LibraryArtistPhotoImage{}, err
	}
	if service == nil || service.repository == nil || service.configuration == nil ||
		service.cache == nil || service.now == nil {
		return LibraryArtistPhotoImage{}, fmt.Errorf("%w: library artist photos are unavailable", ErrLibraryArtistPhotoUnavailable)
	}
	if artistID == uuid.Nil {
		return LibraryArtistPhotoImage{}, ErrLibraryArtistNotFound
	}
	artist, err := service.repository.ReadLibraryArtistPhotoBinding(ctx, artistID)
	if err != nil {
		return LibraryArtistPhotoImage{}, fmt.Errorf("read library artist photo image: %w", err)
	}
	if !artist.ArtistExists {
		return LibraryArtistPhotoImage{}, ErrLibraryArtistNotFound
	}
	mbid := validatedMusicBrainzArtistMBID(artist.ProviderKeys)
	if mbid == "" {
		return LibraryArtistPhotoImage{}, ErrLibraryArtistPhotoNotFound
	}
	config, err := service.configuration.GetMusicBrainzConfig(ctx)
	if err != nil {
		return LibraryArtistPhotoImage{}, fmt.Errorf("%w: read MusicBrainz configuration: %w", ErrLibraryArtistPhotoUnavailable, err)
	}
	if config.Identity == "" {
		return LibraryArtistPhotoImage{}, fmt.Errorf("%w: MusicBrainz configuration is not saved", ErrLibraryArtistPhotoUnavailable)
	}
	store, ok := service.repository.(libraryArtistPhotoStore)
	if !ok {
		return LibraryArtistPhotoImage{}, fmt.Errorf("%w: durable artist photos are unavailable", ErrLibraryArtistPhotoUnavailable)
	}
	record, err := store.ReadLibraryArtistPhoto(ctx, config.Identity, mbid)
	if errors.Is(err, persistence.ErrLibraryArtistPhotoNotFound) {
		return LibraryArtistPhotoImage{}, ErrLibraryArtistPhotoNotFound
	}
	if err != nil {
		return LibraryArtistPhotoImage{}, fmt.Errorf("%w: %w", ErrLibraryArtistPhotoUnavailable, err)
	}
	return LibraryArtistPhotoImage{MIME: record.MIME, Data: append([]byte(nil), record.Data...)}, nil
}

func (service *LibraryArtistPhotos) readStoredPhoto(ctx context.Context, configIdentity, mbid string) (*LibraryArtistPhoto, bool, error) {
	store, ok := service.repository.(libraryArtistPhotoStore)
	if !ok {
		return nil, false, nil
	}
	record, err := store.ReadLibraryArtistPhoto(ctx, configIdentity, mbid)
	if errors.Is(err, persistence.ErrLibraryArtistPhotoNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("%w: %w", ErrLibraryArtistPhotoUnavailable, err)
	}
	return libraryArtistPhotoFromRecord(record), true, nil
}

func libraryArtistPhotoFromRecord(record persistence.LibraryArtistPhotoRecord) *LibraryArtistPhoto {
	result := &LibraryArtistPhoto{
		ImageURL: record.ImageURL, SourceURL: record.SourceURL,
		Author: record.Author, License: record.License, Provider: record.Provider,
	}
	if record.LicenseURL != nil {
		value := *record.LicenseURL
		result.LicenseURL = &value
	}
	return result
}

// validatedMusicBrainzArtistMBID returns a canonical MBID only when the local
// artist has one unambiguous, valid MusicBrainz binding. Invalid provider keys
// are ignored; two distinct valid keys make the identity ambiguous.
func validatedMusicBrainzArtistMBID(keys []string) string {
	return persistence.CanonicalMusicBrainzArtistMBID(keys)
}

func (service *LibraryArtistPhotos) resolve(ctx context.Context, config settings.MusicBrainzConfig, mbid string) libraryArtistPhotoResult {
	// The deadline covers the whole resolution, including waiting behind the
	// single-flight entry and the bounded concurrency slot. A caller context
	// without its own deadline therefore cannot wait indefinitely.
	timeout := service.timeout
	if timeout <= 0 {
		timeout = libraryArtistPhotoTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	policy, err := service.configuration.GetMediaPolicy(ctx)
	if err != nil {
		return libraryArtistPhotoResult{err: err}
	}
	order := policy.ArtistImages
	if len(order) == 0 {
		return libraryArtistPhotoResult{}
	}
	key := config.Identity + "\x00" + mbid + "\x00" + strings.Join(order, ",")
	if err := persistence.MediaPolicy(ctx, order); err != nil {
		return libraryArtistPhotoResult{err: err}
	}
	if persistence.MediaDeliveryID(ctx) != 0 {
		// Share the result cache and capacity, never another owner's ACK.
		return service.load(ctx, config, mbid, key, order)
	}
	if result, ok := service.cache.get(key, service.now()); ok {
		return result
	}
	service.cache.mu.Lock()
	if result, ok := service.cache.getLocked(key, service.now()); ok {
		service.cache.mu.Unlock()
		return result
	}
	if flight, ok := service.cache.flights[key]; ok {
		service.cache.mu.Unlock()
		select {
		case <-flight.done:
			result := flight.result
			result.photo = cloneLibraryArtistPhoto(result.photo)
			return result
		case <-ctx.Done():
			return libraryArtistPhotoResult{err: ctx.Err()}
		}
	}
	// Bound pending single-flight entries independently of the TTL cache so a
	// burst of distinct artists cannot grow memory without limit.
	if len(service.cache.flights) >= service.cache.limit {
		service.cache.mu.Unlock()
		return libraryArtistPhotoResult{err: errors.New("library artist photo requests are saturated")}
	}
	flight := &libraryArtistPhotoFlight{done: make(chan struct{})}
	service.cache.flights[key] = flight
	service.cache.mu.Unlock()

	result := service.load(ctx, config, mbid, key, order)
	service.cache.mu.Lock()
	delete(service.cache.flights, key)
	flight.result = result
	close(flight.done)
	service.cache.mu.Unlock()
	return result
}

func (service *LibraryArtistPhotos) load(ctx context.Context, config settings.MusicBrainzConfig, mbid, key string, order []string) libraryArtistPhotoResult {
	select {
	case service.slots <- struct{}{}:
		defer func() { <-service.slots }()
	case <-ctx.Done():
		return libraryArtistPhotoResult{err: ctx.Err()}
	}
	// Another MBID may have filled the cache while this request waited for a
	// concurrency slot.
	if result, ok := service.cache.get(key, service.now()); ok {
		return result
	}
	relations, err := service.providers.LookupArtistURLRelationsForConfig(ctx, config, mbid)
	if errors.Is(err, persistence.ErrMediaHandoff) || errors.Is(err, persistence.ErrMediaStorage) || errors.Is(err, persistence.ErrCoverFrontStale) {
		return libraryArtistPhotoResult{err: err}
	}
	if err == nil {
		var failure error
		for i, code := range order {
			if ctx.Err() != nil {
				break
			}
			attempt := ctx
			cancel := func() {}
			if i+1 < len(order) {
				if deadline, ok := ctx.Deadline(); ok {
					attempt, cancel = context.WithTimeout(ctx, time.Until(deadline)/time.Duration(len(order)-i))
				}
			}
			photo, lookupErr := service.resolver.Resolve(attempt, relations, mbid, code)
			photo = normalizedLibraryArtistPhoto(photo)
			if lookupErr == nil {
				lookupErr = attempt.Err()
			}
			if lookupErr == nil && photo != nil && (photo.ImageURL != "" || photo.OriginalURL != "") {
				lookupErr = service.persist(attempt, config, mbid, photo)
				if lookupErr == nil {
					cancel()
					photo.ProviderImage = nil
					service.cache.put(key, photo, nil, service.now(), libraryArtistPhotoSuccessTTL)
					return libraryArtistPhotoResult{photo: photo}
				}
				if errors.Is(lookupErr, errArtistPhotoSave) {
					cancel()
					failure = lookupErr
					break
				}
			}
			cancel()
			failure = errors.Join(failure, lookupErr)
		}
		err = failure
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		if cacheableArtistPhotoFailure(ctx) {
			service.cache.put(key, nil, err, service.now(), libraryArtistPhotoFailurePause)
		}
		return libraryArtistPhotoResult{err: err}
	}
	service.cache.put(key, nil, nil, service.now(), libraryArtistPhotoNoPhotoTTL)
	return libraryArtistPhotoResult{}
}

var errArtistPhotoSave = errors.New("save library artist photo")

// persist records the exact original and a bounded local tile atomically with
// the verified attribution. If only a provider thumbnail is available, it can
// still be stored for display. The image endpoint never serves the original.
func (service *LibraryArtistPhotos) persist(ctx context.Context, config settings.MusicBrainzConfig, mbid string, photo *LibraryArtistPhoto) error {
	store, ok := service.repository.(libraryArtistPhotoStore)
	if !ok {
		return nil
	}
	record := persistence.LibraryArtistPhotoRecord{
		ConfigIdentity: config.Identity, Provider: photo.Provider, ImageURL: photo.ImageURL,
		SourceURL: photo.SourceURL, Author: photo.Author, License: photo.License,
		LicenseURL: photo.LicenseURL,
	}
	if photo.ProviderImage != nil {
		if err := attachArtistPhotoDownloadedOriginal(ctx, photo.ProviderImage.Data, photo.ProviderImage.MIME, &record); err != nil {
			return err
		}
	} else if photo.OriginalURL != "" {
		err := service.attachArtistPhotoOriginal(ctx, photo.OriginalURL, &record)
		if err != nil && (!errors.Is(err, ErrArtistPhotoOriginalTooLarge) ||
			photo.ImageURL == "" || photo.ImageURL == photo.OriginalURL) {
			return err
		}
	}
	if record.Data == nil {
		downloader, ok := service.resolver.(ArtistPhotoImageDownloader)
		if !ok {
			if photo.OriginalURL != "" {
				return ErrArtistPhotoOriginalTooLarge
			}
			return nil
		}
		data, mime, err := downloader.DownloadImage(ctx, photo.ImageURL)
		if err != nil {
			return fmt.Errorf("download artist photo: %w", err)
		}
		record.Data, record.MIME = data, strings.ToLower(strings.TrimSpace(mime))
	}
	width, height, err := validateArtistPhotoImage(record.Data, record.MIME, persistence.MaxLibraryArtistPhotoBytes)
	if err != nil {
		return fmt.Errorf("validate artist photo thumbnail: %w", err)
	}
	if width > persistence.MaxLibraryArtistPhotoDimension || height > persistence.MaxLibraryArtistPhotoDimension {
		return errors.New("artist photo thumbnail dimensions exceed the limit")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	artistMBID, err := uuid.Parse(mbid)
	if err != nil || artistMBID == uuid.Nil {
		return errors.New("artist MBID is invalid")
	}
	record.ArtistMBID, record.Width, record.Height = artistMBID, width, height
	record.FetchedAt = service.now()
	if err := store.SaveLibraryArtistPhoto(ctx, record); err != nil {
		return fmt.Errorf("%w: %w", errArtistPhotoSave, err)
	}
	photo.ImageURL = record.ImageURL
	return nil
}

// attachArtistPhotoDownloadedOriginal stores provider-returned bytes as the
// optional original and derives the same bounded local tile used for Commons
// originals. Apple Music returns the image directly, so there is no URL to
// download again.
func attachArtistPhotoDownloadedOriginal(ctx context.Context, data []byte, mime string, record *persistence.LibraryArtistPhotoRecord) error {
	if len(data) == 0 || len(data) > persistence.MaxLibraryArtistPhotoOriginalBytes {
		return ErrArtistPhotoOriginalTooLarge
	}
	mime = strings.ToLower(strings.TrimSpace(mime))
	width, height, err := validateArtistPhotoImage(data, mime, persistence.MaxLibraryArtistPhotoOriginalBytes)
	if errors.Is(err, artwork.ErrDimensionsExceeded) {
		return ErrArtistPhotoOriginalTooLarge
	}
	if err != nil {
		return fmt.Errorf("validate downloaded artist photo original: %w", err)
	}
	if int64(width)*int64(height) > libraryArtistPhotoOriginalPixels {
		return ErrArtistPhotoOriginalTooLarge
	}
	thumbnail, err := renderArtworkThumbnail(ctx, data, libraryArtistPhotoTileDimension)
	if err != nil {
		return fmt.Errorf("render downloaded artist photo thumbnail: %w", err)
	}
	record.OriginalData, record.OriginalMIME = data, mime
	record.Data, record.MIME = thumbnail, "image/png"
	return nil
}

func (service *LibraryArtistPhotos) attachArtistPhotoOriginal(ctx context.Context, originalURL string, record *persistence.LibraryArtistPhotoRecord) error {
	downloader, ok := service.resolver.(ArtistPhotoOriginalDownloader)
	if !ok {
		return errors.New("artist photo original downloader is unavailable")
	}
	data, mime, err := downloader.DownloadOriginal(ctx, originalURL)
	if err != nil {
		return fmt.Errorf("download artist photo original: %w", err)
	}
	if len(data) > persistence.MaxLibraryArtistPhotoOriginalBytes {
		return ErrArtistPhotoOriginalTooLarge
	}
	mime = strings.ToLower(strings.TrimSpace(mime))
	width, height, err := validateArtistPhotoImage(data, mime, persistence.MaxLibraryArtistPhotoOriginalBytes)
	if errors.Is(err, artwork.ErrDimensionsExceeded) {
		return ErrArtistPhotoOriginalTooLarge
	}
	if err != nil {
		return fmt.Errorf("validate artist photo original: %w", err)
	}
	if int64(width)*int64(height) > libraryArtistPhotoOriginalPixels {
		return ErrArtistPhotoOriginalTooLarge
	}
	thumbnail, err := renderArtworkThumbnail(ctx, data, libraryArtistPhotoTileDimension)
	if err != nil {
		return fmt.Errorf("render artist photo thumbnail: %w", err)
	}
	record.OriginalData, record.OriginalMIME = data, mime
	record.Data, record.MIME = thumbnail, "image/png"
	record.ImageURL = originalURL
	return nil
}

func validateArtistPhotoImage(data []byte, mime string, maxBytes int) (width, height int, err error) {
	if len(data) == 0 || len(data) > maxBytes {
		return 0, 0, errors.New("artist photo exceeds the size limit")
	}
	format, width, height, err := artwork.Inspect(data)
	if err != nil {
		return 0, 0, fmt.Errorf("inspect artist photo: %w", err)
	}
	if mime != "image/"+format {
		return 0, 0, errors.New("artist photo MIME type does not match its bytes")
	}
	switch mime {
	case "image/png", "image/jpeg", "image/webp", "image/gif":
	default:
		return 0, 0, errors.New("artist photo MIME type is unsupported")
	}
	if err := artwork.ValidateEncoding(data, format); err != nil {
		return 0, 0, fmt.Errorf("validate artist photo encoding: %w", err)
	}
	return width, height, nil
}

// cacheableArtistPhotoFailure stores a transient failure cooldown unless the
// caller itself canceled the request. A missing cause means the resolver failed
// while the context was still active; an exceeded deadline is our own bounded
// timeout and remains cacheable.
func cacheableArtistPhotoFailure(ctx context.Context) bool {
	cause := context.Cause(ctx)
	return cause == nil || errors.Is(cause, context.DeadlineExceeded)
}

func normalizedLibraryArtistPhoto(photo *LibraryArtistPhoto) *LibraryArtistPhoto {
	if photo == nil {
		return nil
	}
	result := *photo
	result.ImageURL = strings.TrimSpace(result.ImageURL)
	result.OriginalURL = strings.TrimSpace(result.OriginalURL)
	result.SourceURL = strings.TrimSpace(result.SourceURL)
	result.Author = strings.TrimSpace(result.Author)
	result.License = strings.TrimSpace(result.License)
	result.Provider = strings.TrimSpace(result.Provider)
	if result.ProviderImage != nil {
		result.ProviderImage = &ArtistPhotoProviderImage{
			Data: result.ProviderImage.Data,
			MIME: strings.ToLower(strings.TrimSpace(result.ProviderImage.MIME)),
		}
	}
	if result.LicenseURL != nil {
		value := strings.TrimSpace(*result.LicenseURL)
		result.LicenseURL = &value
	}
	return &result
}

func cloneLibraryArtistPhoto(photo *LibraryArtistPhoto) *LibraryArtistPhoto {
	if photo == nil {
		return nil
	}
	result := *photo
	if photo.LicenseURL != nil {
		value := *photo.LicenseURL
		result.LicenseURL = &value
	}
	return &result
}
