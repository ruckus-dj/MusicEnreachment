package service_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

var _ service.InstallationRepository = (*persistence.ToolInstallationRepository)(nil)

type installationRepositoryFixture struct {
	installation *persistence.ToolInstallation
	activated    bool
	toolsRoot    string
	deleteCalls  int
}

func (fixture *installationRepositoryFixture) ActivateInstallation(context.Context, uuid.UUID, string, string, string, string) error {
	fixture.activated = true
	return nil
}

func (fixture *installationRepositoryFixture) GetInstallation(context.Context, uuid.UUID) (*persistence.ToolInstallation, error) {
	return fixture.installation, nil
}

func (fixture *installationRepositoryFixture) ListInstallations(context.Context, string, string, string) ([]persistence.ToolInstallation, error) {
	if fixture.installation == nil {
		return nil, nil
	}
	return []persistence.ToolInstallation{*fixture.installation}, nil
}

func (fixture *installationRepositoryFixture) DeleteInstallation(_ context.Context, _ uuid.UUID, _, _, _, _ string, removeFiles func(*persistence.ToolInstallation, string) error) error {
	fixture.deleteCalls++
	return removeFiles(fixture.installation, fixture.toolsRoot)
}

type toolsDirectoryFixture string

func (directory toolsDirectoryFixture) GetToolsDirectory(context.Context) (string, bool, error) {
	return string(directory), true, nil
}

type installationConfirmerFixture struct {
	err    error
	calls  int
	result tools.VerificationResult
}

func (confirmer *installationConfirmerFixture) ConfirmReadyInstallation(context.Context, string, tools.ReadyInstallation) (tools.VerificationResult, error) {
	confirmer.calls++
	return confirmer.result, confirmer.err
}

func TestActivationDoesNotChangeActiveSelectionWhenReadyConfirmationFails(t *testing.T) {
	id := uuid.New()
	repository := &installationRepositoryFixture{installation: &persistence.ToolInstallation{
		ID: id, PackageKind: "ffmpeg", PlatformGOOS: "linux", PlatformGOARCH: "amd64",
		State: "ready", RelativePath: "ffmpeg/8.0", ReleaseIdentity: "8.0",
		Version:                      "ffmpeg 8.0 + ffprobe 8.0",
		ExecutableVerificationOutput: json.RawMessage(`{"ffmpeg":"ffmpeg version 8.0","ffprobe":"ffprobe version 8.0"}`),
	}}
	confirmer := &installationConfirmerFixture{err: errors.New("confirmation mismatch")}
	installations := service.NewInstallations(
		repository,
		settings.Platform{GOOS: "linux", GOARCH: "amd64"},
		toolsDirectoryFixture("/tools"),
		confirmer,
	)

	if err := installations.Activate(context.Background(), "ffmpeg", id); err == nil {
		t.Fatal("activation accepted a ready installation that failed confirmation")
	}
	if repository.activated {
		t.Fatal("active setting changed after failed ready confirmation")
	}
	if confirmer.calls != 1 {
		t.Fatalf("confirmation calls = %d, want 1", confirmer.calls)
	}
}

type countingCommandRunner struct{ calls int }

func (runner *countingCommandRunner) Run(context.Context, string, ...string) ([]byte, error) {
	runner.calls++
	return nil, errors.New("ready installation binary must not execute")
}

