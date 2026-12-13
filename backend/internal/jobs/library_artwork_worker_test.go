package jobs

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type libraryArtworkProjectionFixture struct {
	artist    *persistence.LibraryCatalogArtist
	artistErr error
}

func (fixture *libraryArtworkProjectionFixture) ReadLibraryArtist(context.Context, uuid.UUID) (*persistence.LibraryCatalogArtist, error) {
	return fixture.artist, fixture.artistErr
}

type libraryArtworkPhotoFixture struct {
	artistIDs []uuid.UUID
	err       error
}

func (fixture *libraryArtworkPhotoFixture) ResolveBoundArtistPhoto(_ context.Context, artistID uuid.UUID, _ string) (service.LibraryArtistPhotoResponse, error) {
	fixture.artistIDs = append(fixture.artistIDs, artistID)
	return service.LibraryArtistPhotoResponse{}, fixture.err
}

type libraryArtworkProviderFixture struct {
	front    []string
	gallery  []string
	defaults []string
	err      error
}

type editionArtworkDeliveryFixture struct {
	libraryArtworkProviderFixture
	deliveryFront, deliveryGallery []string
	galleryErr                     error
}

func (fixture *editionArtworkDeliveryFixture) EnsureEditionFront(_ context.Context, mbid string) (service.EditionArtworkFrontAttempts, error) {
	fixture.deliveryFront = append(fixture.deliveryFront, mbid)
	return service.EditionArtworkFrontAttempts{}, fixture.err
}

func (fixture *editionArtworkDeliveryFixture) EnsureEditionGallery(_ context.Context, mbid string, _ service.EditionArtworkFrontAttempts) error {
	fixture.deliveryGallery = append(fixture.deliveryGallery, mbid)
	return fixture.galleryErr
}

func (fixture *libraryArtworkProviderFixture) EnsureFront(_ context.Context, mbid string) error {
	fixture.front = append(fixture.front, mbid)
	return fixture.err
}

func (fixture *libraryArtworkProviderFixture) EnsureGallery(_ context.Context, mbid string) error {
	fixture.gallery = append(fixture.gallery, mbid)
	return fixture.err
}

func (fixture *libraryArtworkProviderFixture) SelectEditionDefaults(_ context.Context, mbid string) error {
	fixture.defaults = append(fixture.defaults, mbid)
	return nil
}

func visibleArtworkArtist(id uuid.UUID, mbid string) *persistence.LibraryCatalogArtist {
	return &persistence.LibraryCatalogArtist{
		ID: id,
		ProviderLinks: []persistence.LibraryCatalogProviderLink{{
			ProviderCode: "musicbrainz", ProviderKey: mbid,
		}},
	}
}

func TestLibraryArtistPhotoWorkerResolvesExactCurrentArtist(t *testing.T) {
	artistID := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	artistMBID := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	projection := &libraryArtworkProjectionFixture{artist: visibleArtworkArtist(artistID, artistMBID)}
	photos := &libraryArtworkPhotoFixture{}
	worker := NewLibraryArtistPhotoWorker(projection, photos)
	job := &river.Job[service.LibraryArtistPhotoArgs]{Args: service.LibraryArtistPhotoArgs{
		ArtistID: artistID, ArtistMBID: artistMBID,
	}}
	if err := worker.Work(context.Background(), job); err != nil {
		t.Fatalf("Work() error = %v", err)
	}
	if !reflect.DeepEqual(photos.artistIDs, []uuid.UUID{artistID}) {
		t.Fatalf("photo calls = %v, want %s", photos.artistIDs, artistID)
	}
}

