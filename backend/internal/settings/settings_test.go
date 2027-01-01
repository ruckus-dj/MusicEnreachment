package settings_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

type synchronizedSettingsStore struct {
	mu sync.Mutex
	memoryStore
}

func (store *synchronizedSettingsStore) Get(ctx context.Context, key string) (string, bool, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.memoryStore.Get(ctx, key)
}

func (store *synchronizedSettingsStore) GetRuntimeSettingsValues(ctx context.Context) (settings.RuntimeSettingsValues, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.memoryStore.GetRuntimeSettingsValues(ctx)
}

func (store *synchronizedSettingsStore) SetMany(ctx context.Context, values map[string]string) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.memoryStore.SetMany(ctx, values)
}

func TestUpdateMusicBrainzProviderSettingsConcurrentPartialUpdates(t *testing.T) {
	store := &synchronizedSettingsStore{memoryStore: memoryStore{data: make(map[string]string)}}
	registry := settings.New(store, nil)
	throttle := true
	delay := 2.5
	var updates sync.WaitGroup
	updates.Add(2)
	go func() {
		defer updates.Done()
		if err := registry.UpdateMusicBrainzProviderSettings(context.Background(), &throttle, nil); err != nil {
			t.Errorf("update throttle: %v", err)
		}
	}()
	go func() {
		defer updates.Done()
		if err := registry.UpdateMusicBrainzProviderSettings(context.Background(), nil, &delay); err != nil {
			t.Errorf("update delay: %v", err)
		}
	}()
	updates.Wait()
	gotThrottle, gotDelay, err := registry.GetMusicBrainzProviderSettings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !gotThrottle || gotDelay != delay {
		t.Fatalf("settings = (%v, %v), want (%v, %v)", gotThrottle, gotDelay, true, delay)
	}
}

type memoryStore struct {
	data map[string]string
}

func (m *memoryStore) GetRuntimeSettingsValues(context.Context) (settings.RuntimeSettingsValues, error) {
	values := maps.Clone(m.data)
	credentials := settings.AcoustIDCredentials{
		ApplicationKey: values[settings.AcoustIDApplicationKey],
		UserKey:        values[settings.AcoustIDUserKey],
		Revision:       values[settings.AcoustIDConfigIdentityKey],
		Verified:       values[settings.AcoustIDKeysVerifiedKey] == "true",
	}
	_, hasGitHub := values[settings.GitHubTokenKey]
	delete(values, settings.AcoustIDApplicationKey)
	delete(values, settings.AcoustIDUserKey)
	delete(values, settings.AcoustIDKeysVerifiedKey)
	delete(values, settings.AcoustIDConfigIdentityKey)
	delete(values, settings.GitHubTokenKey)
	return settings.RuntimeSettingsValues{
		Values:                    values,
		HasAcoustIDApplicationKey: credentials.ApplicationKey != "",
		HasAcoustIDUserKey:        credentials.UserKey != "",
		AcoustIDKeysVerified:      credentials.Ready(),
		HasGitHubToken:            hasGitHub,
	}, nil
}

type recordingStore struct {
	*memoryStore
	setManyCalls int
}

func (store *recordingStore) SetMany(ctx context.Context, values map[string]string) error {
	store.setManyCalls++
	return store.memoryStore.SetMany(ctx, values)
}

func (store *recordingStore) UpdateRuntime(ctx context.Context, _, _ string, values map[string]string) error {
	return store.SetMany(ctx, values)
}

func (m *memoryStore) Get(_ context.Context, key string) (string, bool, error) {
	value, ok := m.data[key]
	return value, ok, nil
}

func (m *memoryStore) Set(_ context.Context, key, value string) error {
	m.data[key] = value
	return nil
}

func (m *memoryStore) SetMany(_ context.Context, values map[string]string) error {
	for key, value := range values {
		m.data[key] = value
	}
	return nil
}

func (m *memoryStore) SetIfAbsent(_ context.Context, key, value string) (string, error) {
	if existing, ok := m.data[key]; ok {
		return existing, nil
	}
	m.data[key] = value
	return value, nil
}

func (m *memoryStore) InitializePlatform(_ context.Context, goos, goarch string) (string, string, bool, error) {
	persistedOS, hasOS := m.data[settings.PlatformGOOSKey]
	persistedArch, hasArch := m.data[settings.PlatformGOARCHKey]
	if hasOS != hasArch {
		return persistedOS, persistedArch, false, nil
	}
	if !hasOS {
		m.data[settings.PlatformGOOSKey] = goos
		m.data[settings.PlatformGOARCHKey] = goarch
		return goos, goarch, true, nil
	}
	return persistedOS, persistedArch, true, nil
}

