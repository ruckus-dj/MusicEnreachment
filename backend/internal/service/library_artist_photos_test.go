package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"image"
	"image/color"
	"image/png"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/artwork"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

// Exercise the resolver/cache across many provider bindings. The production
// worker additionally supplies the expected identity.
func (service *LibraryArtistPhotos) Resolve(ctx context.Context, artistID uuid.UUID) (LibraryArtistPhotoResponse, error) {
	return service.resolveArtistPhoto(ctx, artistID, "")
}

type artistPhotoRepositoryFixture struct {
	mu      sync.Mutex
	binding persistence.LibraryArtistPhotoBinding
	byID    map[uuid.UUID]persistence.LibraryArtistPhotoBinding
	err     error
	reads   int
}

func (repository *artistPhotoRepositoryFixture) ReadLibraryArtistPhotoBinding(_ context.Context, id uuid.UUID) (persistence.LibraryArtistPhotoBinding, error) {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	repository.reads++
	if repository.err != nil {
		return persistence.LibraryArtistPhotoBinding{}, repository.err
	}
	if repository.byID != nil {
		return repository.byID[id], nil
	}
	return repository.binding, nil
}

type artistPhotoStoreFixture struct {
	mu      sync.Mutex
	records map[string]persistence.LibraryArtistPhotoRecord
	reads   int
	saves   int
	err     error
}

func artistPhotoStoreKey(identity, mbid string) string {
	return identity + "\x00" + mbid
}

func (store *artistPhotoStoreFixture) ReadLibraryArtistPhoto(_ context.Context, identity, mbid string) (persistence.LibraryArtistPhotoRecord, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.reads++
	if store.err != nil {
		return persistence.LibraryArtistPhotoRecord{}, store.err
	}
	record, ok := store.records[artistPhotoStoreKey(identity, mbid)]
	if !ok {
		return persistence.LibraryArtistPhotoRecord{}, persistence.ErrLibraryArtistPhotoNotFound
	}
	return record, nil
}

func (store *artistPhotoStoreFixture) SaveLibraryArtistPhoto(_ context.Context, record persistence.LibraryArtistPhotoRecord) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.saves++
	if store.err != nil {
		return store.err
	}
	if store.records == nil {
		store.records = make(map[string]persistence.LibraryArtistPhotoRecord)
	}
	store.records[artistPhotoStoreKey(record.ConfigIdentity, record.ArtistMBID.String())] = record
	return nil
}

func (store *artistPhotoStoreFixture) record(identity, mbid string) (persistence.LibraryArtistPhotoRecord, bool) {
	store.mu.Lock()
	defer store.mu.Unlock()
	record, ok := store.records[artistPhotoStoreKey(identity, mbid)]
	return record, ok
}

type artistPhotoDurableRepositoryFixture struct {
	artistPhotoRepositoryFixture
	store artistPhotoStoreFixture
}

func (repository *artistPhotoDurableRepositoryFixture) ReadLibraryArtistPhoto(ctx context.Context, identity, mbid string) (persistence.LibraryArtistPhotoRecord, error) {
	return repository.store.ReadLibraryArtistPhoto(ctx, identity, mbid)
}

func (repository *artistPhotoDurableRepositoryFixture) SaveLibraryArtistPhoto(ctx context.Context, record persistence.LibraryArtistPhotoRecord) error {
	return repository.store.SaveLibraryArtistPhoto(ctx, record)
}

type artistPhotoDurableResolverFixture struct {
	artistPhotoResolverFixture
	download artistPhotoDownloaderFixture
}

func (fixture *artistPhotoDurableResolverFixture) DownloadImage(ctx context.Context, imageURL string) ([]byte, string, error) {
	return fixture.download.DownloadImage(ctx, imageURL)
}

type artistPhotoOriginalResolverFixture struct {
	artistPhotoResolverFixture
	download artistPhotoDownloaderFixture
	original artistPhotoOriginalDownloaderFixture
}

func (fixture *artistPhotoOriginalResolverFixture) DownloadImage(ctx context.Context, imageURL string) ([]byte, string, error) {
	return fixture.download.DownloadImage(ctx, imageURL)
}

func (fixture *artistPhotoOriginalResolverFixture) DownloadOriginal(ctx context.Context, imageURL string) ([]byte, string, error) {
	return fixture.original.DownloadOriginal(ctx, imageURL)
}

type artistPhotoOriginalDownloaderFixture struct {
	mu   sync.Mutex
	data []byte
	mime string
	err  error
	urls []string
}

func (fixture *artistPhotoOriginalDownloaderFixture) DownloadOriginal(_ context.Context, imageURL string) ([]byte, string, error) {
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	fixture.urls = append(fixture.urls, imageURL)
	return append([]byte(nil), fixture.data...), fixture.mime, fixture.err
}

func (fixture *artistPhotoOriginalDownloaderFixture) callCount() int {
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	return len(fixture.urls)
}

type artistPhotoDownloaderFixture struct {
	mu   sync.Mutex
	data []byte
	mime string
	err  error
	urls []string
}

func (fixture *artistPhotoDownloaderFixture) DownloadImage(_ context.Context, imageURL string) ([]byte, string, error) {
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	fixture.urls = append(fixture.urls, imageURL)
	return append([]byte(nil), fixture.data...), fixture.mime, fixture.err
}

func (fixture *artistPhotoDownloaderFixture) callCount() int {
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	return len(fixture.urls)
}

type artistPhotoSettingsFixture struct {
	config settings.MusicBrainzConfig
	err    error
	reads  atomic.Int64
}

func (fixture *artistPhotoSettingsFixture) GetMusicBrainzConfig(context.Context) (settings.MusicBrainzConfig, error) {
	fixture.reads.Add(1)
	return fixture.config, fixture.err
}

type artistPhotoProviderFactoryFixture struct {
	provider *musicbrainz.Provider
	err      error
	calls    atomic.Int64
}

func (fixture *artistPhotoProviderFactoryFixture) LookupArtistURLRelationsForConfig(context.Context, settings.MusicBrainzConfig, string) ([]musicbrainz.ArtistURLRelation, error) {
	fixture.calls.Add(1)
	if fixture.err != nil {
		return nil, fixture.err
	}
	if fixture.provider == nil {
		return nil, errors.New("MusicBrainz provider is unavailable")
	}
	return nil, nil
}

type artistPhotoResolverFixture struct {
	mu        sync.Mutex
	photos    []*LibraryArtistPhoto
	errs      []error
	calls     []string
	codes     []string
	active    int
	maxActive int
	delay     time.Duration
	block     chan struct{}
}

