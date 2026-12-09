package jobs

import (
	"context"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

// Expose ownership checkpoints to construct exact process-stop images.
// Recovery itself is always exercised through InstallationWorker.Work.
var RecordMoveSourcesForTest = recordMoveSources

var LoadMoveRestoreRecordForTest = loadOldSourceRestoreRecord

var SaveMoveRestoreRecordForTest = saveOldSourceRestoreRecord

var MoveRestorePathsForTest = oldSourceRestorePaths

var NewMovePublicationForTest = newMovePublication

var SaveMovePublicationForTest = saveMovePublication

var LoadMovePublicationForTest = loadMovePublication

var ObserveToolFileForTest = observeToolFile

var LoadInstallPublicationForTest = loadInstallPublication

var SaveInstallPublicationForTest = saveInstallPublication

func PrepareAndPublishInstallForTest(ctx context.Context, staging string, operation *persistence.Operation, installation *persistence.ToolInstallation, snapshot service.InstallInputSnapshot) error {
	publication, err := prepareInstallPublication(staging, operation, installation, snapshot, snapshot.ToolsRoot, installation.PlatformGOOS)
	if err != nil {
		return err
	}
	return new(InstallationWorker).publishInstallFiles(ctx, staging, publication)
}
