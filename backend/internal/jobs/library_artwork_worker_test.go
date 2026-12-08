package jobs

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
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

func (fixture *libraryArtworkPhotoFixture) Resolve(_ context.Context, artistID uuid.UUID) (service.LibraryArtistPhotoResponse, error) {
	fixture.artistIDs = append(fixture.artistIDs, artistID)
	return service.LibraryArtistPhotoResponse{}, fixture.err
}

type libraryArtworkProviderFixture struct {
	front   []string
	gallery []string
	err     error
}

func (fixture *libraryArtworkProviderFixture) EnsureFront(_ context.Context, mbid string) error {
	fixture.front = append(fixture.front, mbid)
	return fixture.err
}

func (fixture *libraryArtworkProviderFixture) EnsureGallery(_ context.Context, mbid string) error {
	fixture.gallery = append(fixture.gallery, mbid)
	return fixture.err
}

type artworkAlbumCompleterFunc func(context.Context, int64, string) error

type artworkFailureFixture struct {
	calls int
}

func (*artworkFailureFixture) CompleteAutomaticAlbumArtwork(context.Context, persistence.AutomaticAlbumJobExecution, string, persistence.RiverInserter) error {
	return nil
}

func (fixture *artworkFailureFixture) FailAutomaticAlbumArtwork(context.Context, persistence.AutomaticAlbumJobExecution, string) error {
	fixture.calls++
	return nil
}

type artworkFailureProvider struct {
	front, gallery error
}

func (fixture artworkFailureProvider) EnsureFront(context.Context, string) error {
	return fixture.front
}
func (fixture artworkFailureProvider) EnsureGallery(context.Context, string) error {
	return fixture.gallery
}

func TestLibraryEditionArtworkWorkerSettlesOnlyExhaustedFrontFailure(t *testing.T) {
	failure := errors.New("failure")
	for _, tc := range []struct {
		name           string
		front, gallery error
		attempt, want  int
	}{
		{name: "front retry", front: failure, attempt: 1},
		{name: "front exhausted", front: failure, attempt: 2, want: 1},
		{name: "gallery exhausted", gallery: failure, attempt: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			worker := NewLibraryEditionArtworkWorker(artworkFailureProvider{front: tc.front, gallery: tc.gallery})
			settler := &artworkFailureFixture{}
			worker.SetPublicationArtworkCompleter(settler, nil)
			job := &river.Job[service.LibraryEditionArtworkArgs]{
				JobRow: &rivertype.JobRow{ID: 1, Attempt: tc.attempt, MaxAttempts: 2},
				Args:   service.LibraryEditionArtworkArgs{ReleaseMBID: uuid.NewString()},
			}
			if err := worker.Work(t.Context(), job); !errors.Is(err, failure) {
				t.Fatalf("error = %v, want failure", err)
			}
			if settler.calls != tc.want {
				t.Fatalf("failure settlements = %d, want %d", settler.calls, tc.want)
			}
		})
	}
}

func (fn artworkAlbumCompleterFunc) CompleteAutomaticAlbumArtwork(ctx context.Context, execution persistence.AutomaticAlbumJobExecution, mbid string, _ persistence.RiverInserter) error {
	return fn(ctx, execution.ID, mbid)
}

func TestLibraryEditionArtworkWorkerReleasesAlbumBeforeGallery(t *testing.T) {
	edition := uuid.NewString()
	artwork := &libraryArtworkProviderFixture{}
	worker := NewLibraryEditionArtworkWorker(artwork)
	handoffErr := errors.New("publication handoff failed")
	worker.SetPublicationArtworkCompleter(artworkAlbumCompleterFunc(func(_ context.Context, id int64, mbid string) error {
		if id != 3 || mbid != edition || len(artwork.front) != 1 || len(artwork.gallery) != 0 {
			t.Fatalf("handoff did not follow only the front: id=%d mbid=%s artwork=%+v", id, mbid, artwork)
		}
		return handoffErr
	}), nil)
	job := &river.Job[service.LibraryEditionArtworkArgs]{
		JobRow: &rivertype.JobRow{ID: 3},
		Args:   service.LibraryEditionArtworkArgs{ReleaseMBID: edition},
	}
	if err := worker.Work(t.Context(), job); !errors.Is(err, handoffErr) {
		t.Fatalf("worker error = %v; want handoff error", err)
	}
	if len(artwork.gallery) != 1 || artwork.gallery[0] != edition {
		t.Fatalf("album handoff failure suppressed gallery: %v", artwork.gallery)
	}
}

func TestLibraryEditionArtworkWorkerSnoozesFinalHandoffFailure(t *testing.T) {
	handoffErr := errors.New("handoff")
	worker := NewLibraryEditionArtworkWorker(&libraryArtworkProviderFixture{})
	worker.SetPublicationArtworkCompleter(artworkAlbumCompleterFunc(func(context.Context, int64, string) error {
		return handoffErr
	}), nil)
	job := &river.Job[service.LibraryEditionArtworkArgs]{
		JobRow: &rivertype.JobRow{ID: 1, Attempt: 2, MaxAttempts: 2},
		Args:   service.LibraryEditionArtworkArgs{ReleaseMBID: uuid.NewString()},
	}
	var snooze *river.JobSnoozeError
	if err := worker.Work(t.Context(), job); !errors.As(err, &snooze) {
		t.Fatalf("final handoff error = %v; want snooze", err)
	}
	job.Attempt--
	if err := worker.Work(t.Context(), job); !errors.Is(err, handoffErr) {
		t.Fatalf("retryable handoff error = %v; want original error", err)
	}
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

var _ river.JobArgs = service.LibraryArtistPhotoArgs{}
var _ river.JobArgs = service.LibraryEditionArtworkArgs{}