func TestMusicBrainzSelfHostedThrottleSettingsDefaultAndValidation(t *testing.T) {
	ctx := context.Background()
	store := &memoryStore{data: make(map[string]string)}
	registry := settings.New(store, nil)
	enabled, delay, err := registry.GetMusicBrainzProviderSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if enabled || delay != 0.5 {
		t.Fatalf("defaults = (%t, %v), want (false, 0.5)", enabled, delay)
	}
	throttle := true
	for _, value := range []float64{0, 0.125, 60} {
		if err := registry.UpdateMusicBrainzProviderSettings(ctx, &throttle, &value); err != nil {
			t.Fatalf("save valid delay %v: %v", value, err)
		}
		gotEnabled, gotDelay, err := registry.GetMusicBrainzProviderSettings(ctx)
		if err != nil || !gotEnabled || gotDelay != value {
			t.Fatalf("read delay %v = (%t, %v, %v)", value, gotEnabled, gotDelay, err)
		}
	}
	throttle = false
	for _, value := range []float64{-0.01, 60.01, math.NaN(), math.Inf(1)} {
		if err := registry.UpdateMusicBrainzProviderSettings(ctx, &throttle, &value); err == nil {
			t.Errorf("accepted invalid delay %v", value)
		}
		gotEnabled, gotDelay, err := registry.GetMusicBrainzProviderSettings(ctx)
		if err != nil || !gotEnabled || gotDelay != 60 {
			t.Fatalf("invalid delay partially updated settings: enabled=%t delay=%v err=%v", gotEnabled, gotDelay, err)
		}
	}
}

func TestMusicBrainzSelfHostedConcurrency(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		stored string
		want   int
	}{
		{name: "default", want: 4},
		{name: "minimum", stored: "1", want: 1},
		{name: "maximum", stored: "32", want: 32},
		{name: "invalid number", stored: "four"},
		{name: "below minimum", stored: "0"},
		{name: "above maximum", stored: "33"},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := newMemoryStore()
			if test.stored != "" {
				store.data[settings.MusicBrainzSelfHostedConcurrencyKey] = test.stored
			}
			got, err := settings.New(store, nil).GetMusicBrainzSelfHostedConcurrency(t.Context())
			if got != test.want || (err != nil) != (test.want == 0) {
				t.Fatalf("concurrency = %d, %v; want %d", got, err, test.want)
			}
		})
	}
}

func newMemoryStore() *memoryStore {
	return &memoryStore{data: make(map[string]string)}
}

func TestAcoustIDCredentialsReadinessAndJSON(t *testing.T) {
	c := settings.AcoustIDCredentials{ApplicationKey: "client-secret", UserKey: "user-secret", Revision: "revision", Verified: true}
	if !c.Ready() {
		t.Fatal("verified pair with a revision must be ready")
	}
	data, err := json.Marshal(c)
	if err != nil || strings.Contains(string(data), "secret") {
		t.Fatal("credentials must serialize without either key")
	}
	for _, incomplete := range []settings.AcoustIDCredentials{
		{ApplicationKey: c.ApplicationKey, UserKey: c.UserKey, Revision: c.Revision},
		{ApplicationKey: c.ApplicationKey, UserKey: c.UserKey, Verified: true},
		{ApplicationKey: c.ApplicationKey, Revision: c.Revision, Verified: true},
		{UserKey: c.UserKey, Revision: c.Revision, Verified: true},
	} {
		if incomplete.Ready() {
			t.Fatal("incomplete credentials reported as ready")
		}
	}
}

func TestAcoustIDCredentialRequiresAtomicStorage(t *testing.T) {
	ctx := context.Background()
	store := newMemoryStore()
	store.data[settings.AcoustIDApplicationKey] = "existing-secret"
	registry := settings.New(store, nil)
	if err := registry.SaveAcoustIDCredentials(ctx, "", "replacement-secret", "user-secret"); err == nil {
		t.Fatal("credential write accepted storage without atomic revision support")
	}
	if err := registry.DeleteAcoustIDApplicationKey(ctx); err == nil {
		t.Fatal("credential deletion accepted storage without atomic revision support")
	}
	if store.data[settings.AcoustIDApplicationKey] != "existing-secret" {
		t.Fatal("unsupported credential storage was mutated")
	}
	if err := registry.DeleteAcoustIDUserKey(ctx); err == nil {
		t.Fatal("user key deletion accepted storage without atomic revision support")
	}
	if got, err := registry.ReadAcoustIDCredentials(ctx); err == nil || got != (settings.AcoustIDCredentials{}) {
		t.Fatal("unsupported credential storage returned credential data")
	}
}

