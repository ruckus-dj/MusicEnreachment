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
	artist        *persistence.LibraryCatalogArtist
	artistErr     error
	releaseMBIDs  []string
	releaseErr    error
	releaseStates map[string]persistence.CoverArtArchiveRelease
	stateErr      error
	gallery       map[string]bool
	galleryCalls  []string
	galleryErr    error
}

func (fixture *libraryArtworkProjectionFixture) ReadLibraryArtist(context.Context, uuid.UUID) (*persistence.LibraryCatalogArtist, error) {
	return fixture.artist, fixture.artistErr
}

func (fixture *libraryArtworkProjectionFixture) ReadLibraryArtistCoverArtReleaseMBIDs(context.Context, uuid.UUID) ([]string, error) {
	return fixture.releaseMBIDs, fixture.releaseErr
}

func (fixture *libraryArtworkProjectionFixture) ReadCoverArtArchiveRelease(_ context.Context, mbid string) (persistence.CoverArtArchiveRelease, error) {
	if fixture.stateErr != nil {
		return persistence.CoverArtArchiveRelease{}, fixture.stateErr
	}
	return fixture.releaseStates[mbid], nil
}

func (fixture *libraryArtworkProjectionFixture) ReadCoverArtArchiveReleaseStatuses(_ context.Context, mbids []string) (map[string]persistence.CoverArtArchiveRelease, error) {
	if fixture.stateErr != nil {
		return nil, fixture.stateErr
	}
	result := make(map[string]persistence.CoverArtArchiveRelease, len(mbids))
	for _, mbid := range mbids {
		state, ok := fixture.releaseStates[mbid]
		if !ok {
			state = persistence.CoverArtArchiveRelease{
				ReleaseMBID: mbid, FrontStatus: persistence.CoverArtArchiveUnchecked,
				GalleryStatus: persistence.CoverArtArchiveUnchecked,
			}
		}
		result[mbid] = state
	}
	return result, nil
}

func (fixture *libraryArtworkProjectionFixture) CoverArtArchiveGalleryEligible(_ context.Context, mbid string) (bool, error) {
	fixture.galleryCalls = append(fixture.galleryCalls, mbid)
	return fixture.gallery[mbid], fixture.galleryErr
}

type libraryArtworkDiscographyFixture struct {
	mbids []string
	err   error
}

func (fixture *libraryArtworkDiscographyFixture) EnsureArtistDiscography(_ context.Context, mbid string) error {
	fixture.mbids = append(fixture.mbids, mbid)
	return fixture.err
}

type libraryArtworkPhotoFixture struct {
	artistIDs []uuid.UUID
	err       error
}

func (fixture *libraryArtworkPhotoFixture) Resolve(_ context.Context, artistID uuid.UUID) (service.LibraryArtistPhotoResponse, error) {
	fixture.artistIDs = append(fixture.artistIDs, artistID)
	return service.LibraryArtistPhotoResponse{}, fixture.err
}

type libraryArtworkEditionEnqueuerFixture struct {
	args []service.LibraryEditionArtworkArgs
	err  error
}