func (fixture *artistPhotoResolverFixture) Resolve(ctx context.Context, _ []musicbrainz.ArtistURLRelation, mbid, code string) (*LibraryArtistPhoto, error) {
	fixture.mu.Lock()
	fixture.calls = append(fixture.calls, mbid)
	fixture.codes = append(fixture.codes, code)
	fixture.active++
	if fixture.active > fixture.maxActive {
		fixture.maxActive = fixture.active
	}
	index := len(fixture.calls) - 1
	fixture.mu.Unlock()

	if fixture.block != nil {
		select {
		case <-fixture.block:
		case <-ctx.Done():
		}
	}
	if fixture.delay > 0 {
		time.Sleep(fixture.delay)
	}

	fixture.mu.Lock()
	fixture.active--
	photo := fixture.photos[min(index, len(fixture.photos)-1)]
	var err error
	if len(fixture.errs) > 0 {
		err = fixture.errs[min(index, len(fixture.errs)-1)]
	}
	fixture.mu.Unlock()
	return photo, err
}

func (fixture *artistPhotoResolverFixture) callCount() int {
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	return len(fixture.calls)
}

func testArtistPhotoProvider(t *testing.T) *musicbrainz.Provider {
	t.Helper()
	provider, err := musicbrainz.NewProvider(musicbrainz.ProviderOptions{BaseURL: musicbrainz.OfficialWebsite})
	if err != nil {
		t.Fatalf("create MusicBrainz provider: %v", err)
	}
	return provider
}

func artistPhotoBinding(keys ...string) persistence.LibraryArtistPhotoBinding {
	return persistence.LibraryArtistPhotoBinding{ArtistExists: true, ProviderKeys: keys}
}

func photoFixture() *LibraryArtistPhoto {
	licenseURL := "https://creativecommons.org/licenses/by-sa/4.0/"
	return &LibraryArtistPhoto{
		ImageURL:   "https://upload.wikimedia.org/photo.jpg",
		SourceURL:  "https://commons.wikimedia.org/wiki/File:Photo.jpg",
		Author:     "Photographer",
		License:    "CC BY-SA 4.0",
		LicenseURL: &licenseURL,
	}
}

func TestValidatedMusicBrainzArtistMBID(t *testing.T) {
	valid := uuid.NewString()
	other := uuid.NewString()
	tests := []struct {
		name string
		keys []string
		want string
	}{
		{name: "none"},
		{name: "invalid mbid", keys: []string{"not-an-mbid"}},
		{name: "nil mbid", keys: []string{uuid.Nil.String()}},
		{name: "uppercase mbid", keys: []string{uppercaseMBID(valid)}, want: valid},
		{name: "valid", keys: []string{valid}, want: valid},
		{name: "duplicate", keys: []string{valid, valid}, want: valid},
		{name: "ambiguous", keys: []string{valid, other}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := validatedMusicBrainzArtistMBID(test.keys); got != test.want {
				t.Fatalf("validated MBID = %q, want %q", got, test.want)
			}
		})
	}
}

func uppercaseMBID(value string) string {
	upper := make([]byte, len(value))
	for i := range value {
		c := value[i]
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		upper[i] = c
	}
	return string(upper)
}

func TestLibraryArtistPhotosCachesSuccessfulPhoto(t *testing.T) {
	artistID, mbid := uuid.New(), uuid.NewString()
	repository := &artistPhotoRepositoryFixture{binding: artistPhotoBinding(mbid)}
	configuration := &artistPhotoSettingsFixture{config: settings.MusicBrainzConfig{Identity: "config-1"}}
	factory := &artistPhotoProviderFactoryFixture{provider: testArtistPhotoProvider(t)}
	resolver := &artistPhotoResolverFixture{photos: []*LibraryArtistPhoto{photoFixture()}}
	photos := NewLibraryArtistPhotos(repository, configuration, factory, resolver)

	first, err := photos.Resolve(context.Background(), artistID)
	if err != nil {
		t.Fatalf("first read: %v", err)
	}
	if first.Photo == nil || first.Photo.ImageURL != "https://upload.wikimedia.org/photo.jpg" {
		t.Fatalf("first photo = %#v", first.Photo)
	}
	first.Photo.Author = "mutated"
	second, err := photos.Resolve(context.Background(), artistID)
	if err != nil {
		t.Fatalf("second read: %v", err)
	}
	if second.Photo == nil || second.Photo.Author != "Photographer" {
		t.Fatalf("cached photo was mutated: %#v", second.Photo)
	}
	if resolver.callCount() != 1 || factory.calls.Load() != 1 || configuration.reads.Load() != 2 {
		t.Fatalf("resolver calls = %d, factory calls = %d, config reads = %d", resolver.callCount(), factory.calls.Load(), configuration.reads.Load())
	}
}

func TestLibraryArtistPhotosCachesNoPhoto(t *testing.T) {
	artistID, mbid := uuid.New(), uuid.NewString()
	repository := &artistPhotoRepositoryFixture{binding: artistPhotoBinding(mbid)}
	configuration := &artistPhotoSettingsFixture{config: settings.MusicBrainzConfig{Identity: "config-1"}}
	factory := &artistPhotoProviderFactoryFixture{provider: testArtistPhotoProvider(t)}
	resolver := &artistPhotoResolverFixture{photos: []*LibraryArtistPhoto{nil}}
	photos := NewLibraryArtistPhotos(repository, configuration, factory, resolver)

	for range 2 {
		result, err := photos.Resolve(context.Background(), artistID)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if result.Photo != nil {
			t.Fatalf("photo = %#v, want none", result.Photo)
		}
	}
	if resolver.callCount() != 1 {
		t.Fatalf("resolver calls = %d, want 1", resolver.callCount())
	}
}

func TestLibraryArtistPhotosDoesNotRetargetAnOldBinding(t *testing.T) {
	t.Parallel()
	repository := &artistPhotoRepositoryFixture{binding: artistPhotoBinding(uuid.NewString())}
	configuration := &artistPhotoSettingsFixture{config: settings.MusicBrainzConfig{Identity: "config-1"}}
	factory := &artistPhotoProviderFactoryFixture{provider: testArtistPhotoProvider(t)}
	resolver := &artistPhotoResolverFixture{}
	photos := NewLibraryArtistPhotos(repository, configuration, factory, resolver)

	result, err := photos.ResolveBoundArtistPhoto(t.Context(), uuid.New(), uuid.NewString())
	if err != nil || result.Photo != nil || factory.calls.Load() != 0 || resolver.callCount() != 0 {
		t.Fatalf("relinked artist used the old delivery: response=%+v calls=%d err=%v", result, factory.calls.Load(), err)
	}
}