func TestPlatformInitializationIsAtomic(t *testing.T) {
	store := newMemoryStore()
	registry := settings.New(store, nil)
	ctx := context.Background()

	current := settings.Platform{GOOS: "linux", GOARCH: "amd64"}
	state, err := registry.InitializePlatform(ctx, current)
	if err != nil || state.Diagnostic {
		t.Fatalf("initialize platform: %v, diagnostic=%v", err, state.Diagnostic)
	}

	// Second initialization with different platform should return diagnostic
	different := settings.Platform{GOOS: "darwin", GOARCH: "arm64"}
	state, err = registry.InitializePlatform(ctx, different)
	if err != nil || !state.Diagnostic || state.Platform != current {
		t.Fatalf("platform mismatch: got diagnostic=%v, platform=%v; want diagnostic=true, platform=linux/amd64", state.Diagnostic, state.Platform)
	}
}

func TestSourceFileConcurrencyDefaultAndValidation(t *testing.T) {
	ctx := context.Background()
	store := newMemoryStore()
	registry := settings.New(store, nil)

	concurrency, err := registry.GetSourceFileConcurrency(ctx)
	if err != nil || concurrency != 4 {
		t.Fatalf("default concurrency = %d, %v; want 4", concurrency, err)
	}
	if err := registry.SetSourceFileConcurrency(ctx, 7); err != nil {
		t.Fatalf("set concurrency: %v", err)
	}
	concurrency, err = registry.GetSourceFileConcurrency(ctx)
	if err != nil || concurrency != 7 {
		t.Fatalf("stored concurrency = %d, %v; want 7", concurrency, err)
	}
	if err := registry.SetSourceFileConcurrency(ctx, 0); err == nil {
		t.Fatal("accepted non-positive concurrency")
	}
}

func TestSourceFileConcurrencyObserverRunsAfterCommitForBothUpdatePaths(t *testing.T) {
	ctx := context.Background()
	store := newMemoryStore()
	registry := settings.New(store, nil)
	wakeups := 0
	registry.WithConcurrencyObserver(func(applied int) {
		wakeups++
		value, err := registry.GetSourceFileConcurrency(ctx)
		if err != nil || value != 6 || applied != value {
			t.Errorf("observer applied %d, saw concurrency %d, %v; want committed value 6", applied, value, err)
		}
	})

	concurrency := 6
	if err := registry.UpdateRuntime(ctx, settings.RuntimeUpdate{SourceFileConcurrency: &concurrency}); err != nil {
		t.Fatalf("update runtime: %v", err)
	}
	if wakeups != 1 {
		t.Fatalf("runtime update wakeups = %d, want 1", wakeups)
	}
	if err := registry.SetSourceFileConcurrency(ctx, concurrency); err != nil {
		t.Fatalf("set concurrency: %v", err)
	}
	if wakeups != 2 {
		t.Fatalf("setter wakeups = %d, want 2", wakeups)
	}
}

func TestLoadSourceFileConcurrencyClampsUnboundedSavedValue(t *testing.T) {
	t.Parallel()

	store := newMemoryStore()
	store.data[settings.SourceFileConcurrencyKey] = "64"
	registry := settings.New(store, nil)
	limit, clamped, err := registry.LoadSourceFileConcurrency(t.Context())
	if err != nil || limit != settings.MaxBackgroundWorkers || !clamped {
		t.Fatalf("loaded limit = %d, clamped = %t, err = %v", limit, clamped, err)
	}
	saved, err := registry.GetSourceFileConcurrency(t.Context())
	if err != nil || saved != limit {
		t.Fatalf("saved limit = %d, err = %v; want %d", saved, err, limit)
	}
}

func TestUnsupportedPlatformReturnsImmediate(t *testing.T) {
	store := newMemoryStore()
	registry := settings.New(store, nil)
	ctx := context.Background()

	unsupported := settings.Platform{GOOS: "windows", GOARCH: "arm64"}
	state, err := registry.InitializePlatform(ctx, unsupported)
	if err != nil || !state.Diagnostic || state.Reason != "unsupported platform" {
		t.Fatalf("unsupported platform: got diagnostic=%v, reason=%q; want diagnostic=true", state.Diagnostic, state.Reason)
	}

	// Should not persist unsupported platform
	if _, exists, _ := store.Get(ctx, settings.PlatformGOOSKey); exists {
		t.Fatal("unsupported platform was persisted")
	}
}