func (fixture *libraryArtworkEditionEnqueuerFixture) EnqueueEdition(_ context.Context, releaseMBID string) error {
	fixture.args = append(fixture.args, service.LibraryEditionArtworkArgs{ReleaseMBID: releaseMBID})
	return fixture.err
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

func TestLibraryArtistArtworkWorkerSnoozesBusyDiscographyAndEnqueuesLocalEditions(t *testing.T) {
	artistID, artistMBID, releaseMBID := uuid.New(), uuid.NewString(), uuid.NewString()
	projection := &libraryArtworkProjectionFixture{
		artist: visibleArtworkArtist(artistID, artistMBID), releaseMBIDs: []string{releaseMBID},
	}
	editions := &libraryArtworkEditionEnqueuerFixture{}
	worker := NewLibraryArtistArtworkWorker(projection, &libraryArtworkDiscographyFixture{err: persistence.ErrArtistDiscographyBusy}, editions)
	job := &river.Job[service.LibraryArtistArtworkArgs]{Args: service.LibraryArtistArtworkArgs{ArtistID: artistID, ArtistMBID: artistMBID}}
	var snooze *river.JobSnoozeError
	if err := worker.Work(t.Context(), job); !errors.As(err, &snooze) {
		t.Fatalf("error = %v, want snooze", err)
	}
	if len(editions.args) != 1 || editions.args[0].ReleaseMBID != releaseMBID {
		t.Fatalf("local editions = %v", editions.args)
	}
}

func TestLibraryArtistArtworkWorkerWarmsDiscographyAndNeededEditions(t *testing.T) {
	artistID := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	artistMBID := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	frontNeeded := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	frontDone := "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	galleryNeeded := "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	projection := &libraryArtworkProjectionFixture{
		artist:       visibleArtworkArtist(artistID, artistMBID),
		releaseMBIDs: []string{frontNeeded, frontDone, galleryNeeded, "not-an-mbid"},
		releaseStates: map[string]persistence.CoverArtArchiveRelease{
			frontNeeded:   {FrontStatus: persistence.CoverArtArchiveUnchecked},
			frontDone:     {FrontStatus: persistence.CoverArtArchiveFrontPresent, GalleryStatus: persistence.CoverArtArchiveGalleryComplete},
			galleryNeeded: {FrontStatus: persistence.CoverArtArchiveFrontPresent, GalleryStatus: persistence.CoverArtArchiveUnchecked},
		},
		gallery: map[string]bool{galleryNeeded: true},
	}
	discography := &libraryArtworkDiscographyFixture{}
	editions := &libraryArtworkEditionEnqueuerFixture{}
	worker := NewLibraryArtistArtworkWorker(projection, discography, editions)

	job := &river.Job[service.LibraryArtistArtworkArgs]{Args: service.LibraryArtistArtworkArgs{
		ArtistID: artistID, ArtistMBID: artistMBID,
	}}
	if err := worker.Work(context.Background(), job); err != nil {
		t.Fatalf("Work() error = %v", err)
	}
	if !reflect.DeepEqual(discography.mbids, []string{artistMBID}) {
		t.Fatalf("discography calls = %v, want %s", discography.mbids, artistMBID)
	}
	if len(editions.args) != 2 || editions.args[0].ReleaseMBID != frontNeeded || editions.args[1].ReleaseMBID != galleryNeeded {
		t.Fatalf("edition enqueues = %+v, want front-needed and gallery-needed only", editions.args)
	}
	if !reflect.DeepEqual(projection.galleryCalls, []string{galleryNeeded}) {
		t.Fatalf("gallery eligibility calls = %v, want only the incomplete eligible edition", projection.galleryCalls)
	}
}

func TestLibraryArtistArtworkWorkerSkipsRemovedOrRelinkedArtist(t *testing.T) {
	artistID := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	artistMBID := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	for name, projection := range map[string]*libraryArtworkProjectionFixture{
		"removed":  {artist: nil},
		"relinked": {artist: visibleArtworkArtist(artistID, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")},
		"hidden":   {artist: &persistence.LibraryCatalogArtist{ID: artistID}},
	} {
		t.Run(name, func(t *testing.T) {
			discography := &libraryArtworkDiscographyFixture{}
			editions := &libraryArtworkEditionEnqueuerFixture{}
			worker := NewLibraryArtistArtworkWorker(projection, discography, editions)
			job := &river.Job[service.LibraryArtistArtworkArgs]{Args: service.LibraryArtistArtworkArgs{
				ArtistID: artistID, ArtistMBID: artistMBID,
			}}
			if err := worker.Work(context.Background(), job); err != nil {
				t.Fatalf("Work() error = %v", err)
			}
			if len(discography.mbids) != 0 || len(editions.args) != 0 {
				t.Fatalf("ineligible artist performed work: discography=%v editions=%v",
					discography.mbids, editions.args)
			}
		})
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

func TestLibraryArtistArtworkWorkerKeepsLocalEditionWorkAfterDiscographyFailure(t *testing.T) {
	artistID := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	artistMBID := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	releaseMBID := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	projection := &libraryArtworkProjectionFixture{
		artist:       visibleArtworkArtist(artistID, artistMBID),
		releaseMBIDs: []string{releaseMBID},
		releaseStates: map[string]persistence.CoverArtArchiveRelease{
			releaseMBID: {FrontStatus: persistence.CoverArtArchiveUnchecked},
		},
	}
	discography := &libraryArtworkDiscographyFixture{err: errors.New("temporary provider failure")}
	editions := &libraryArtworkEditionEnqueuerFixture{}
	worker := NewLibraryArtistArtworkWorker(projection, discography, editions)
	job := &river.Job[service.LibraryArtistArtworkArgs]{Args: service.LibraryArtistArtworkArgs{
		ArtistID: artistID, ArtistMBID: artistMBID,
	}}
	if err := worker.Work(context.Background(), job); err == nil {
		t.Fatal("Work() hid the discography failure")
	}
	if len(editions.args) != 1 || editions.args[0].ReleaseMBID != releaseMBID {
		t.Fatalf("edition enqueues = %+v, want known local edition", editions.args)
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

func TestLibraryArtworkDispatchPeriodicJobSchedule(t *testing.T) {
	periodic := NewLibraryArtworkDispatchPeriodicJob()
	value := reflect.ValueOf(periodic)
	interval := time.Duration(periodicJobField(t, value, "scheduleFunc", "interval").Int())
	if interval != time.Minute {
		t.Fatalf("library artwork dispatch interval = %s, want %s", interval, time.Minute)
	}
	if id := periodicJobField(t, value, "opts", "ID").String(); id != "library-artwork-dispatch" {
		t.Fatalf("library artwork dispatch periodic job ID = %q", id)
	}
	if !periodicJobField(t, value, "opts", "RunOnStart").Bool() {
		t.Fatal("library artwork dispatch periodic job does not run on start")
	}
	constructor := periodicJobField(t, value, "constructorFunc")
	if constructor.IsNil() || constructor.Pointer() != reflect.ValueOf(service.LibraryArtworkDispatchInsert).Pointer() {
		t.Fatal("library artwork dispatch periodic job does not insert the durable sweep root")
	}
	args, opts := service.LibraryArtworkDispatchInsert()
	if _, ok := args.(service.LibraryArtworkDispatchArgs); !ok || opts == nil ||
		opts.Queue != service.LibraryArtworkQueue || !opts.UniqueOpts.ByArgs {
		t.Fatalf("dispatch root args/options = %#v/%+v, want unique dedicated queue page", args, opts)
	}
	if !reflect.DeepEqual(opts.UniqueOpts.ByState, []rivertype.JobState{
		rivertype.JobStateAvailable, rivertype.JobStateCompleted, rivertype.JobStatePending,
		rivertype.JobStateRunning, rivertype.JobStateRetryable, rivertype.JobStateScheduled,
	}) {
		t.Fatalf("dispatch unique states = %v", opts.UniqueOpts.ByState)
	}
}

var _ river.JobArgs = service.LibraryArtworkDispatchArgs{}
var _ river.JobArgs = service.LibraryArtistArtworkArgs{}
var _ river.JobArgs = service.LibraryArtistPhotoArgs{}
var _ river.JobArgs = service.LibraryEditionArtworkArgs{}