func TestLibraryArtistPhotosNeverResolvesWithoutValidatedMBID(t *testing.T) {
	valid := uuid.NewString()
	other := uuid.NewString()
	tests := []struct {
		name  string
		keys  []string
		exist bool
	}{
		{name: "no links", exist: true},
		{name: "invalid key", keys: []string{"broken"}, exist: true},
		{name: "ambiguous keys", keys: []string{valid, other}, exist: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			artistID := uuid.New()
			repository := &artistPhotoRepositoryFixture{binding: persistence.LibraryArtistPhotoBinding{ArtistExists: test.exist, ProviderKeys: test.keys}}
			configuration := &artistPhotoSettingsFixture{config: settings.MusicBrainzConfig{Identity: "config-1"}}
			factory := &artistPhotoProviderFactoryFixture{provider: testArtistPhotoProvider(t)}
			resolver := &artistPhotoResolverFixture{photos: []*LibraryArtistPhoto{photoFixture()}}
			photos := NewLibraryArtistPhotos(repository, configuration, factory, resolver)

			result, err := photos.Read(context.Background(), artistID)
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if result.Photo != nil {
				t.Fatalf("photo = %#v, want none", result.Photo)
			}
			if resolver.callCount() != 0 || factory.calls.Load() != 0 || configuration.reads.Load() != 0 {
				t.Fatalf("resolver calls = %d, factory calls = %d, config reads = %d, want none",
					resolver.callCount(), factory.calls.Load(), configuration.reads.Load())
			}
		})
	}
}

func TestLibraryArtistPhotosReturnsNotFound(t *testing.T) {
	photos := NewLibraryArtistPhotos(
		&artistPhotoRepositoryFixture{},
		&artistPhotoSettingsFixture{config: settings.MusicBrainzConfig{Identity: "config-1"}},
		&artistPhotoProviderFactoryFixture{provider: testArtistPhotoProvider(t)},
		&artistPhotoResolverFixture{photos: []*LibraryArtistPhoto{photoFixture()}},
	)
	_, err := photos.Read(context.Background(), uuid.New())
	if !errors.Is(err, ErrLibraryArtistNotFound) {
		t.Fatalf("error = %v, want artist not found", err)
	}
}

func TestLibraryArtistPhotosSingleFlightPerMBID(t *testing.T) {
	artistID, mbid := uuid.New(), uuid.NewString()
	repository := &artistPhotoRepositoryFixture{binding: artistPhotoBinding(mbid)}
	configuration := &artistPhotoSettingsFixture{config: settings.MusicBrainzConfig{Identity: "config-1"}}
	factory := &artistPhotoProviderFactoryFixture{provider: testArtistPhotoProvider(t)}
	resolver := &artistPhotoResolverFixture{photos: []*LibraryArtistPhoto{photoFixture()}, block: make(chan struct{})}
	photos := NewLibraryArtistPhotos(repository, configuration, factory, resolver)

	var wait sync.WaitGroup
	results := make(chan LibraryArtistPhotoResponse, 2)
	errors := make(chan error, 2)
	for range 2 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			result, err := photos.Resolve(context.Background(), artistID)
			results <- result
			errors <- err
		}()
	}
	for resolver.callCount() == 0 {
		time.Sleep(time.Millisecond)
	}
	close(resolver.block)
	wait.Wait()
	close(results)
	close(errors)
	for err := range errors {
		if err != nil {
			t.Fatalf("read: %v", err)
		}
	}
	photosSeen := make([]LibraryArtistPhotoResponse, 0, 2)
	for result := range results {
		if result.Photo == nil {
			t.Fatal("response photo is missing")
		}
		photosSeen = append(photosSeen, result)
	}
	photosSeen[0].Photo.Author = "mutated"
	if photosSeen[1].Photo.Author != "Photographer" {
		t.Fatalf("single-flight callers share a mutable photo: %#v", photosSeen[1].Photo)
	}
	if resolver.callCount() != 1 {
		t.Fatalf("resolver calls = %d, want 1", resolver.callCount())
	}
}