// testAbsolutePath builds a host-absolute path so overlap semantics can be
// exercised identically on Windows (drive or UNC volume) and Unix (root).
func testAbsolutePath(parts ...string) string {
	root := string(filepath.Separator)
	if volume := filepath.VolumeName(os.TempDir()); volume != "" {
		root = volume + string(filepath.Separator)
	}
	return filepath.Join(append([]string{root}, parts...)...)
}

func TestPathOverlapDetection(t *testing.T) {
	tools := testAbsolutePath("var", "lib", "tools")
	tests := []struct {
		name     string
		first    string
		second   string
		overlaps bool
	}{
		{"identical", tools, testAbsolutePath("var", "lib", "tools"), true},
		{"root contains descendant", testAbsolutePath(), testAbsolutePath("var", "lib"), true},
		{"descendant contained by root", testAbsolutePath("var", "lib"), testAbsolutePath(), true},
		{"first contains second", testAbsolutePath("var", "lib"), tools, true},
		{"second contains first", tools, testAbsolutePath("var", "lib"), true},
		{"siblings", tools, testAbsolutePath("var", "lib", "output"), false},
		{"disjoint trees", testAbsolutePath("opt", "tools"), testAbsolutePath("var", "output"), false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := settings.PathsOverlap(tt.first, tt.second); got != tt.overlaps {
				t.Errorf("PathsOverlap(%q, %q) = %v; want %v", tt.first, tt.second, got, tt.overlaps)
			}
		})
	}
}

func TestOutputDirectoryProbesFilesystemSemantics(t *testing.T) {
	tempDir := t.TempDir()
	outputPath := filepath.Join(tempDir, "output")

	store := newMemoryStore()
	registry := settings.New(store, nil)
	ctx := context.Background()

	if err := registry.SetOutputDirectory(ctx, outputPath, ""); err != nil {
		t.Fatalf("set output directory: %v", err)
	}

	runtimeSettings, err := registry.ReadRuntimeSettings(ctx)
	if err != nil {
		t.Fatalf("read runtime settings: %v", err)
	}
	if runtimeSettings.OutputCaseSensitive == nil {
		t.Fatal("output filesystem case sensitivity was not probed")
	}

	// Verify probed values are reasonable
	if runtimeSettings.OutputUnicodeNormalization != "none" && runtimeSettings.OutputUnicodeNormalization != "nfc" && runtimeSettings.OutputUnicodeNormalization != "nfd" {
		t.Errorf("unexpected unicode normalization: %q", runtimeSettings.OutputUnicodeNormalization)
	}
}

func TestWorkDirectoryIsIndependentFromOutputDirectory(t *testing.T) {
	ctx := context.Background()
	registry := settings.New(&recordingStore{memoryStore: newMemoryStore()}, nil)
	outputPath := filepath.Join(t.TempDir(), "output")
	workPath := filepath.Join(t.TempDir(), "work")
	normalizedOutputPath, err := settings.NormalizePath(outputPath)
	if err != nil {
		t.Fatal(err)
	}
	normalizedWorkPath, err := settings.NormalizePath(workPath)
	if err != nil {
		t.Fatal(err)
	}

	if err := registry.SetOutputDirectory(ctx, outputPath, ""); err != nil {
		t.Fatalf("set output directory: %v", err)
	}
	expectedToolsPath := ""
	if err := registry.UpdateRuntime(ctx, settings.RuntimeUpdate{
		WorkDirectory:           &workPath,
		ExpectedToolsDirectory:  &expectedToolsPath,
		ExpectedOutputDirectory: &normalizedOutputPath,
	}); err != nil {
		t.Fatalf("set work directory: %v", err)
	}

	gotWork, configured, err := registry.GetWorkDirectory(ctx)
	if err != nil || !configured || gotWork != normalizedWorkPath {
		t.Fatalf("GetWorkDirectory() = %q, %v, %v; want %q, true, nil", gotWork, configured, err, normalizedWorkPath)
	}
	gotOutput, configured, err := registry.GetOutputDirectory(ctx)
	if err != nil || !configured || gotOutput != normalizedOutputPath {
		t.Fatalf("GetOutputDirectory() = %q, %v, %v; want %q, true, nil", gotOutput, configured, err, normalizedOutputPath)
	}
}

func TestProbeFilesystemCleansUp(t *testing.T) {
	tempDir := t.TempDir()
	if _, err := settings.ProbeFilesystemSemantics(tempDir); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(tempDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("successful probe left artifacts: %v", entries)
	}

	// A regular file standing in for a directory fails on every platform;
	// POSIX permission bits do not restrict writes on Windows.
	blocker := filepath.Join(tempDir, "not-a-directory")
	if err := os.WriteFile(blocker, []byte("blocker"), 0o644); err != nil {
		t.Fatal(err)
	}

	targetPath := filepath.Join(blocker, "probe-target")
	_, err = settings.ProbeFilesystemSemantics(targetPath)
	if err == nil {
		t.Fatal("expected error for a non-directory parent, got nil")
	}

	entries, err = os.ReadDir(tempDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".melotrove-") {
			t.Errorf("probe file leaked: %s", entry.Name())
		}
	}
}

