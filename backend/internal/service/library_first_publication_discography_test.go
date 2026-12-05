package service

import (
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

func TestFirstPublicationPreviewAndAdmissionDoNotRequireDiscography(t *testing.T) {
	repository, runtime, releaseID, positionID, guard := automaticAdmissionFixture(t)
	artistMBID := uuid.NewString()
	repository.snapshot.ReleasePrimaryCredits[0].MBID = &artistMBID
	service := newLibraryPublications(repository, runtime, libraryPublicationsTestRiver{}, tools.Platform{GOOS: "darwin", GOARCH: "arm64"})
	service.resolveNamespace = finalizeFirstPublicationNamespace
	choice, err := automaticFirstSourceChoice(repository.snapshot, publication.AudioFormatMKA)
	if err != nil {
		t.Fatal(err)
	}
	preview, err := service.PreviewFirstSelected(t.Context(), releaseID, positionID, &choice)
	if err != nil || len(preview.Blockers) != 0 {
		t.Fatalf("preview = %+v, error = %v", preview, err)
	}
	_, err = service.AdmitFirst(t.Context(), releaseID, positionID, FirstPublicationConfirmation{
		PreviewDigest: preview.ContextDigest, ExpectedEpoch: guard.OutputEpoch, SourceChoice: &choice,
	})
	if err != nil || repository.manualCalls != 1 {
		t.Fatalf("admission error = %v, calls = %d", err, repository.manualCalls)
	}
}