func TestLibraryArtistPhotoWorkerSkipsRemovedOrRelinkedArtist(t *testing.T) {
	artistID := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	artistMBID := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	for name, projection := range map[string]*libraryArtworkProjectionFixture{
		"removed":  {artist: nil},
		"relinked": {artist: visibleArtworkArtist(artistID, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")},
		"hidden":   {artist: &persistence.LibraryCatalogArtist{ID: artistID}},
	} {
		t.Run(name, func(t *testing.T) {
			photos := &libraryArtworkPhotoFixture{}
			worker := NewLibraryArtistPhotoWorker(projection, photos)
			job := &river.Job[service.LibraryArtistPhotoArgs]{Args: service.LibraryArtistPhotoArgs{
				ArtistID: artistID, ArtistMBID: artistMBID,
			}}
			if err := worker.Work(context.Background(), job); err != nil {
				t.Fatalf("Work() error = %v", err)
			}
			if len(photos.artistIDs) != 0 {
				t.Fatalf("ineligible artist resolved a photo: %v", photos.artistIDs)
			}
		})
	}
}

func TestLibraryArtistPhotoWorkerPropagatesTransientFailure(t *testing.T) {
	artistID := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	artistMBID := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	projection := &libraryArtworkProjectionFixture{artist: visibleArtworkArtist(artistID, artistMBID)}
	photos := &libraryArtworkPhotoFixture{err: errors.Join(service.ErrLibraryArtistPhotoUnavailable, errors.New("temporary"))}
	worker := NewLibraryArtistPhotoWorker(projection, photos)
	job := &river.Job[service.LibraryArtistPhotoArgs]{Args: service.LibraryArtistPhotoArgs{
		ArtistID: artistID, ArtistMBID: artistMBID,
	}}
	if err := worker.Work(context.Background(), job); err == nil {
		t.Fatal("Work() hid a transient photo failure")
	}
}

func TestLibraryEditionArtworkWorkerUsesExactEdition(t *testing.T) {
	releaseMBID := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	artwork := &libraryArtworkProviderFixture{}
	worker := NewLibraryEditionArtworkWorker(artwork)
	job := &river.Job[service.LibraryEditionArtworkArgs]{Args: service.LibraryEditionArtworkArgs{
		ReleaseMBID: releaseMBID,
	}}
	if err := worker.Work(context.Background(), job); err != nil {
		t.Fatalf("Work() error = %v", err)
	}
	if !reflect.DeepEqual(artwork.front, []string{releaseMBID}) || !reflect.DeepEqual(artwork.gallery, []string{releaseMBID}) {
		t.Fatalf("provider work front=%v gallery=%v, want both exact edition", artwork.front, artwork.gallery)
	}
}

func TestLibraryEditionArtworkFrontRetryOnlyFillsCache(t *testing.T) {
	t.Parallel()
	mbid := uuid.NewString()
	artwork := &libraryArtworkProviderFixture{}
	worker := NewLibraryEditionArtworkWorker(artwork)
	job := &river.Job[service.LibraryEditionArtworkArgs]{Args: service.LibraryEditionArtworkArgs{
		ReleaseMBID: mbid, FrontOnly: true,
	}}
	if err := worker.Work(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(artwork.front, []string{mbid}) || len(artwork.gallery) != 0 || len(artwork.defaults) != 0 {
		t.Fatalf("front retry changed artwork selection or gallery: %+v", artwork)
	}
}

func TestLibraryEditionArtworkWorkerCancelsInvalidEditionBeforeProviderWork(t *testing.T) {
	for name, mbid := range map[string]string{
		"missing": "", "malformed": "not-an-mbid", "noncanonical": "BBBBBBBB-BBBB-4BBB-8BBB-BBBBBBBBBBBB",
	} {
		t.Run(name, func(t *testing.T) {
			artwork := &libraryArtworkProviderFixture{}
			worker := NewLibraryEditionArtworkWorker(artwork)
			job := &river.Job[service.LibraryEditionArtworkArgs]{Args: service.LibraryEditionArtworkArgs{ReleaseMBID: mbid}}
			var cancelled *river.JobCancelError
			if err := worker.Work(context.Background(), job); !errors.As(err, &cancelled) {
				t.Fatalf("Work() error = %v, want cancellation", err)
			}
			if len(artwork.front) != 0 || len(artwork.gallery) != 0 {
				t.Fatalf("invalid edition performed provider work: front=%v gallery=%v", artwork.front, artwork.gallery)
			}
		})
	}
}

func TestLibraryEditionArtworkWorkerStillCachesGalleryAfterFrontFailure(t *testing.T) {
	releaseMBID := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	artwork := &libraryArtworkProviderFixture{err: errors.New("temporary")}
	worker := NewLibraryEditionArtworkWorker(artwork)
	job := &river.Job[service.LibraryEditionArtworkArgs]{Args: service.LibraryEditionArtworkArgs{
		ReleaseMBID: releaseMBID,
	}}
	if err := worker.Work(context.Background(), job); err == nil {
		t.Fatal("Work() hid provider errors")
	}
	if !reflect.DeepEqual(artwork.front, []string{releaseMBID}) || !reflect.DeepEqual(artwork.gallery, []string{releaseMBID}) {
		t.Fatalf("provider work front=%v gallery=%v, want independent attempts", artwork.front, artwork.gallery)
	}
}

func TestLibraryEditionArtworkWorkerUsesDeliveryPhasesWithoutHidingFrontFailure(t *testing.T) {
	t.Parallel()
	frontErr, galleryErr := errors.New("front timed out"), errors.New("original deferred")
	artwork := &editionArtworkDeliveryFixture{
		libraryArtworkProviderFixture: libraryArtworkProviderFixture{err: frontErr},
		galleryErr:                    galleryErr,
	}
	mbid := uuid.NewString()
	worker := NewLibraryEditionArtworkWorker(artwork)
	job := &river.Job[service.LibraryEditionArtworkArgs]{Args: service.LibraryEditionArtworkArgs{ReleaseMBID: mbid}}
	if err := worker.Work(t.Context(), job); !errors.Is(err, frontErr) || !errors.Is(err, galleryErr) {
		t.Fatalf("Work() error = %v, want both phase errors", err)
	}
	if !reflect.DeepEqual(artwork.deliveryFront, []string{mbid}) ||
		!reflect.DeepEqual(artwork.deliveryGallery, []string{mbid}) ||
		len(artwork.front)+len(artwork.gallery)+len(artwork.defaults) != 0 {
		t.Fatalf("wrong provider phases: %+v", artwork)
	}
}

var _ river.JobArgs = service.LibraryArtistPhotoArgs{}
var _ river.JobArgs = service.LibraryEditionArtworkArgs{}