func TestToolsAndOutputDirectoriesCannotOverlap(t *testing.T) {
	tempDir := t.TempDir()
	toolsPath := filepath.Join(tempDir, "tools")
	outputPath := filepath.Join(tempDir, "tools", "nested")

	store := newMemoryStore()
	registry := settings.New(store, nil)
	ctx := context.Background()

	if err := os.MkdirAll(toolsPath, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := registry.SetToolsDirectory(ctx, toolsPath, ""); err != nil {
		t.Fatalf("set tools directory: %v", err)
	}

	if err := registry.SetOutputDirectory(ctx, outputPath, toolsPath); err == nil {
		t.Fatal("expected overlap error, got nil")
	}
}

func TestMusicBrainzConfigValidation(t *testing.T) {
	store := newMemoryStore()
	registry := settings.New(store, nil)
	ctx := context.Background()

	// Public mode ignores base URL
	if err := registry.SetMusicBrainzConfig(ctx, "public", ""); err != nil {
		t.Fatalf("set public mode: %v", err)
	}

	config, err := registry.GetMusicBrainzConfig(ctx)
	if err != nil || config.Mode != "public" || config.BaseURL != "" {
		t.Fatalf("public config: %+v, %v", config, err)
	}

	// Self-hosted requires valid HTTP(S) URL
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", "invalid-url"); err == nil {
		t.Fatal("accepted invalid self-hosted URL")
	}
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", "https://mb.example.com/ws/2"); err == nil {
		t.Fatal("accepted API path in self-hosted website URL")
	}
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", "https://mb.example.com/music/ws/2/"); err == nil {
		t.Fatal("accepted API path in self-hosted website path prefix")
	}
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", "https://mb.example.com/ws/2/legacy"); err == nil {
		t.Fatal("accepted API segment inside self-hosted website path")
	}
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", "https://mb.example.com?"); err == nil {
		t.Fatal("accepted empty query in self-hosted website URL")
	}
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", "https://mb.example.com/#"); err == nil {
		t.Fatal("accepted empty fragment in self-hosted website URL")
	}

	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", "https://mb.example.com/musicbrainz"); err != nil {
		t.Fatalf("set self-hosted mode: %v", err)
	}

	config, err = registry.GetMusicBrainzConfig(ctx)
	if err != nil || config.Mode != "self-hosted" || config.BaseURL != "https://mb.example.com/musicbrainz" {
		t.Fatalf("self-hosted config: %+v, %v", config, err)
	}
}

func TestMusicBrainzConfigReadsLegacyAPIPathForCorrection(t *testing.T) {
	store := newMemoryStore()
	store.data[settings.MusicBrainzModeKey] = "self-hosted"
	store.data[settings.MusicBrainzBaseURLKey] = "https://mb.example.com/ws/2"
	store.data[settings.MusicBrainzConfigIdentityKey] = uuid.NewString()
	registry := settings.New(store, nil)

	config, err := registry.GetMusicBrainzConfig(context.Background())
	if err != nil {
		t.Fatalf("legacy saved value was unreadable: %v", err)
	}
	if config.BaseURL != "https://mb.example.com/ws/2" {
		t.Fatalf("legacy saved value = %q, want it exposed for correction", config.BaseURL)
	}
	runtimeSettings, err := registry.ReadRuntimeSettings(context.Background())
	if err != nil {
		t.Fatalf("legacy saved value broke the runtime settings snapshot: %v", err)
	}
	if runtimeSettings.MusicBrainzBaseURL != "https://mb.example.com/ws/2" {
		t.Fatalf("runtime snapshot value = %q, want the saved value exposed for correction", runtimeSettings.MusicBrainzBaseURL)
	}
}

func TestMusicBrainzVerificationIsInvalidatedOnConfigChange(t *testing.T) {
	store := newMemoryStore()
	registry := settings.New(store, nil)
	ctx := context.Background()

	if err := registry.SetMusicBrainzConfig(ctx, "public", ""); err != nil {
		t.Fatal(err)
	}

	if err := registry.MarkMusicBrainzVerified(ctx); err != nil {
		t.Fatal(err)
	}

	config, err := registry.GetMusicBrainzConfig(ctx)
	if err != nil || config.VerifiedAt == nil {
		t.Fatalf("verification not recorded: %+v, %v", config, err)
	}

	// Changing config clears verification
	if err := registry.SetMusicBrainzConfig(ctx, "self-hosted", "https://mb.example.com"); err != nil {
		t.Fatal(err)
	}

	config, err = registry.GetMusicBrainzConfig(ctx)
	if err != nil || config.VerifiedAt != nil {
		t.Fatalf("verification not cleared: %+v, %v", config, err)
	}
}

