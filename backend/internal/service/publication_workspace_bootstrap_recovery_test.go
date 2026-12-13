package service

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"

	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type bootstrapRecoveryFixture struct {
	workspace persistence.PublicationWorkspace
	bootstrap persistence.PublicationWorkspaceBootstrap
}

func (fixture bootstrapRecoveryFixture) ReadPublicationWorkspaceBootstrap(
	_ context.Context, workspace persistence.PublicationWorkspace,
) (persistence.PublicationWorkspaceBootstrap, bool, error) {
	return fixture.bootstrap, fixture.workspace == workspace, nil
}

type retiringBootstrapRecoveryFixture struct {
	bootstrapRecoveryFixture
	publicationWorkspaceCheckpoints
	retired []persistence.PublicationWorkspace
}

func (fixture *retiringBootstrapRecoveryFixture) RetirePublicationWorkspace(_ context.Context, workspace persistence.PublicationWorkspace) error {
	fixture.retired = append(fixture.retired, workspace)
	return nil
}

func TestRetireAbsentPublicationWorkspaceBootstrapDoesNotRetireOccupiedName(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	workspace := persistence.PublicationWorkspace{
		ID: id, RootPath: root, RelativePath: simplePublicationStagingPrefix + id.String(),
	}
	fixture := &retiringBootstrapRecoveryFixture{
		bootstrapRecoveryFixture: bootstrapRecoveryFixture{workspace: workspace},
	}
	registration := publicationWorkspaceRegistration{workspace: workspace, repository: fixture}
	occupied := filepath.Join(root, workspace.RelativePath)
	if err := os.Mkdir(occupied, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := retireAbsentPublicationWorkspaceBootstrap(t.Context(), registration); err != nil || len(fixture.retired) != 0 {
		t.Fatalf("occupied workspace retirement = %v, %v", fixture.retired, err)
	}
	if err := os.Remove(occupied); err != nil {
		t.Fatal(err)
	}
	if err := retireAbsentPublicationWorkspaceBootstrap(t.Context(), registration); err != nil ||
		len(fixture.retired) != 1 || fixture.retired[0] != workspace {
		t.Fatalf("absent workspace retirement = %v, %v", fixture.retired, err)
	}
}

func TestObservePublicationWorkspaceBootstrapKeepsUnconfirmedEntries(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	workspace := persistence.PublicationWorkspace{
		ID: id, RootPath: root, RelativePath: ".publication-delivery-" + id.String(),
	}
	fixture := bootstrapRecoveryFixture{workspace: workspace}
	opener := sourcefs.NewOutputOpener()
	check := func(want publicationWorkspaceBootstrapObservation) {
		t.Helper()
		got, err := observePublicationWorkspaceBootstrap(t.Context(), fixture, opener, workspace)
		if got != want || err != nil {
			t.Fatalf("bootstrap observation = %d, %v; want %d", got, err, want)
		}
	}
	check(workspaceBootstrapAbsent)
	dir := filepath.Join(root, workspace.RelativePath)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	check(workspaceBootstrapUnresolved) // Could be a crash before the checkpoint or a collision.
	fixture.bootstrap.DirectoryCreated = true
	check(workspaceBootstrapUnresolved) // Confirmation does not prove a bare directory is still ours.

	marker := filepath.Join(dir, publicationStagingWriterLock)
	if err := os.WriteFile(marker, []byte("marker"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(marker)
	if err != nil {
		t.Fatal(err)
	}
	stamp, valid := fileversion.Observe(info)
	if !valid {
		t.Fatal("expected a measurable marker version")
	}
	fixture.bootstrap.Marker = &stamp
	check(workspaceBootstrapMarkerMatches)
	if err := os.WriteFile(marker, []byte("replacement"), 0o600); err != nil {
		t.Fatal(err)
	}
	check(workspaceBootstrapUnresolved)
	if data, err := os.ReadFile(marker); err != nil || string(data) != "replacement" {
		t.Fatalf("observer changed marker: %q, %v", data, err)
	}
}

func TestObservePublicationWorkspaceBootstrapDoesNotTreatUnavailableRootAsAbsence(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	workspace := persistence.PublicationWorkspace{
		ID: id, RootPath: filepath.Join(root, "unavailable"), RelativePath: ".publication-delivery-" + id.String(),
	}
	fixture := bootstrapRecoveryFixture{workspace: workspace}
	got, err := observePublicationWorkspaceBootstrap(t.Context(), fixture, sourcefs.NewOutputOpener(), workspace)
	if got != workspaceBootstrapUnresolved || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("unavailable root observation = %d, %v", got, err)
	}
}