func TestLibraryArtistPhotosBoundsSlotWait(t *testing.T) {
	artistID, mbid := uuid.New(), uuid.NewString()
	repository := &artistPhotoRepositoryFixture{binding: artistPhotoBinding(mbid)}
	configuration := &artistPhotoSettingsFixture{config: settings.MusicBrainzConfig{Identity: "config-1"}}
	factory := &artistPhotoProviderFactoryFixture{provider: testArtistPhotoProvider(t)}
	resolver := &artistPhotoResolverFixture{photos: []*LibraryArtistPhoto{photoFixture()}}
	photos := NewLibraryArtistPhotos(repository, configuration, factory, resolver)
	photos.slots = make(chan struct{}, 1)
	photos.slots <- struct{}{}
	photos.timeout = 25 * time.Millisecond
	defer func() { <-photos.slots }()

	started := time.Now()
	_, err := photos.Resolve(context.Background(), artistID)
	if !errors.Is(err, ErrLibraryArtistPhotoUnavailable) {
		t.Fatalf("error = %v, want unavailable", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("slot wait took %s, want the bounded timeout", elapsed)
	}
	if resolver.callCount() != 0 {
		t.Fatalf("resolver calls = %d, want none while the slot was occupied", resolver.callCount())
	}
}

func TestLibraryArtistPhotosCachesTransientFailure(t *testing.T) {
	artistID, mbid := uuid.New(), uuid.NewString()
	repository := &artistPhotoRepositoryFixture{binding: artistPhotoBinding(mbid)}
	configuration := &artistPhotoSettingsFixture{config: settings.MusicBrainzConfig{Identity: "config-1"}}
	factory := &artistPhotoProviderFactoryFixture{provider: testArtistPhotoProvider(t)}
	resolver := &artistPhotoResolverFixture{
		photos: []*LibraryArtistPhoto{photoFixture(), photoFixture()},
		errs:   []error{errors.New("provider outage"), nil},
	}
	photos := NewLibraryArtistPhotos(repository, configuration, factory, resolver)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	photos.now = func() time.Time { return now }

	_, err := photos.Resolve(context.Background(), artistID)
	if !errors.Is(err, ErrLibraryArtistPhotoUnavailable) {
		t.Fatalf("first error = %v, want unavailable", err)
	}
	now = now.Add(libraryArtistPhotoFailurePause / 2)
	if _, err := photos.Resolve(context.Background(), artistID); !errors.Is(err, ErrLibraryArtistPhotoUnavailable) {
		t.Fatalf("cooldown error = %v, want unavailable", err)
	}
	if resolver.callCount() != 1 {
		t.Fatalf("resolver calls during cooldown = %d, want 1", resolver.callCount())
	}
	now = now.Add(libraryArtistPhotoFailurePause)
	result, err := photos.Resolve(context.Background(), artistID)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if result.Photo == nil {
		t.Fatal("retry photo is missing")
	}
	if resolver.callCount() != 2 {
		t.Fatalf("resolver calls after cooldown = %d, want 2", resolver.callCount())
	}
}

func TestLibraryArtistPhotosEvaluatesConfigurationIdentity(t *testing.T) {
	artistID, mbid := uuid.New(), uuid.NewString()
	repository := &artistPhotoRepositoryFixture{binding: artistPhotoBinding(mbid)}
	configuration := &artistPhotoSettingsFixture{config: settings.MusicBrainzConfig{Identity: "config-1"}}
	factory := &artistPhotoProviderFactoryFixture{provider: testArtistPhotoProvider(t)}
	resolver := &artistPhotoResolverFixture{photos: []*LibraryArtistPhoto{photoFixture(), photoFixture()}}
	photos := NewLibraryArtistPhotos(repository, configuration, factory, resolver)

	if _, err := photos.Resolve(context.Background(), artistID); err != nil {
		t.Fatalf("first read: %v", err)
	}
	configuration.config.Identity = "config-2"
	if _, err := photos.Resolve(context.Background(), artistID); err != nil {
		t.Fatalf("second read: %v", err)
	}
	if resolver.callCount() != 2 {
		t.Fatalf("resolver calls = %d, want 2 after configuration change", resolver.callCount())
	}
}

func TestLibraryArtistPhotosBoundsConcurrency(t *testing.T) {
	const artistCount = 4
	repository := &artistPhotoRepositoryFixture{byID: make(map[uuid.UUID]persistence.LibraryArtistPhotoBinding)}
	artistIDs := make([]uuid.UUID, 0, artistCount)
	for range artistCount {
		artistID := uuid.New()
		artistIDs = append(artistIDs, artistID)
		repository.byID[artistID] = artistPhotoBinding(uuid.NewString())
	}
	resolver := &artistPhotoResolverFixture{photos: []*LibraryArtistPhoto{photoFixture()}, delay: 20 * time.Millisecond}
	photos := NewLibraryArtistPhotos(
		repository,
		&artistPhotoSettingsFixture{config: settings.MusicBrainzConfig{Identity: "config-1"}},
		&artistPhotoProviderFactoryFixture{provider: testArtistPhotoProvider(t)},
		resolver,
	)
	photos.slots = make(chan struct{}, 1)

	var wait sync.WaitGroup
	for _, artistID := range artistIDs {
		wait.Add(1)
		go func(id uuid.UUID) {
			defer wait.Done()
			_, _ = photos.Resolve(context.Background(), id)
		}(artistID)
	}
	wait.Wait()
	resolver.mu.Lock()
	defer resolver.mu.Unlock()
	if resolver.maxActive > 1 {
		t.Fatalf("max concurrent resolver calls = %d, want at most 1", resolver.maxActive)
	}
}

func TestLibraryArtistPhotosCacheIsBounded(t *testing.T) {
	const artistCount = 2
	repository := &artistPhotoRepositoryFixture{byID: make(map[uuid.UUID]persistence.LibraryArtistPhotoBinding)}
	artistIDs := make([]uuid.UUID, 0, artistCount)
	for range artistCount {
		artistID := uuid.New()
		artistIDs = append(artistIDs, artistID)
		repository.byID[artistID] = artistPhotoBinding(uuid.NewString())
	}
	resolver := &artistPhotoResolverFixture{photos: []*LibraryArtistPhoto{photoFixture()}}
	photos := NewLibraryArtistPhotos(
		repository,
		&artistPhotoSettingsFixture{config: settings.MusicBrainzConfig{Identity: "config-1"}},
		&artistPhotoProviderFactoryFixture{provider: testArtistPhotoProvider(t)},
		resolver,
	)
	photos.cache = newLibraryArtistPhotoCache(1)

	for _, artistID := range artistIDs {
		if _, err := photos.Resolve(context.Background(), artistID); err != nil {
			t.Fatalf("read %s: %v", artistID, err)
		}
	}
	if _, err := photos.Resolve(context.Background(), artistIDs[0]); err != nil {
		t.Fatalf("re-read first artist: %v", err)
	}
	if resolver.callCount() != 3 {
		t.Fatalf("resolver calls = %d, want 3 after eviction", resolver.callCount())
	}
}

func artistPhotoPNG(t *testing.T, width, height int) []byte {
	t.Helper()
	imageValue := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			imageValue.Set(x, y, color.RGBA{R: 40, G: 80, B: 120, A: 255})
		}
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, imageValue); err != nil {
		t.Fatalf("encode artist photo: %v", err)
	}
	return encoded.Bytes()
}

func artistPhotoRecord(mbid string, data []byte, width, height int) persistence.LibraryArtistPhotoRecord {
	digest := sha256.Sum256(data)
	licenseURL := "https://creativecommons.org/licenses/by-sa/4.0/"
	return persistence.LibraryArtistPhotoRecord{
		ConfigIdentity: "config-1", ArtistMBID: uuid.MustParse(mbid),
		ImageURL:  "https://upload.wikimedia.org/wikipedia/commons/thumb/a/ab/Photo.png/330px-Photo.png",
		SourceURL: "https://commons.wikimedia.org/wiki/File:Photo.png", Author: "Photographer",
		License: "CC BY-SA 4.0", LicenseURL: &licenseURL,
		Data: data, MIME: "image/png", SHA256: digest[:], SizeBytes: int64(len(data)),
		Width: width, Height: height, FetchedAt: time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC),
	}
}

func TestLibraryArtistPhotosServesDurablePhotoWithoutResolving(t *testing.T) {
	artistID, mbid := uuid.New(), uuid.NewString()
	data := artistPhotoPNG(t, 16, 12)
	repository := &artistPhotoDurableRepositoryFixture{
		artistPhotoRepositoryFixture: artistPhotoRepositoryFixture{binding: artistPhotoBinding(mbid)},
		store: artistPhotoStoreFixture{records: map[string]persistence.LibraryArtistPhotoRecord{
			artistPhotoStoreKey("config-1", mbid): artistPhotoRecord(mbid, data, 16, 12),
		}},
	}
	resolver := &artistPhotoDurableResolverFixture{
		artistPhotoResolverFixture: artistPhotoResolverFixture{photos: []*LibraryArtistPhoto{photoFixture()}},
	}
	photos := NewLibraryArtistPhotos(
		repository,
		&artistPhotoSettingsFixture{config: settings.MusicBrainzConfig{Identity: "config-1"}},
		&artistPhotoProviderFactoryFixture{provider: testArtistPhotoProvider(t)},
		resolver,
	)

	result, err := photos.Read(context.Background(), artistID)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if result.Photo == nil || result.Photo.Author != "Photographer" ||
		result.Photo.SourceURL != "https://commons.wikimedia.org/wiki/File:Photo.png" {
		t.Fatalf("photo = %#v", result.Photo)
	}
	if resolver.callCount() != 0 || resolver.download.callCount() != 0 {
		t.Fatalf("resolver calls = %d, download calls = %d, want none", resolver.callCount(), resolver.download.callCount())
	}
	imageResult, err := photos.Image(context.Background(), artistID)
	if err != nil {
		t.Fatalf("image: %v", err)
	}
	if imageResult.MIME != "image/png" || !bytes.Equal(imageResult.Data, data) {
		t.Fatalf("image = %q %d bytes", imageResult.MIME, len(imageResult.Data))
	}
}