func TestPublicationFormatValidation(t *testing.T) {
	store := newMemoryStore()
	registry := settings.New(store, nil)
	ctx := context.Background()

	if err := registry.UpdateRuntime(ctx, settings.RuntimeUpdate{PublicationFormat: pointer("invalid")}); err == nil {
		t.Fatal("accepted invalid format")
	}

	for _, format := range []string{"source", "mka", "m4a"} {
		if err := registry.UpdateRuntime(ctx, settings.RuntimeUpdate{PublicationFormat: &format}); err != nil {
			t.Fatalf("set format %q: %v", format, err)
		}

		got, exists, err := registry.GetPublicationFormat(ctx)
		if err != nil || !exists || got != format {
			t.Fatalf("get format: %q, %v, %v; want %q", got, exists, err, format)
		}
	}
}

func TestPublicationSettingsDefaultAndRoundTrip(t *testing.T) {
	store := newMemoryStore()
	registry := settings.New(store, nil)
	ctx := context.Background()

	runtimeSettings, err := registry.ReadRuntimeSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if runtimeSettings.PublicationPathTemplate != publication.DefaultTemplate {
		t.Fatalf("default publication path template = %q; want %q", runtimeSettings.PublicationPathTemplate, publication.DefaultTemplate)
	}
	if runtimeSettings.PublicationRemoveSources {
		t.Fatalf("default publication source removal = %v; want false", runtimeSettings.PublicationRemoveSources)
	}

	customTemplate := `{ALBUM_NAME}/{TRACK_NAME}.{EXT}`
	removeSources := true
	if err := registry.UpdateRuntime(ctx, settings.RuntimeUpdate{
		PublicationPathTemplate:  &customTemplate,
		PublicationRemoveSources: &removeSources,
	}); err != nil {
		t.Fatal(err)
	}
	runtimeSettings, err = registry.ReadRuntimeSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if runtimeSettings.PublicationPathTemplate != customTemplate {
		t.Fatalf("saved publication path template = %q; want %q", runtimeSettings.PublicationPathTemplate, customTemplate)
	}
	if !runtimeSettings.PublicationRemoveSources {
		t.Fatalf("saved publication source removal = %v; want true", runtimeSettings.PublicationRemoveSources)
	}
}

func TestPublicationPathTemplateRejectsInvalidSyntaxBeforeWrite(t *testing.T) {
	store := &recordingStore{memoryStore: newMemoryStore()}
	registry := settings.New(store, nil)
	invalid := `{TRACK_NAME`
	if err := registry.UpdateRuntime(context.Background(), settings.RuntimeUpdate{PublicationPathTemplate: &invalid}); err == nil {
		t.Fatal("accepted invalid publication path template")
	}
	if store.setManyCalls != 0 {
		t.Fatalf("invalid template caused %d writes", store.setManyCalls)
	}
}

func TestUpdateRuntimePublicationRemoveSourcesPersistsUnlessExplicitlyChanged(t *testing.T) {
	store := &recordingStore{memoryStore: newMemoryStore()}
	registry := settings.New(store, nil)
	ctx := context.Background()

	removeSources := true
	if err := registry.UpdateRuntime(ctx, settings.RuntimeUpdate{PublicationRemoveSources: &removeSources}); err != nil {
		t.Fatalf("enable source removal: %v", err)
	}
	if stored := store.data[settings.PublicationRemoveSourcesKey]; stored != "true" {
		t.Fatalf("stored source removal = %q, want true", stored)
	}

	format := "m4a"
	if err := registry.UpdateRuntime(ctx, settings.RuntimeUpdate{PublicationFormat: &format}); err != nil {
		t.Fatalf("update publication format: %v", err)
	}
	gotRuntime, err := registry.ReadRuntimeSettings(ctx)
	if err != nil || !gotRuntime.PublicationRemoveSources {
		t.Fatalf("omitted source removal = %v, %v; want true preserved", gotRuntime.PublicationRemoveSources, err)
	}

	removeSources = false
	if err := registry.UpdateRuntime(ctx, settings.RuntimeUpdate{PublicationRemoveSources: &removeSources}); err != nil {
		t.Fatalf("disable source removal: %v", err)
	}
	gotRuntime, err = registry.ReadRuntimeSettings(ctx)
	if err != nil || gotRuntime.PublicationRemoveSources {
		t.Fatalf("explicitly disabled source removal = %v, %v; want false", gotRuntime.PublicationRemoveSources, err)
	}
}

