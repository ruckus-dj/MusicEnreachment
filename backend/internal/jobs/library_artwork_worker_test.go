package jobs

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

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

func (fixture *libraryArtworkPhotoFixture) ResolveBoundArtistPhoto(_ context.Context, artistID uuid.UUID, _ string) (service.LibraryArtistPhotoResponse, error) {
	fixture.artistIDs = append(fixture.artistIDs, artistID)
	return service.LibraryArtistPhotoResponse{}, fixture.err
}

type libraryArtworkProviderFixture struct {
	refresh  []string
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

func (fixture *libraryArtworkProviderFixture) RefreshFront(_ context.Context, mbid string) error {
	fixture.refresh = append(fixture.refresh, mbid)
	return fixture.err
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
	if !reflect.DeepEqual(artwork.refresh, []string{mbid}) || len(artwork.front)+len(artwork.gallery)+len(artwork.defaults) != 0 {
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
	for _, stop := range []error{persistence.ErrMediaHandoff, persistence.ErrMediaStorage} {
		artwork.err = stop
		if err := worker.Work(t.Context(), job); !errors.Is(err, stop) || len(artwork.deliveryGallery) != 1 || len(artwork.defaults) != 0 {
			t.Fatalf("media checkpoint advanced business phases: %v", err)
		}
	}
}

type editionArtworkTurnFixture struct {
	editionArtworkDeliveryFixture
	executions                       []persistence.ReleaseArtworkExecution
	prepared, attempted              bool
	markErr, turnErr                 error
	legacyCalls, reads, marks, turns int
}

func (fixture *editionArtworkTurnFixture) EnsureEditionGallery(context.Context, string, service.EditionArtworkFrontAttempts) error {
	fixture.legacyCalls++
	return nil
}

func (fixture *editionArtworkTurnFixture) ReadEditionArtworkFrontPhase(_ context.Context, _ string, execution persistence.ReleaseArtworkExecution) (bool, bool, error) {
	fixture.executions = append(fixture.executions, execution)
	fixture.reads++
	return fixture.prepared, fixture.attempted, nil
}

func (fixture *editionArtworkTurnFixture) MarkEditionArtworkFrontAttempted(_ context.Context, _ string, execution persistence.ReleaseArtworkExecution, prepared bool) error {
	fixture.executions = append(fixture.executions, execution)
	fixture.marks++
	if fixture.markErr == nil {
		fixture.attempted, fixture.prepared = true, prepared
	}
	return fixture.markErr
}

func (fixture *editionArtworkTurnFixture) EnsureEditionGalleryTurn(_ context.Context, _ string, _ service.EditionArtworkFrontAttempts, execution persistence.ReleaseArtworkExecution) error {
	fixture.executions = append(fixture.executions, execution)
	fixture.turns++
	return fixture.turnErr
}

func TestLibraryEditionArtworkWorkerOnlySnoozesConfirmedContinuation(t *testing.T) {
	t.Parallel()
	continuation := service.EditionArtworkGalleryContinuation{WakeAt: time.Now().Add(time.Hour), WakeAfter: 3 * time.Second}
	busy := persistence.CoverArtOriginalRequestBusyError{ExpiresAt: time.Now().Add(time.Hour)}
	failedWrite, failedFront := errors.New("gallery state write failed"), errors.New("front default preparation failed")
	for _, tt := range []struct {
		name       string
		prepared   bool
		attempted  bool
		frontErr   error
		markErr    error
		turnErr    error
		wantErr    error
		wantSnooze time.Duration
		wantMarks  int
		wantFront  bool
	}{
		{name: "free turn prefers DB relative deadline", turnErr: continuation, wantSnooze: 3 * time.Second, wantMarks: 1, wantFront: true},
		{name: "uncommitted continuation retries", prepared: true, turnErr: errors.Join(continuation, failedWrite), wantErr: failedWrite},
		{name: "busy front does not mask failed gallery write", frontErr: busy, turnErr: failedWrite, wantErr: failedWrite, wantMarks: 1, wantFront: true},
		{name: "busy front does not defer a due gallery original", frontErr: busy, turnErr: continuation, wantSnooze: 3 * time.Second, wantMarks: 1, wantFront: true},
		{name: "genuine front failure does not consume an owed gallery handoff", frontErr: failedFront, turnErr: continuation, wantSnooze: 3 * time.Second, wantMarks: 1, wantFront: true},
		{name: "continuation skips previously failed front", attempted: true, frontErr: failedFront, turnErr: continuation, wantSnooze: 3 * time.Second},
		{name: "previous front failure is rechecked and returned after gallery", attempted: true, frontErr: failedFront, wantErr: failedFront, wantFront: true},
		{name: "previous front failure can recover after gallery", attempted: true, wantFront: true},
		{name: "failed front preparation stamp retries", markErr: failedWrite, turnErr: continuation, wantErr: failedWrite, wantMarks: 1, wantFront: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			artwork := &editionArtworkTurnFixture{
				prepared:  tt.prepared,
				attempted: tt.attempted,
				markErr:   tt.markErr,
				turnErr:   tt.turnErr,
			}
			artwork.err = tt.frontErr
			now := time.Now()
			job := &river.Job[service.LibraryEditionArtworkArgs]{
				JobRow: &rivertype.JobRow{ID: 45, AttemptedAt: &now},
				Args:   service.LibraryEditionArtworkArgs{ReleaseMBID: uuid.NewString()},
			}
			err := NewLibraryEditionArtworkWorker(artwork).Work(t.Context(), job)
			snooze, snoozed := errors.AsType[*river.JobSnoozeError](err)
			if tt.wantSnooze != 0 && (!snoozed || snooze.Duration != tt.wantSnooze) ||
				tt.wantSnooze == 0 && (snoozed || !errors.Is(err, tt.wantErr)) {
				t.Fatalf("work = %v; want error %v or snooze %v", err, tt.wantErr, tt.wantSnooze)
			}
			wantTurns, wantFronts := 1, 0
			if tt.markErr != nil {
				wantTurns = 0
			}
			if tt.wantFront {
				wantFronts = 1
			}
			if artwork.reads != 1 || artwork.marks != tt.wantMarks || artwork.legacyCalls != 0 ||
				artwork.turns != wantTurns || len(artwork.deliveryFront) != wantFronts {
				t.Fatalf("unexpected preparation/turn calls: %+v", artwork)
			}
			if artwork.prepared != (tt.prepared || tt.wantMarks == 1 && tt.markErr == nil && tt.frontErr == nil) {
				t.Fatalf("failed front work recorded as prepared: %+v", artwork)
			}
			for _, execution := range artwork.executions {
				if execution.JobID != job.ID || !execution.AttemptedAt.Equal(now) {
					t.Fatalf("service received execution %+v, want job %d attempted_at %s", execution, job.ID, now)
				}
			}
		})
	}
}

var _ river.JobArgs = service.LibraryArtistPhotoArgs{}
var _ river.JobArgs = service.LibraryEditionArtworkArgs{}