func TestLibraryArtistPhotosReadUsesLocalStorageOnly(t *testing.T) {
	artistID, mbid := uuid.New(), uuid.NewString()
	repository := &artistPhotoDurableRepositoryFixture{
		artistPhotoRepositoryFixture: artistPhotoRepositoryFixture{binding: artistPhotoBinding(mbid)},
	}
	factory := &artistPhotoProviderFactoryFixture{provider: testArtistPhotoProvider(t)}
	resolver := &artistPhotoDurableResolverFixture{
		artistPhotoResolverFixture: artistPhotoResolverFixture{errs: []error{errors.New("provider must not be called")}},
		download:                   artistPhotoDownloaderFixture{err: errors.New("provider must not be called")},
	}
	photos := NewLibraryArtistPhotos(
		repository,
		&artistPhotoSettingsFixture{config: settings.MusicBrainzConfig{Identity: "config-1"}},
		factory,
		resolver,
	)

	result, err := photos.Read(context.Background(), artistID)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if result.Photo != nil {
		t.Fatalf("photo = %#v, want none from an empty local cache", result.Photo)
	}
	if resolver.callCount() != 0 || resolver.download.callCount() != 0 || factory.calls.Load() != 0 {
		t.Fatalf("read contacted a provider: resolver=%d download=%d factory=%d",
			resolver.callCount(), resolver.download.callCount(), factory.calls.Load())
	}
}

func TestLibraryArtistPhotosPersistsResolvedPhotoByConfigIdentity(t *testing.T) {
	artistID, mbid := uuid.New(), uuid.NewString()
	data := artistPhotoPNG(t, 16, 12)
	repository := &artistPhotoDurableRepositoryFixture{
		artistPhotoRepositoryFixture: artistPhotoRepositoryFixture{binding: artistPhotoBinding(mbid)},
	}
	resolver := &artistPhotoDurableResolverFixture{
		artistPhotoResolverFixture: artistPhotoResolverFixture{photos: []*LibraryArtistPhoto{photoFixture()}},
		download:                   artistPhotoDownloaderFixture{data: data, mime: "image/png"},
	}
	photos := NewLibraryArtistPhotos(
		repository,
		&artistPhotoSettingsFixture{config: settings.MusicBrainzConfig{Identity: "config-1"}},
		&artistPhotoProviderFactoryFixture{provider: testArtistPhotoProvider(t)},
		resolver,
	)

	first, err := photos.Resolve(context.Background(), artistID)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if first.Photo == nil || first.Photo.ImageURL != "https://upload.wikimedia.org/photo.jpg" {
		t.Fatalf("photo = %#v", first.Photo)
	}
	if resolver.callCount() != 1 || resolver.download.callCount() != 1 {
		t.Fatalf("resolver calls = %d, download calls = %d, want one each", resolver.callCount(), resolver.download.callCount())
	}
	record, ok := repository.store.record("config-1", mbid)
	if !ok {
		t.Fatal("resolved photo was not persisted")
	}
	if record.ImageURL != first.Photo.ImageURL || record.SourceURL != first.Photo.SourceURL ||
		record.Author != first.Photo.Author || record.License != first.Photo.License ||
		!bytes.Equal(record.Data, data) ||
		record.Width != 16 || record.Height != 12 || record.MIME != "image/png" {
		t.Fatalf("stored record = %#v", record)
	}

	second, err := photos.Read(context.Background(), artistID)
	if err != nil {
		t.Fatalf("second read: %v", err)
	}
	if second.Photo == nil || second.Photo.Author != "Photographer" {
		t.Fatalf("second photo = %#v", second.Photo)
	}
	if resolver.callCount() != 1 || resolver.download.callCount() != 1 {
		t.Fatalf("durable read repeated provider work: resolver = %d, download = %d", resolver.callCount(), resolver.download.callCount())
	}
}

func TestLibraryArtistPhotosDoesNotReusePhotoAcrossConfigIdentities(t *testing.T) {
	artistID, mbid := uuid.New(), uuid.NewString()
	data := artistPhotoPNG(t, 8, 8)
	repository := &artistPhotoDurableRepositoryFixture{
		artistPhotoRepositoryFixture: artistPhotoRepositoryFixture{binding: artistPhotoBinding(mbid)},
		store: artistPhotoStoreFixture{records: map[string]persistence.LibraryArtistPhotoRecord{
			artistPhotoStoreKey("config-1", mbid): artistPhotoRecord(mbid, data, 8, 8),
		}},
	}
	resolver := &artistPhotoDurableResolverFixture{
		artistPhotoResolverFixture: artistPhotoResolverFixture{photos: []*LibraryArtistPhoto{nil}},
	}
	photos := NewLibraryArtistPhotos(
		repository,
		&artistPhotoSettingsFixture{config: settings.MusicBrainzConfig{Identity: "config-2"}},
		&artistPhotoProviderFactoryFixture{provider: testArtistPhotoProvider(t)},
		resolver,
	)

	result, err := photos.Resolve(context.Background(), artistID)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if result.Photo != nil {
		t.Fatalf("photo = %#v, want no photo for another configuration", result.Photo)
	}
	if resolver.callCount() != 1 {
		t.Fatalf("resolver calls = %d, want 1", resolver.callCount())
	}
	if _, err := photos.Image(context.Background(), artistID); !errors.Is(err, ErrLibraryArtistPhotoNotFound) {
		t.Fatalf("image error = %v, want not found", err)
	}
}