func TestUpdateRuntimeUnknownTemplateTokenRejectsEveryValueInTheUpdate(t *testing.T) {
	store := &recordingStore{memoryStore: newMemoryStore()}
	store.data[settings.PublicationFormatKey] = "source"
	store.data[settings.PublicationRemoveSourcesKey] = "false"
	registry := settings.New(store, nil)

	unknown := `{UNKNOWN_TOKEN}`
	format := "m4a"
	removeSources := true
	err := registry.UpdateRuntime(context.Background(), settings.RuntimeUpdate{
		PublicationPathTemplate:  &unknown,
		PublicationFormat:        &format,
		PublicationRemoveSources: &removeSources,
	})
	if err == nil {
		t.Fatal("accepted a template with an unknown token")
	}
	if store.setManyCalls != 0 {
		t.Fatalf("rejected update caused %d writes", store.setManyCalls)
	}
	if store.data[settings.PublicationFormatKey] != "source" || store.data[settings.PublicationRemoveSourcesKey] != "false" {
		t.Fatalf("rejected update changed settings: %v", store.data)
	}
	if _, exists := store.data[settings.PublicationPathTemplateKey]; exists {
		t.Fatalf("rejected template was stored: %v", store.data)
	}
}

func TestUpdateRuntimeValidatesEveryFieldBeforeWriting(t *testing.T) {
	for _, test := range []struct {
		name   string
		update settings.RuntimeUpdate
	}{
		{"relative tools path", settings.RuntimeUpdate{ToolsDirectory: pointer("relative"), PublicationFormat: pointer("mka")}},
		{"whitespace tools path", settings.RuntimeUpdate{ToolsDirectory: pointer("   ")}},
		{"relative output path", settings.RuntimeUpdate{OutputDirectory: pointer("relative"), PublicationFormat: pointer("mka")}},
		{"invalid Unicode semantics", settings.RuntimeUpdate{ToolsDirectory: pointer("/tools"), OutputUnicodeNormalization: pointer("invalid")}},
		{"invalid format", settings.RuntimeUpdate{ToolsDirectory: pointer("/tools"), PublicationFormat: pointer("invalid")}},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := &recordingStore{memoryStore: newMemoryStore()}
			store.data[settings.PublicationFormatKey] = "source"
			err := settings.New(store, nil).UpdateRuntime(context.Background(), test.update)
			if err == nil || store.setManyCalls != 0 || store.data[settings.PublicationFormatKey] != "source" {
				t.Fatalf("invalid update: err=%v, writes=%d, settings=%v", err, store.setManyCalls, store.data)
			}
		})
	}
}

