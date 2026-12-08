package settings_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

const setupCompletionArtistID = "5b11f4ce-a62d-471e-81fc-a69a8278c7da"

func TestValidatePathsMissingOutputSharesExistingAncestorProbeGuard(t *testing.T) {
	ctx := context.Background()
	store := newMemoryStore()
	setup := service.NewSetup(store, settings.New(store, nil), settings.PlatformState{}, nil, nil)
	tools := t.TempDir()
	parent := t.TempDir()
	missingOutput := filepath.Join(parent, "not-created", "output")

	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	releaseGuard := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseGuard()
	guardDone := make(chan error, 1)
	go func() {
		guardDone <- settings.WithProbeDirectory(parent, func(string) error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered
	if err := os.WriteFile(filepath.Join(parent, ".melotrove-semantics-user-file"), []byte("user"), 0o600); err != nil {
		t.Fatal(err)
	}

	missingDone := make(chan error, 1)
	go func() {
		_, err := setup.ValidatePaths(ctx, tools, missingOutput)
		missingDone <- err
	}()
	parentDone := make(chan error, 1)
	go func() {
		_, err := setup.ValidatePaths(ctx, tools, parent)
		parentDone <- err
	}()
	releaseGuard()
	if err := <-guardDone; err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-missingDone:
		if err != nil {
			t.Errorf("missing output probe should use its writable existing ancestor: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("missing output validation remained blocked")
	}
	select {
	case err := <-parentDone:
		if err == nil || !strings.Contains(err.Error(), "empty") {
			t.Errorf("existing non-empty output was not rejected: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("existing output validation remained blocked")
	}
	if _, err := os.Stat(missingOutput); !os.IsNotExist(err) {
		t.Errorf("path validation created missing output %q: %v", missingOutput, err)
	}
}

func TestValidatePathsMissingOutputUnderCompletedOutputUsesAncestor(t *testing.T) {
	ctx := context.Background()
	store := newMemoryStore()
	tools, output := t.TempDir(), t.TempDir()
	store.data[settings.ToolsDirectoryKey] = tools
	store.data[settings.OutputDirectoryKey] = output
	store.data[settings.SetupCompletedAtKey] = "2026-09-28T00:00:00Z"
	if err := os.WriteFile(filepath.Join(output, "published.mka"), []byte("music"), 0o644); err != nil {
		t.Fatal(err)
	}
	setup := service.NewSetup(store, settings.New(store, nil), settings.PlatformState{}, nil, nil)

	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	releaseProbe := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseProbe()
	var pause sync.Once
	restore := settings.SetProbeFilesystemSemanticsHook(func() {
		pause.Do(func() { close(entered); <-release })
	})
	defer restore()
	first := make(chan error, 1)
	go func() { _, err := setup.ValidatePaths(ctx, "", ""); first <- err }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("initial validation did not reach probe hook")
	}

	// The prospective output is below the completed output, so both probes
	// resolve to the same actual directory and must share its guard.
	missing := filepath.Join(output, "absent", "output")
	normalizedOutput, err := settings.NormalizePath(output)
	if err != nil {
		t.Fatal(err)
	}
	registered := make(chan struct{}, 1)
	restoreRegistration := settings.SetProbeDirectoryRegistrationHook(func(path string) {
		if path == normalizedOutput {
			registered <- struct{}{}
		}
	})
	defer restoreRegistration()
	second := make(chan error, 1)
	go func() { _, err := setup.ValidatePaths(ctx, tools, missing); second <- err }()
	select {
	case <-registered:
	case <-time.After(5 * time.Second):
		t.Fatal("missing output validation did not register for the ancestor guard")
	}
	restoreRegistration()
	releaseProbe()
	for name, ch := range map[string]<-chan error{"initial": first, "missing ancestor": second} {
		select {
		case err := <-ch:
			if err != nil {
				t.Errorf("%s validation: %v", name, err)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("%s validation remained blocked", name)
		}
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Errorf("validation created missing ancestor: %v", err)
	}
}

func TestOutputProbeSerializesConcurrentSetupOperations(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, err := w.Write([]byte(`{"id":"` + setupCompletionArtistID + `"}`)); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	setup, registry, _ := filesystemCompletionFixture(t, server.URL)
	config, err := registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	output, _, err := registry.GetOutputDirectory(ctx)
	if err != nil {
		t.Fatal(err)
	}

	for _, area := range []string{"analysis", "publication", "checks", "media"} {
		if err := os.MkdirAll(filepath.Join(output, area), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	releaseProbe := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseProbe()
	var pause sync.Once
	registered := make(chan string, 4)
	restoreRegistration := settings.SetProbeDirectoryRegistrationHook(func(path string) {
		if path == output {
			registered <- path
		}
	})
	defer restoreRegistration()
	restore := settings.SetProbeFilesystemSemanticsHook(func() {
		pause.Do(func() { close(entered); <-release })
	})
	defer restore()
	stateDone := make(chan error, 1)
	go func() { _, err := setup.State(ctx); stateDone <- err }()
	select {
	case <-registered:
	case <-ctx.Done():
		t.Fatal("state did not register for the output guard")
	}
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("state did not reach the filesystem probe seam")
	}
	entries, err := os.ReadDir(output)
	if err != nil || len(entries) != 5 {
		t.Fatalf("semantics probe entries are not present while paused: %v, %v", entries, err)
	}
	completeDone := make(chan error, 1)
	go func() { completeDone <- setup.Complete(ctx, config.Identity) }()
	select {
	case <-registered:
	case <-ctx.Done():
		t.Fatal("completion did not register for the output guard")
	}
	saveDone := make(chan error, 1)
	go func() {
		saveDone <- setup.SaveRuntimeUpdate(ctx, service.RuntimeUpdateRequest{OutputDirectory: &output})
	}()
	select {
	case <-registered:
	case <-ctx.Done():
		t.Fatal("runtime save did not register for the output guard")
	}
	validateDone := make(chan error, 1)
	go func() { _, err := setup.ValidatePaths(ctx, "", ""); validateDone <- err }()
	select {
	case <-registered:
	case <-ctx.Done():
		t.Fatal("path validation did not register for the output guard")
	}
	restoreRegistration()
	releaseProbe()
	for name, result := range map[string]<-chan error{"state": stateDone, "complete": completeDone, "save runtime": saveDone, "validate paths": validateDone} {
		select {
		case err := <-result:
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
		case <-ctx.Done():
			t.Errorf("%s remained blocked: %v", name, ctx.Err())
		}
	}
	if _, err := settings.ProbeOutputDirectory(output, false); err != nil {
		t.Fatalf("probe retry after concurrent setup operations: %v", err)
	}
	entries, err = os.ReadDir(output)
	if err != nil || len(entries) != 4 {
		t.Fatalf("concurrent probes left artifacts: %v, %v", entries, err)
	}
}

func TestSourceValidationNeverAttemptsFilesystemCreates(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	source := filepath.Join(base, "Music")
	managed := filepath.Join(base, "music")
	if err := os.Mkdir(source, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(managed, 0o755); err != nil {
		if os.IsExist(err) {
			t.Skip("requires a case-sensitive filesystem")
		}
		t.Fatal(err)
	}
	sourceInfo, err := os.Stat(source)
	if err != nil {
		t.Fatal(err)
	}
	managedInfo, err := os.Stat(managed)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(sourceInfo, managedInfo) {
		t.Skip("requires a case-sensitive filesystem")
	}
	nested := filepath.Join(source, "nested")
	if err := os.Mkdir(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	repository := &filesystemSourceRepository{}
	roots := service.NewSourceRoots(repository, filesystemManagedPaths{tools: managed})
	var attempts int
	restore := settings.SetFilesystemCreateAttemptHook(func(string) { attempts++ })
	defer restore()

	created, err := roots.Create(ctx, "Music", source, "in_place")
	if err != nil {
		t.Fatalf("create source root: %v", err)
	}
	if _, err := roots.ValidateSourcePath(ctx, source, &created.ID); err != nil {
		t.Fatalf("revalidate source path: %v", err)
	}
	newPath := nested
	if _, err := roots.Edit(ctx, created.ID, service.SourceRootEdit{ConfiguredPath: &newPath}); err != nil {
		t.Fatalf("edit source root: %v", err)
	}
	if attempts != 0 {
		t.Fatalf("source path validation attempted %d filesystem creates", attempts)
	}
}

type filesystemCompletionStore struct{ synchronizedSettingsStore }

func (s *filesystemCompletionStore) Set(ctx context.Context, key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.memoryStore.Set(ctx, key, value)
}
func (s *filesystemCompletionStore) SetIfAbsent(ctx context.Context, key, value string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.memoryStore.SetIfAbsent(ctx, key, value)
}
func (s *filesystemCompletionStore) InitializePlatform(ctx context.Context, goos, arch string) (string, string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.memoryStore.InitializePlatform(ctx, goos, arch)
}
func (s *filesystemCompletionStore) UpdateRuntime(ctx context.Context, _, _ string, values map[string]string) error {
	return s.SetMany(ctx, values)
}
func (s *filesystemCompletionStore) CompleteSetupIfCurrent(_ context.Context, expected map[string]string, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, checked := range expected {
		if s.data[key] != checked {
			return errors.New("setup configuration changed during final check")
		}
	}
	s.data[settings.MusicBrainzVerifiedAtKey] = value
	if _, exists := s.data[settings.SetupCompletedAtKey]; !exists {
		s.data[settings.SetupCompletedAtKey] = value
	}
	return nil
}

type filesystemInstallations struct {
	items map[uuid.UUID]*persistence.ToolInstallation
}

func (f filesystemInstallations) GetInstallation(_ context.Context, id uuid.UUID) (*persistence.ToolInstallation, error) {
	if installation, ok := f.items[id]; ok {
		return installation, nil
	}
	return nil, errors.New("installation not found")
}
func (f filesystemInstallations) ListInstallations(_ context.Context, _, _, _ string) ([]persistence.ToolInstallation, error) {
	items := make([]persistence.ToolInstallation, 0, len(f.items))
	for _, item := range f.items {
		items = append(items, *item)
	}
	return items, nil
}
func filesystemCompletionFixture(t *testing.T, endpoint string) (*service.SetupService, *settings.Registry, *filesystemCompletionStore) {
	t.Helper()
	ctx := t.Context()
	store := &filesystemCompletionStore{synchronizedSettingsStore{memoryStore: memoryStore{data: make(map[string]string)}}}
	registry := settings.New(store, nil)
	platform, err := registry.InitializePlatform(ctx, settings.Platform{GOOS: "linux", GOARCH: "amd64"})
	if err != nil {
		t.Fatal(err)
	}
	tools, output := t.TempDir(), t.TempDir()
	if err := registry.SetToolsDirectory(ctx, tools, ""); err != nil {
		t.Fatal(err)
	}
	if err := registry.SetOutputDirectory(ctx, output, tools); err != nil {
		t.Fatal(err)
	}
	if err := store.Set(ctx, settings.PublicationFormatKey, "mka"); err != nil {
		t.Fatal(err)
	}
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", endpoint); err != nil {
		t.Fatal(err)
	}
	if err := registry.MarkMusicBrainzVerified(ctx); err != nil {
		t.Fatal(err)
	}
	ffmpegID, fpcalcID := uuid.New(), uuid.New()
	_ = store.Set(ctx, settings.ActiveFFmpegInstallationKey, ffmpegID.String())
	_ = store.Set(ctx, settings.ActiveFPCalcInstallationKey, fpcalcID.String())
	installations := filesystemInstallations{items: map[uuid.UUID]*persistence.ToolInstallation{
		ffmpegID: {ID: ffmpegID, PackageKind: "ffmpeg", PlatformGOOS: "linux", PlatformGOARCH: "amd64", State: "ready", VerifiedAt: new(time.Time), ExecutableVerificationOutput: []byte(`{"ffmpeg":"ffmpeg version 8.0","ffprobe":"ffprobe version 8.0"}`)},
		fpcalcID: {ID: fpcalcID, PackageKind: "fpcalc", PlatformGOOS: "linux", PlatformGOARCH: "amd64", State: "ready", VerifiedAt: new(time.Time), ExecutableVerificationOutput: []byte(`{"fpcalc":"fpcalc version 1.6.1"}`)},
	}}
	return service.NewSetup(store, registry, platform, installations, nil), registry, store
}

type filesystemManagedPaths struct{ tools string }

func (f filesystemManagedPaths) GetToolsDirectory(context.Context) (string, bool, error) {
	return f.tools, f.tools != "", nil
}
func (f filesystemManagedPaths) GetOutputDirectory(context.Context) (string, bool, error) {
	return "", false, nil
}

type filesystemSourceRepository struct {
	service.SourceRootRepository
	root persistence.SourceRoot
}

func (f *filesystemSourceRepository) CreateSourceRoot(_ context.Context, root *persistence.SourceRoot) error {
	root.ID = uuid.New()
	f.root = *root
	return nil
}
func (f *filesystemSourceRepository) GetSourceRoot(_ context.Context, id uuid.UUID) (*persistence.SourceRoot, error) {
	if f.root.ID != id {
		return nil, errors.New("root not found")
	}
	root := f.root
	return &root, nil
}
func (f *filesystemSourceRepository) ListSourceRoots(context.Context) ([]persistence.SourceRoot, error) {
	if f.root.ID == uuid.Nil {
		return nil, nil
	}
	return []persistence.SourceRoot{f.root}, nil
}
func (f *filesystemSourceRepository) UpdateSourceRoot(_ context.Context, patch persistence.SourceRootPatch) error {
	if patch.ConfiguredPath != nil {
		f.root.ConfiguredPath = *patch.ConfiguredPath
	}
	return nil
}
func (f *filesystemSourceRepository) CountSourceLocations(context.Context, uuid.UUID) (int64, error) {
	return 0, nil
}