func TestLibraryArtistPhotosFailsClosedWhenDownloadFails(t *testing.T) {
	artistID, mbid := uuid.New(), uuid.NewString()
	repository := &artistPhotoDurableRepositoryFixture{
		artistPhotoRepositoryFixture: artistPhotoRepositoryFixture{binding: artistPhotoBinding(mbid)},
	}
	resolver := &artistPhotoDurableResolverFixture{
		artistPhotoResolverFixture: artistPhotoResolverFixture{photos: []*LibraryArtistPhoto{photoFixture()}},
		download:                   artistPhotoDownloaderFixture{err: errors.New("download failed")},
	}
	photos := NewLibraryArtistPhotos(
		repository,
		&artistPhotoSettingsFixture{config: settings.MusicBrainzConfig{Identity: "config-1"}},
		&artistPhotoProviderFactoryFixture{provider: testArtistPhotoProvider(t)},
		resolver,
	)

	result, err := photos.Resolve(context.Background(), artistID)
	if !errors.Is(err, ErrLibraryArtistPhotoUnavailable) {
		t.Fatalf("error = %v, want unavailable", err)
	}
	if result.Photo != nil {
		t.Fatalf("photo = %#v, want no fallback to the external URL", result.Photo)
	}
	if repository.store.saves != 0 {
		t.Fatalf("saves = %d, want none", repository.store.saves)
	}
}

func TestLibraryArtistPhotosRejectsOversizedOrMismatchedDownload(t *testing.T) {
	tests := []struct {
		name string
		data []byte
		mime string
	}{
		{name: "oversized", data: make([]byte, persistence.MaxLibraryArtistPhotoBytes+1), mime: "image/png"},
		{name: "mime mismatch", data: artistPhotoPNG(t, 4, 4), mime: "image/jpeg"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			artistID, mbid := uuid.New(), uuid.NewString()
			repository := &artistPhotoDurableRepositoryFixture{
				artistPhotoRepositoryFixture: artistPhotoRepositoryFixture{binding: artistPhotoBinding(mbid)},
			}
			resolver := &artistPhotoDurableResolverFixture{
				artistPhotoResolverFixture: artistPhotoResolverFixture{photos: []*LibraryArtistPhoto{photoFixture()}},
				download:                   artistPhotoDownloaderFixture{data: test.data, mime: test.mime},
			}
			photos := NewLibraryArtistPhotos(
				repository,
				&artistPhotoSettingsFixture{config: settings.MusicBrainzConfig{Identity: "config-1"}},
				&artistPhotoProviderFactoryFixture{provider: testArtistPhotoProvider(t)},
				resolver,
			)
			if _, err := photos.Resolve(context.Background(), artistID); !errors.Is(err, ErrLibraryArtistPhotoUnavailable) {
				t.Fatalf("error = %v, want unavailable", err)
			}
			if repository.store.saves != 0 {
				t.Fatalf("saves = %d, want none", repository.store.saves)
			}
		})
	}
}

func TestLibraryArtistPhotosPersistsOriginalBytesAndServesLocalThumbnail(t *testing.T) {
	artistID, mbid := uuid.New(), uuid.NewString()
	// Like Noize MC, the actual portrait is taller than the old 400 px
	// display limit, but the browser still only needs a small tile.
	original := artistPhotoPNG(t, 800, 1000)
	photo := photoFixture()
	photo.ImageURL = "https://thumb.wikimedia.org/wikipedia/commons/thumb/a/ab/Artist_photo.png/330px-Artist_photo.png"
	photo.OriginalURL = "https://upload.wikimedia.org/wikipedia/commons/a/ab/Artist_photo.png"
	repository := &artistPhotoDurableRepositoryFixture{
		artistPhotoRepositoryFixture: artistPhotoRepositoryFixture{binding: artistPhotoBinding(mbid)},
	}
	resolver := &artistPhotoOriginalResolverFixture{
		artistPhotoResolverFixture: artistPhotoResolverFixture{photos: []*LibraryArtistPhoto{photo}},
		original:                   artistPhotoOriginalDownloaderFixture{data: original, mime: "image/png"},
		download:                   artistPhotoDownloaderFixture{err: errors.New("provider thumbnail must not be requested")},
	}
	photos := NewLibraryArtistPhotos(
		repository,
		&artistPhotoSettingsFixture{config: settings.MusicBrainzConfig{Identity: "config-1"}},
		&artistPhotoProviderFactoryFixture{provider: testArtistPhotoProvider(t)},
		resolver,
	)

	result, err := photos.Resolve(context.Background(), artistID)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if result.Photo == nil || result.Photo.SourceURL != "https://commons.wikimedia.org/wiki/File:Photo.jpg" {
		t.Fatalf("photo = %#v", result.Photo)
	}
	if resolver.original.callCount() != 1 || resolver.download.callCount() != 0 {
		t.Fatalf("original downloads = %d, thumbnail downloads = %d, want 1 original and no provider thumbnail",
			resolver.original.callCount(), resolver.download.callCount())
	}
	if resolver.original.urls[0] != photo.OriginalURL {
		t.Fatalf("original URL = %q, want %q", resolver.original.urls[0], photo.OriginalURL)
	}

	record, ok := repository.store.record("config-1", mbid)
	if !ok {
		t.Fatal("original photo was not persisted")
	}
	if !bytes.Equal(record.OriginalData, original) {
		t.Fatal("stored original bytes differ from the downloaded original")
	}
	if record.OriginalMIME != "image/png" {
		t.Fatalf("stored original MIME = %q, want image/png", record.OriginalMIME)
	}
	if record.ImageURL != photo.OriginalURL {
		t.Fatalf("stored image URL = %q, want the original URL %q", record.ImageURL, photo.OriginalURL)
	}
	format, width, height, err := artwork.Inspect(record.Data)
	if err != nil {
		t.Fatalf("inspect stored thumbnail: %v", err)
	}
	if format != "png" || width != 264 || height != 330 {
		t.Fatalf("stored thumbnail = %s %dx%d, want png 264x330", format, width, height)
	}
	if record.Width != width || record.Height != height {
		t.Fatalf("stored dimensions = %dx%d, want actual derivative %dx%d", record.Width, record.Height, width, height)
	}
	if record.MIME != "image/png" {
		t.Fatalf("stored thumbnail MIME = %q, want image/png", record.MIME)
	}
	if bytes.Equal(record.Data, original) {
		t.Fatal("stored thumbnail is the unbounded original")
	}

	imageResult, err := photos.Image(context.Background(), artistID)
	if err != nil {
		t.Fatalf("image: %v", err)
	}
	if imageResult.MIME != "image/png" || !bytes.Equal(imageResult.Data, record.Data) {
		t.Fatalf("image = %q %d bytes, want the stored derivative", imageResult.MIME, len(imageResult.Data))
	}

	t.Run("offline after persist", func(t *testing.T) {
		offlineResolver := &artistPhotoOriginalResolverFixture{
			artistPhotoResolverFixture: artistPhotoResolverFixture{errs: []error{errors.New("provider offline")}},
			original:                   artistPhotoOriginalDownloaderFixture{err: errors.New("provider offline")},
			download:                   artistPhotoDownloaderFixture{err: errors.New("provider offline")},
		}
		offline := NewLibraryArtistPhotos(
			repository,
			&artistPhotoSettingsFixture{config: settings.MusicBrainzConfig{Identity: "config-1"}},
			&artistPhotoProviderFactoryFixture{provider: testArtistPhotoProvider(t)},
			offlineResolver,
		)
		offlineResult, err := offline.Read(context.Background(), artistID)
		if err != nil {
			t.Fatalf("offline read: %v", err)
		}
		if offlineResult.Photo == nil || offlineResult.Photo.Author != "Photographer" {
			t.Fatalf("offline photo = %#v", offlineResult.Photo)
		}
		offlineImage, err := offline.Image(context.Background(), artistID)
		if err != nil {
			t.Fatalf("offline image: %v", err)
		}
		if !bytes.Equal(offlineImage.Data, record.Data) {
			t.Fatal("offline image differs from the persisted derivative")
		}
		if offlineResolver.callCount() != 0 || offlineResolver.original.callCount() != 0 || offlineResolver.download.callCount() != 0 {
			t.Fatalf("offline provider calls = resolver:%d original:%d thumbnail:%d, want none",
				offlineResolver.callCount(), offlineResolver.original.callCount(), offlineResolver.download.callCount())
		}
	})
}