func TestUpdateRuntimeWritesSuppliedFieldsTogetherAndLeavesNilFields(t *testing.T) {
	store := &recordingStore{memoryStore: newMemoryStore()}
	registry := settings.New(store, nil)
	tools := filepath.Join(t.TempDir(), "tools")
	output := filepath.Join(t.TempDir(), "output")
	canonicalTools, err := settings.NormalizePath(tools)
	if err != nil {
		t.Fatal(err)
	}
	canonicalOutput, err := settings.NormalizePath(output)
	if err != nil {
		t.Fatal(err)
	}
	caseSensitive := false
	unicodeNormalization := "none"
	format := "mka"
	uncleanTools := tools + "/../tools"
	uncleanOutput := output + "/../output"
	err = registry.UpdateRuntime(context.Background(), settings.RuntimeUpdate{
		ToolsDirectory: &uncleanTools, OutputDirectory: &uncleanOutput,
		ExpectedToolsDirectory: pointer(""), ExpectedOutputDirectory: pointer(""),
		OutputCaseSensitive: &caseSensitive, OutputUnicodeNormalization: &unicodeNormalization,
		PublicationFormat: &format,
	})
	if err != nil || store.setManyCalls != 1 {
		t.Fatalf("update runtime: err=%v, SetMany calls=%d", err, store.setManyCalls)
	}
	for key, want := range map[string]string{
		settings.ToolsDirectoryKey: canonicalTools, settings.OutputDirectoryKey: canonicalOutput,
		settings.OutputCaseSensitiveKey: "false", settings.OutputUnicodeNormalizationKey: "none",
		settings.PublicationFormatKey: "mka",
	} {
		if got := store.data[key]; got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	format = "source"
	if err := registry.UpdateRuntime(context.Background(), settings.RuntimeUpdate{PublicationFormat: &format}); err != nil {
		t.Fatal(err)
	}
	if store.setManyCalls != 2 || store.data[settings.OutputDirectoryKey] != canonicalOutput || store.data[settings.PublicationFormatKey] != "source" {
		t.Fatalf("nil fields were changed: calls=%d, settings=%v", store.setManyCalls, store.data)
	}
	if err := registry.UpdateRuntime(context.Background(), settings.RuntimeUpdate{}); err != nil || store.setManyCalls != 2 {
		t.Fatalf("empty update wrote settings: err=%v, calls=%d", err, store.setManyCalls)
	}
}

func pointer[T any](value T) *T { return &value }

func TestLRCLIBEnabledDefaultsToTrue(t *testing.T) {
	planningDefaults, err := settings.ParsePublicationPlanningValues(map[string]string{})
	if err != nil || !planningDefaults.LRCLIBEnabled || planningDefaults.LyricsMode != "any" {
		t.Fatalf("planning defaults: enabled=%v mode=%q err=%v", planningDefaults.LRCLIBEnabled, planningDefaults.LyricsMode, err)
	}
	planningDisabled, err := settings.ParsePublicationPlanningValues(map[string]string{settings.LRCLIBEnabledKey: "false"})
	if err != nil || planningDisabled.LRCLIBEnabled {
		t.Fatalf("planning LRCLIB disabled: %v, %v; want false, nil", planningDisabled.LRCLIBEnabled, err)
	}

	store := newMemoryStore()
	registry := settings.New(store, nil)
	ctx := context.Background()

	runtime, err := registry.ReadRuntimeSettings(ctx)
	if err != nil || !runtime.LRCLIBEnabled || runtime.LyricsMode != "any" {
		t.Fatalf("runtime defaults: enabled=%v mode=%q err=%v", runtime.LRCLIBEnabled, runtime.LyricsMode, err)
	}
	policy, err := registry.GetMediaPolicy(ctx)
	if err != nil || len(policy.Lyrics) != 1 || policy.Lyrics[0] != "lrclib" {
		t.Fatalf("default lyrics providers: %v, %v", policy.Lyrics, err)
	}
}

func TestCompleteSetupPreservesOriginalTimestamp(t *testing.T) {
	store := newMemoryStore()
	now := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	registry := settings.NewRegistryWithClock(store, func() time.Time { return now })
	ctx := context.Background()

	if err := registry.CompleteSetup(ctx); err != nil {
		t.Fatal(err)
	}
	first, _, err := store.Get(ctx, settings.SetupCompletedAtKey)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Hour)
	if err := registry.CompleteSetup(ctx); err != nil {
		t.Fatal(err)
	}
	second, _, err := store.Get(ctx, settings.SetupCompletedAtKey)
	if err != nil {
		t.Fatal(err)
	}
	if second != first {
		t.Fatalf("completion timestamp changed from %q to %q", first, second)
	}
}

func TestSetLogLevelAppliesToTheInjectedLevelVarWithoutRestart(t *testing.T) {
	ctx := context.Background()
	level := new(slog.LevelVar)
	level.Set(slog.LevelInfo)
	store := newMemoryStore()
	registry := settings.New(store, level)
	// The logger is built before the level changes: it must follow the LevelVar
	// without being rebuilt or the process restarted.
	logger := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: level}))

	if err := registry.SetLogLevel(ctx, "error"); err != nil {
		t.Fatalf("set error level: %v", err)
	}
	if level.Level() != slog.LevelError {
		t.Fatalf("runtime level = %v, want error without a restart", level.Level())
	}
	if logger.Enabled(ctx, slog.LevelInfo) {
		t.Fatal("informational logging stayed enabled after switching the runtime level to error")
	}
	if value, exists, err := store.Get(ctx, settings.LogLevelKey); err != nil || !exists || value != "error" {
		t.Fatalf("stored level = %q, exists=%t, err=%v", value, exists, err)
	}

	if err := registry.SetLogLevel(ctx, "debug"); err != nil {
		t.Fatalf("set debug level: %v", err)
	}
	if !logger.Enabled(ctx, slog.LevelDebug) {
		t.Fatal("debug logging stayed disabled after switching the runtime level to debug")
	}

	if err := registry.SetLogLevel(ctx, "verbose"); err == nil {
		t.Fatal("invalid log level was accepted")
	}
	if level.Level() != slog.LevelDebug {
		t.Fatalf("rejected level changed the runtime level to %v", level.Level())
	}
}
