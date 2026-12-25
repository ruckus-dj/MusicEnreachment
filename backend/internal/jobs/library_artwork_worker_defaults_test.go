package jobs

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

type editionDefaultWorkerFixture struct {
	libraryArtworkProviderFixture
	calls     []string
	selectErr error
}

func (fixture *editionDefaultWorkerFixture) EnsureFront(ctx context.Context, mbid string) error {
	fixture.calls = append(fixture.calls, "front")
	return fixture.libraryArtworkProviderFixture.EnsureFront(ctx, mbid)
}

func (fixture *editionDefaultWorkerFixture) EnsureGallery(ctx context.Context, mbid string) error {
	fixture.calls = append(fixture.calls, "gallery")
	return fixture.libraryArtworkProviderFixture.EnsureGallery(ctx, mbid)
}

func (fixture *editionDefaultWorkerFixture) SelectEditionDefaults(context.Context, string) error {
	fixture.calls = append(fixture.calls, "defaults")
	return fixture.selectErr
}

func TestLibraryEditionArtworkWorkerSelectsDefaultsAfterFrontBeforeGallery(t *testing.T) {
	fixture := &editionDefaultWorkerFixture{}
	worker := NewLibraryEditionArtworkWorker(fixture)
	job := &river.Job[service.LibraryEditionArtworkArgs]{Args: service.LibraryEditionArtworkArgs{
		ReleaseMBID: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
	}}
	if err := worker.Work(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(fixture.calls, []string{"front", "defaults", "gallery"}) {
		t.Fatalf("work order = %v, want front, defaults, gallery", fixture.calls)
	}
}

func TestLibraryEditionArtworkWorkerSkipsDefaultsAfterFrontFailure(t *testing.T) {
	fixture := &editionDefaultWorkerFixture{
		libraryArtworkProviderFixture: libraryArtworkProviderFixture{err: errors.New("temporary")},
	}
	worker := NewLibraryEditionArtworkWorker(fixture)
	job := &river.Job[service.LibraryEditionArtworkArgs]{Args: service.LibraryEditionArtworkArgs{
		ReleaseMBID: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
	}}
	if err := worker.Work(context.Background(), job); err == nil {
		t.Fatal("Work() hid a provider failure")
	}
	if !reflect.DeepEqual(fixture.calls, []string{"front", "gallery"}) {
		t.Fatalf("work order = %v, want front and gallery only", fixture.calls)
	}
}

func TestLibraryEditionArtworkExplicitFrontRetryDoesNotSelectOrApply(t *testing.T) {
	fixture := &editionDefaultWorkerFixture{}
	worker := NewLibraryEditionArtworkWorker(fixture)
	job := &river.Job[service.LibraryEditionArtworkArgs]{Args: service.LibraryEditionArtworkArgs{
		ReleaseMBID: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		FrontOnly:   true,
	}}
	if err := worker.Work(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	if len(fixture.calls) != 0 || !reflect.DeepEqual(fixture.refresh, []string{job.Args.ReleaseMBID}) {
		t.Fatalf("explicit front retry called %v, want only front", fixture.calls)
	}
}