func TestLibraryArtistPhotosServesLegacyCachedThumbnailWithoutOriginal(t *testing.T) {
	artistID, mbid := uuid.New(), uuid.NewString()
	data := artistPhotoPNG(t, 330, 240)
	record := artistPhotoRecord(mbid, data, 330, 240)
	if len(record.OriginalData) != 0 || record.OriginalMIME != "" {
		t.Fatalf("legacy fixture unexpectedly has original fields: %#v", record)
	}
	repository := &artistPhotoDurableRepositoryFixture{
		artistPhotoRepositoryFixture: artistPhotoRepositoryFixture{binding: artistPhotoBinding(mbid)},
		store: artistPhotoStoreFixture{records: map[string]persistence.LibraryArtistPhotoRecord{
			artistPhotoStoreKey("config-1", mbid): record,
		}},
	}
	resolver := &artistPhotoOriginalResolverFixture{
		artistPhotoResolverFixture: artistPhotoResolverFixture{errs: []error{errors.New("provider must not be called")}},
		original:                   artistPhotoOriginalDownloaderFixture{err: errors.New("provider must not be called")},
		download:                   artistPhotoDownloaderFixture{err: errors.New("provider must not be called")},
	}
	photos := NewLibraryArtistPhotos(
		repository,
		&artistPhotoSettingsFixture{config: settings.MusicBrainzConfig{Identity: "config-1"}},
		&artistPhotoProviderFactoryFixture{provider: testArtistPhotoProvider(t)},
		resolver,
	)

	result, err := photos.Read(context.Background(), artistID)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if result.Photo == nil || result.Photo.SourceURL != "https://commons.wikimedia.org/wiki/File:Photo.png" {
		t.Fatalf("photo = %#v", result.Photo)
	}
	imageResult, err := photos.Image(context.Background(), artistID)
	if err != nil {
		t.Fatalf("image: %v", err)
	}
	if imageResult.MIME != "image/png" || !bytes.Equal(imageResult.Data, data) {
		t.Fatalf("legacy image = %q %d bytes, want the original cached bytes", imageResult.MIME, len(imageResult.Data))
	}
	if resolver.callCount() != 0 || resolver.original.callCount() != 0 || resolver.download.callCount() != 0 {
		t.Fatalf("provider calls = resolver:%d original:%d thumbnail:%d, want none",
			resolver.callCount(), resolver.original.callCount(), resolver.download.callCount())
	}
}

func TestLibraryArtistPhotosFallsBackToProviderThumbnailWhenOriginalTooLarge(t *testing.T) {
	tests := []struct {
		name        string
		original    []byte
		originalErr error
	}{
		{name: "resolver sentinel", originalErr: ErrArtistPhotoOriginalTooLarge},
		{name: "actual dimension limit", original: artistPhotoPNG(t, artwork.MaxOriginalDimension+1, 1)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			artistID, mbid := uuid.New(), uuid.NewString()
			thumbnail := artistPhotoPNG(t, 220, 165)
			photo := photoFixture()
			photo.ImageURL = "https://thumb.wikimedia.org/wikipedia/commons/thumb/a/ab/Artist_photo.png/330px-Artist_photo.png"
			photo.OriginalURL = "https://upload.wikimedia.org/wikipedia/commons/a/ab/Artist_photo.png"
			repository := &artistPhotoDurableRepositoryFixture{
				artistPhotoRepositoryFixture: artistPhotoRepositoryFixture{binding: artistPhotoBinding(mbid)},
			}
			resolver := &artistPhotoOriginalResolverFixture{
				artistPhotoResolverFixture: artistPhotoResolverFixture{photos: []*LibraryArtistPhoto{photo}},
				original:                   artistPhotoOriginalDownloaderFixture{data: test.original, mime: "image/png", err: test.originalErr},
				download:                   artistPhotoDownloaderFixture{data: thumbnail, mime: "image/png"},
			}
			photos := NewLibraryArtistPhotos(
				repository,
				&artistPhotoSettingsFixture{config: settings.MusicBrainzConfig{Identity: "config-1"}},
				&artistPhotoProviderFactoryFixture{provider: testArtistPhotoProvider(t)},
				resolver,
			)

			result, err := photos.Resolve(context.Background(), artistID)
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if result.Photo == nil || result.Photo.ImageURL != photo.ImageURL {
				t.Fatalf("photo = %#v, want the provider thumbnail", result.Photo)
			}
			record, ok := repository.store.record("config-1", mbid)
			if !ok {
				t.Fatal("fallback thumbnail was not persisted")
			}
			if len(record.OriginalData) != 0 || record.OriginalMIME != "" {
				t.Fatalf("fallback stored an original: %#v", record)
			}
			if record.ImageURL != photo.ImageURL || record.MIME != "image/png" || !bytes.Equal(record.Data, thumbnail) {
				t.Fatalf("fallback record = %#v", record)
			}
			if resolver.original.callCount() != 1 || resolver.download.callCount() != 1 {
				t.Fatalf("original downloads = %d, provider thumbnails = %d, want 1 each",
					resolver.original.callCount(), resolver.download.callCount())
			}
		})
	}
}