func TestActivationConfirmsPersistedInstallationWithoutExecutingTools(t *testing.T) {
	root := t.TempDir()
	id := uuid.New()
	relative := filepath.Join("ffmpeg", "8.0")
	directory := filepath.Join(root, relative)
	if err := os.MkdirAll(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	evidence := map[string]string{"ffmpeg": "ffmpeg version 8.0", "ffprobe": "ffprobe version 8.0"}
	for name := range evidence {
		if err := os.WriteFile(filepath.Join(directory, name), []byte("binary"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	rawEvidence, err := json.Marshal(evidence)
	if err != nil {
		t.Fatal(err)
	}
	version, err := tools.CanonicalPackageVersion(evidence, tools.PackageFFmpeg, "linux")
	if err != nil {
		t.Fatal(err)
	}
	installation := &persistence.ToolInstallation{
		ID: id, PackageKind: "ffmpeg", PlatformGOOS: "linux", PlatformGOARCH: "amd64",
		State: "ready", ReleaseIdentity: "8.0", RelativePath: relative,
		Version: version, ExecutableVerificationOutput: rawEvidence,
	}
	repository := &installationRepositoryFixture{installation: installation}
	runner := &countingCommandRunner{}
	installations := service.NewInstallations(
		repository,
		settings.Platform{GOOS: "linux", GOARCH: "amd64"},
		toolsDirectoryFixture(root),
		tools.NewLifecycle(runner),
	)
	if err := installations.Activate(context.Background(), "ffmpeg", id); err != nil {
		t.Fatalf("activate persisted ready installation: %v", err)
	}
	if runner.calls != 0 {
		t.Fatalf("activation executed %d ready installation commands, want 0", runner.calls)
	}
	if !repository.activated {
		t.Fatal("active installation was not recorded")
	}
}

func TestActivationRejectsMissingReadyInstallationFileWithoutExecutingTools(t *testing.T) {
	root := t.TempDir()
	id := uuid.New()
	relative := filepath.Join("ffmpeg", "8.0")
	directory := filepath.Join(root, relative)
	if err := os.MkdirAll(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	evidence := map[string]string{"ffmpeg": "ffmpeg version 8.0", "ffprobe": "ffprobe version 8.0"}
	if err := os.WriteFile(filepath.Join(directory, "ffmpeg"), []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	rawEvidence, err := json.Marshal(evidence)
	if err != nil {
		t.Fatal(err)
	}
	version, err := tools.CanonicalPackageVersion(evidence, tools.PackageFFmpeg, "linux")
	if err != nil {
		t.Fatal(err)
	}
	installation := &persistence.ToolInstallation{
		ID: id, PackageKind: "ffmpeg", PlatformGOOS: "linux", PlatformGOARCH: "amd64",
		State: "ready", ReleaseIdentity: "8.0", RelativePath: relative,
		Version: version, ExecutableVerificationOutput: rawEvidence,
	}
	repository := &installationRepositoryFixture{installation: installation}
	runner := &countingCommandRunner{}
	installations := service.NewInstallations(
		repository,
		settings.Platform{GOOS: "linux", GOARCH: "amd64"},
		toolsDirectoryFixture(root),
		tools.NewLifecycle(runner),
	)
	if err := installations.Activate(context.Background(), "ffmpeg", id); err == nil {
		t.Fatal("activation accepted a ready installation with a missing executable")
	}
	if runner.calls != 0 {
		t.Fatalf("activation executed %d ready installation commands, want 0", runner.calls)
	}
	if repository.activated {
		t.Fatal("active setting changed after missing ready executable")
	}
}

func TestDeleteFailedInstallationPreservesUnownedTargets(t *testing.T) {
	root := t.TempDir()
	installation := &persistence.ToolInstallation{
		ID: uuid.New(), PackageKind: "ffmpeg", PlatformGOOS: "linux", PlatformGOARCH: "amd64",
		RelativePath: "ffmpeg/8.0", State: "failed",
	}
	directory := filepath.Join(root, installation.RelativePath)
	if err := os.MkdirAll(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, contents := range map[string]string{
		"ffmpeg": "unknown target", "ffprobe": "confirmed original restored after failed install",
	} {
		if err := os.WriteFile(filepath.Join(directory, name), []byte(contents), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	repository := &installationRepositoryFixture{installation: installation, toolsRoot: root}
	installations := service.NewInstallations(repository, settings.Platform{GOOS: "linux", GOARCH: "amd64"}, toolsDirectoryFixture(root), nil)
	if err := installations.Delete(context.Background(), "ffmpeg", installation.ID); err != nil {
		t.Fatalf("delete failed installation: %v", err)
	}
	if repository.deleteCalls != 1 {
		t.Fatalf("delete calls = %d, want 1", repository.deleteCalls)
	}
	for name, want := range map[string]string{
		"ffmpeg": "unknown target", "ffprobe": "confirmed original restored after failed install",
	} {
		got, err := os.ReadFile(filepath.Join(directory, name))
		if err != nil || string(got) != want {
			t.Fatalf("%s after failed installation deletion = %q, %v; want %q", name, got, err, want)
		}
	}
}

func TestDeleteReadyInstallationRemovesOnlyManagedTargets(t *testing.T) {
	root := t.TempDir()
	installation := &persistence.ToolInstallation{
		ID: uuid.New(), PackageKind: "ffmpeg", PlatformGOOS: "linux", PlatformGOARCH: "amd64",
		RelativePath: "ffmpeg/8.0", State: "ready",
	}
	directory := filepath.Join(root, installation.RelativePath)
	if err := os.MkdirAll(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ffmpeg", "ffprobe", "operator-note.txt"} {
		if err := os.WriteFile(filepath.Join(directory, name), []byte(name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	repository := &installationRepositoryFixture{installation: installation, toolsRoot: root}
	installations := service.NewInstallations(repository, settings.Platform{GOOS: "linux", GOARCH: "amd64"}, toolsDirectoryFixture(root), nil)
	if err := installations.Delete(context.Background(), "ffmpeg", installation.ID); err != nil {
		t.Fatalf("delete ready installation: %v", err)
	}
	if repository.deleteCalls != 1 {
		t.Fatalf("delete calls = %d, want 1", repository.deleteCalls)
	}
	for _, name := range []string{"ffmpeg", "ffprobe"} {
		if _, err := os.Lstat(filepath.Join(directory, name)); !os.IsNotExist(err) {
			t.Fatalf("managed target %s remains: %v", name, err)
		}
	}
	if contents, err := os.ReadFile(filepath.Join(directory, "operator-note.txt")); err != nil || string(contents) != "operator-note.txt" {
		t.Fatalf("unknown sibling after ready installation deletion = %q, %v", contents, err)
	}
}