func TestLibraryArtistPhotosRejectsInvalidOriginalWithoutThumbnailFallback(t *testing.T) {
	tests := []struct {
		name string
		data []byte
		mime string
		err  error
	}{
		{name: "provider error", err: errors.New("provider failure")},
		{name: "empty", mime: "image/png"},
		{name: "not an image", data: []byte("not an image"), mime: "image/png"},
		{name: "mime mismatch", data: artistPhotoPNG(t, 8, 8), mime: "image/jpeg"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			artistID, mbid := uuid.New(), uuid.NewString()
			photo := photoFixture()
			photo.ImageURL = "https://thumb.wikimedia.org/wikipedia/commons/thumb/a/ab/Artist_photo.png/330px-Artist_photo.png"
			photo.OriginalURL = "https://upload.wikimedia.org/wikipedia/commons/a/ab/Artist_photo.png"
			repository := &artistPhotoDurableRepositoryFixture{
				artistPhotoRepositoryFixture: artistPhotoRepositoryFixture{binding: artistPhotoBinding(mbid)},
			}
			resolver := &artistPhotoOriginalResolverFixture{
				artistPhotoResolverFixture: artistPhotoResolverFixture{photos: []*LibraryArtistPhoto{photo}},
				original:                   artistPhotoOriginalDownloaderFixture{data: test.data, mime: test.mime, err: test.err},
				download:                   artistPhotoDownloaderFixture{data: artistPhotoPNG(t, 4, 4), mime: "image/png"},
			}
			photos := NewLibraryArtistPhotos(
				repository,
				&artistPhotoSettingsFixture{config: settings.MusicBrainzConfig{Identity: "config-1"}},
				&artistPhotoProviderFactoryFixture{provider: testArtistPhotoProvider(t)},
				resolver,
			)

			if _, err := photos.Resolve(context.Background(), artistID); !errors.Is(err, ErrLibraryArtistPhotoUnavailable) {
				t.Fatalf("error = %v, want unavailable", err)
			}
			if repository.store.saves != 0 {
				t.Fatalf("saves = %d, want none", repository.store.saves)
			}
			if resolver.download.callCount() != 0 {
				t.Fatalf("provider thumbnail downloads = %d, want none", resolver.download.callCount())
			}
			if resolver.original.callCount() != 1 {
				t.Fatalf("original downloads = %d, want 1", resolver.original.callCount())
			}
		})
	}
}

func TestLibraryArtistPhotosPersistsAppleMusicDownloadedPortrait(t *testing.T) {
	artistID, mbid := uuid.New(), uuid.NewString()
	data := artistPhotoPNG(t, 800, 1000)
	sourceURL := "https://music.apple.com/us/artist/mira/123"
	photo := &LibraryArtistPhoto{
		ImageURL: sourceURL, SourceURL: sourceURL, Provider: "apple_music",
		ProviderImage: &ArtistPhotoProviderImage{Data: data, MIME: "image/png"},
	}
	repository := &artistPhotoDurableRepositoryFixture{
		artistPhotoRepositoryFixture: artistPhotoRepositoryFixture{binding: artistPhotoBinding(mbid)},
	}
	resolver := &artistPhotoDurableResolverFixture{
		artistPhotoResolverFixture: artistPhotoResolverFixture{photos: []*LibraryArtistPhoto{photo}},
		download:                   artistPhotoDownloaderFixture{err: errors.New("provider thumbnail must not be requested")},
	}
	photos := NewLibraryArtistPhotos(
		repository,
		&artistPhotoSettingsFixture{config: settings.MusicBrainzConfig{Identity: "config-1"}},
		&artistPhotoProviderFactoryFixture{provider: testArtistPhotoProvider(t)},
		resolver,
	)

	result, err := photos.Resolve(context.Background(), artistID)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if result.Photo == nil || result.Photo.Provider != "apple_music" ||
		result.Photo.SourceURL != sourceURL || result.Photo.License != "" ||
		result.Photo.ProviderImage != nil {
		t.Fatalf("photo = %#v", result.Photo)
	}
	if resolver.download.callCount() != 0 {
		t.Fatalf("provider thumbnail downloads = %d, want none", resolver.download.callCount())
	}
	record, ok := repository.store.record("config-1", mbid)
	if !ok {
		t.Fatal("Apple Music portrait was not persisted")
	}
	if record.Provider != "apple_music" || record.ImageURL != sourceURL || record.SourceURL != sourceURL ||
		record.License != "" || record.LicenseURL != nil {
		t.Fatalf("stored attribution = %#v", record)
	}
	if !bytes.Equal(record.OriginalData, data) || record.OriginalMIME != "image/png" {
		t.Fatalf("stored original = %d bytes, %q", len(record.OriginalData), record.OriginalMIME)
	}
	if record.Width != 264 || record.Height != 330 || record.MIME != "image/png" ||
		bytes.Equal(record.Data, data) {
		t.Fatalf("stored thumbnail = %dx%d %q, want a bounded derivative", record.Width, record.Height, record.MIME)
	}

	read, err := photos.Read(context.Background(), artistID)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if read.Photo == nil || read.Photo.Provider != "apple_music" ||
		read.Photo.SourceURL != sourceURL || read.Photo.License != "" {
		t.Fatalf("stored photo = %#v", read.Photo)
	}
}

func TestLibraryArtistPhotosImageRequiresArtistAndStoredData(t *testing.T) {
	tests := []struct {
		name     string
		binding  persistence.LibraryArtistPhotoBinding
		identity string
		want     error
	}{
		{name: "missing artist", binding: persistence.LibraryArtistPhotoBinding{}, identity: "config-1", want: ErrLibraryArtistNotFound},
		{name: "unlinked artist", binding: artistPhotoBinding(), identity: "config-1", want: ErrLibraryArtistPhotoNotFound},
		{name: "no saved photo", binding: artistPhotoBinding(uuid.NewString()), identity: "config-1", want: ErrLibraryArtistPhotoNotFound},
		{name: "no config identity", binding: artistPhotoBinding(uuid.NewString()), identity: "", want: ErrLibraryArtistPhotoUnavailable},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			repository := &artistPhotoDurableRepositoryFixture{
				artistPhotoRepositoryFixture: artistPhotoRepositoryFixture{binding: test.binding},
			}
			photos := NewLibraryArtistPhotos(
				repository,
				&artistPhotoSettingsFixture{config: settings.MusicBrainzConfig{Identity: test.identity}},
				&artistPhotoProviderFactoryFixture{provider: testArtistPhotoProvider(t)},
				&artistPhotoResolverFixture{photos: []*LibraryArtistPhoto{photoFixture()}},
			)
			if _, err := photos.Image(context.Background(), uuid.New()); !errors.Is(err, test.want) {
				t.Fatalf("error = %v, want %v", err, test.want)
			}
		})
	}
}

func (*artistPhotoSettingsFixture) GetMediaPolicy(context.Context) (domain.MediaPolicy, error) {
	return domain.MediaPolicy{ArtistImages: []string{"wikimedia"}}, nil
}
