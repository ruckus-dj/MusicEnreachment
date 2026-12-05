// Package settings owns typed runtime settings and instance platform policy.
package settings

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
)

// ErrSettingsConflict reports that a browser's expected saved value is stale.
var ErrSettingsConflict = errors.New("settings conflict")

// ErrSetupGenreCatalogNotReady reports that Setup cannot complete until a
// complete genre catalog is published for the exact verified MusicBrainz
// configuration. It lives in this package so persistence can return it without
// importing the service layer.
var ErrSetupGenreCatalogNotReady = errors.New("genre catalog is not ready for the current MusicBrainz configuration")

const (
	PlatformGOOSKey                     = "instance.goos"
	PlatformGOARCHKey                   = "instance.goarch"
	ToolsDirectoryKey                   = "tools_directory"
	OutputDirectoryKey                  = "output_directory"
	WorkDirectoryKey                    = "work_directory"
	OutputCaseSensitiveKey              = "output_case_sensitive"
	OutputUnicodeNormalizationKey       = "output_unicode_normalization"
	PublicationFormatKey                = "publication_format"
	PublicationPathTemplateKey          = "publication_path_template"
	PublicationRemoveSourcesKey         = "publication_remove_sources"
	PublicationAutoCompleteAlbumsKey    = "publication_auto_complete_albums"
	MusicBrainzModeKey                  = "musicbrainz_mode"
	MusicBrainzBaseURLKey               = "musicbrainz_base_url"
	MusicBrainzConfigIdentityKey        = "musicbrainz_config_identity"
	MusicBrainzBasicAuthUsernameKey     = "musicbrainz_basic_auth_username"
	MusicBrainzBasicAuthPasswordKey     = "musicbrainz_basic_auth_password"
	MusicBrainzVerifiedAtKey            = "musicbrainz_verified_at"
	LRCLIBEnabledKey                    = "lrclib_enabled"
	SHA256EnabledKey                    = "sha256_enabled"
	MatchingPairThresholdKey            = "matching_pair_threshold"
	LogLevelKey                         = "log_level"
	ActiveFFmpegInstallationKey         = "active_ffmpeg_installation_id"
	ActiveFPCalcInstallationKey         = "active_fpcalc_installation_id"
	SetupCompletedAtKey                 = "setup_completed_at"
	SourceFileConcurrencyKey            = "source_file_concurrency"
	AcoustIDApplicationKey              = "acoustid_application_key"
	AcoustIDApplicationKeyVerifiedKey   = "acoustid_application_key_verified"
	GitHubTokenKey                      = "github_token"
	MusicBrainzSelfHostedThrottleKey    = "musicbrainz_self_hosted_throttle"
	MusicBrainzSelfHostedDelayKey       = "musicbrainz_self_hosted_delay_seconds"
	MusicBrainzSelfHostedConcurrencyKey = "musicbrainz_self_hosted_concurrency"
	MusicBrainzMetadataTTLHoursKey      = "musicbrainz_metadata_ttl_hours"
)

const (
	DefaultMusicBrainzMetadataTTLHours = 336
	MinMusicBrainzMetadataTTLHours     = 24
	MaxMusicBrainzMetadataTTLHours     = 2_562_047
)

type Store interface {
	Get(context.Context, string) (string, bool, error)
	Set(context.Context, string, string) error
	SetMany(context.Context, map[string]string) error
	SetIfAbsent(context.Context, string, string) (string, error)
	InitializePlatform(context.Context, string, string) (string, string, bool, error)
}

type SetupCompletionStore interface {
	CompleteSetupOnce(context.Context, string) error
}

type verifiedSetupCompletionStore interface {
	CompleteSetupIfCurrent(context.Context, map[string]string, string) error
}

type setupMusicBrainzConfigStore interface {
	SetSetupMusicBrainzConfig(context.Context, string, string, string) (string, error)
}

type musicBrainzVerificationStore interface {
	SetMusicBrainzVerifiedIfCurrent(context.Context, string, string, string, string) (bool, error)
}

type musicBrainzConfigSnapshotStore interface {
	GetMusicBrainzConfigValues(context.Context) (map[string]string, error)
}

type conditionalMusicBrainzSettingsStore interface {
	UpdateMusicBrainzSettingsIfCurrent(context.Context, MusicBrainzSettingsExpected, *string, *string, *bool, *float64) error
}

type musicBrainzBasicAuthStore interface {
	ReadMusicBrainzBasicAuth(context.Context, MusicBrainzConfig) (musicbrainz.BasicAuth, error)
	SetSetupMusicBrainzConfigWithAuth(context.Context, string, string, string, *MusicBrainzBasicAuthEdit, *string) (string, error)
	UpdateMusicBrainzSettingsWithAuth(context.Context, MusicBrainzSettingsExpected, *string, *string, *bool, *float64, *MusicBrainzBasicAuthEdit) error
}

type musicBrainzSettingsIdentityStore interface {
	UpdateMusicBrainzSettingsWithIdentity(context.Context, MusicBrainzSettingsExpected, *string, *string, *bool, *float64, *MusicBrainzBasicAuthEdit) (string, error)
}

type publicationPlanningSnapshotStore interface {
	GetPublicationPlanningValues(context.Context) (map[string]string, error)
}

type runtimeSettingsSnapshotStore interface {
	GetRuntimeSettingsValues(context.Context) (RuntimeSettingsValues, error)
}

type runtimeUpdateStore interface {
	UpdateRuntime(context.Context, string, string, map[string]string) error
}

type conditionalRuntimeUpdateStore interface {
	UpdateRuntimeIfCurrent(context.Context, string, string, RuntimeSettingsExpected, map[string]string) error
}

type acoustIDCredentialStore interface {
	SetOrDeleteAcoustIDCredential(context.Context, *string, bool) error
	ReadAcoustIDCredential(context.Context) (string, bool, string, error)
}

type Platform struct{ GOOS, GOARCH string }

func (p Platform) Supported() bool {
	return (p.GOOS == "linux" || p.GOOS == "darwin") && (p.GOARCH == "amd64" || p.GOARCH == "arm64") || p.GOOS == "windows" && p.GOARCH == "amd64"
}

type PlatformState struct {
	Platform   Platform
	Diagnostic bool
	Reason     string
}

type MusicBrainzConfig struct {
	Mode                string // "public" or "self-hosted"
	BaseURL             string // empty for public, HTTP(S) website URL with optional path prefix for self-hosted
	Identity            string // changes when the effective provider target changes
	VerifiedAt          *time.Time
	BasicAuthConfigured bool
}

type MusicBrainzBasicAuthEdit struct {
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
	Clear    bool   `json:"clear,omitempty"`
}

type SetupMusicBrainzAuthUpdate struct {
	BasicAuth                     *MusicBrainzBasicAuthEdit
	ExpectedConfigurationIdentity *string
}

func ValidateMusicBrainzBasicAuth(mode, baseURL string, edit *MusicBrainzBasicAuthEdit) error {
	if edit == nil {
		return nil
	}
	if edit.Clear {
		if edit.Username != "" || edit.Password != "" {
			return fmt.Errorf("invalid MusicBrainz credentials")
		}
		return nil
	}
	parsed, err := url.Parse(baseURL)
	if mode != "self-hosted" || err != nil || parsed.Scheme != "https" || musicbrainz.ValidateWebsiteBaseURL(baseURL) != nil || musicbrainz.IsPublicHost(parsed.Hostname()) ||
		edit.Username == "" || edit.Password == "" || len(edit.Username) > 256 || len(edit.Password) > 4096 ||
		strings.ContainsRune(edit.Username, ':') || strings.IndexFunc(edit.Username, unicode.IsControl) >= 0 || strings.IndexFunc(edit.Password, unicode.IsControl) >= 0 {
		return fmt.Errorf("invalid MusicBrainz credentials")
	}
	return nil
}

// MusicBrainzSettingsExpected projects the saved provider target and any
// provider preferences being edited by a browser draft.
type MusicBrainzSettingsExpected struct {
	Mode                   *string
	BaseURL                *string
	SelfHostedThrottle     *bool
	SelfHostedDelaySeconds *float64
	ConfigurationIdentity  *string
	MetadataTTLHours       *int
	// MetadataTTLHoursUpdate carries the optional new value through the same
	// conditional provider transaction as the expected projection.
	MetadataTTLHoursUpdate *int
}

type ConfigurationHealth struct {
	Healthy  bool
	Problems []string
}

type RuntimeSettings struct {
	MusicBrainzMetadataTTLHours       int
	SourceFileConcurrency             int
	MatchingPairThreshold             float64
	ToolsDirectory                    string
	WorkDirectory                     string
	OutputDirectory                   string
	PublicationFormat                 string
	PublicationPathTemplate           string
	PublicationRemoveSources          bool
	PublicationAutoCompleteAlbums     bool
	MusicBrainzMode                   string
	MusicBrainzBaseURL                string
	MusicBrainzConfigIdentity         string
	MusicBrainzBasicAuthConfigured    bool
	MusicBrainzVerifiedAt             *time.Time
	LRCLIBEnabled                     bool
	LogLevel                          string
	ActiveFFmpegInstallation          string
	ActiveFPCalcInstallation          string
	OutputCaseSensitive               *bool
	OutputUnicodeNormalization        string
	HasAcoustIDApplicationKey         bool
	AcoustIDApplicationKeyVerified    bool
	HasGitHubToken                    bool
	MusicBrainzSelfHostedThrottle     bool
	MusicBrainzSelfHostedDelaySeconds float64
}

// RuntimeSettingsValues is one coherent snapshot of the runtime settings.
// Values contains only non-secret rows; credential rows are represented by
// presence flags so their text never leaves the persistence layer.
type RuntimeSettingsValues struct {
	Values                         map[string]string
	HasAcoustIDApplicationKey      bool
	AcoustIDApplicationKeyVerified bool
	HasGitHubToken                 bool
	MusicBrainzBasicAuthConfigured bool
}

func (r *Registry) ReadGitHubToken(ctx context.Context) (string, bool, error) {
	return r.store.Get(ctx, GitHubTokenKey)
}

func (r *Registry) SetGitHubToken(ctx context.Context, token string) error {
	return r.store.Set(ctx, GitHubTokenKey, token)
}

func (r *Registry) DeleteGitHubToken(ctx context.Context) error {
	store, ok := r.store.(interface {
		Delete(context.Context, string) error
	})
	if !ok {
		return fmt.Errorf("delete GitHub token is unavailable")
	}
	return store.Delete(ctx, GitHubTokenKey)
}

// RuntimeUpdate selects the validated runtime values to change in one write.
// A nil field leaves its setting unchanged.
type RuntimeUpdate struct {
	ToolsDirectory                *string
	WorkDirectory                 *string
	ExpectedToolsDirectory        *string
	OutputDirectory               *string
	ExpectedOutputDirectory       *string
	OutputCaseSensitive           *bool
	OutputUnicodeNormalization    *string
	PublicationFormat             *string
	PublicationPathTemplate       *string
	PublicationRemoveSources      *bool
	PublicationAutoCompleteAlbums *bool
	SourceFileConcurrency         *int
	MatchingPairThreshold         *float64
	Expected                      *RuntimeSettingsExpected
}

// RuntimeSettingsExpected is the typed projection of browser-saved values
// against which supplied runtime changes are conditionally applied.
type RuntimeSettingsExpected struct {
	ToolsDirectory                *string
	WorkDirectory                 *string
	OutputDirectory               *string
	PublicationFormat             *string
	PublicationPathTemplate       *string
	PublicationRemoveSources      *bool
	PublicationAutoCompleteAlbums *bool
	SourceFileConcurrency         *int
	MatchingPairThreshold         *float64
}

// DefaultRuntimeSettingsExpected returns the effective values used when a
// setting row has not yet been persisted.
func DefaultRuntimeSettingsExpected() RuntimeSettingsExpected {
	format := ""
	work, output, tools := "", "", ""
	template := defaultPublicationPathTemplate
	removeSources := defaultPublicationRemoveSources
	autoCompleteAlbums := defaultPublicationAutoCompleteAlbums
	concurrency := defaultFileConcurrency
	threshold := defaultMatchingPairThreshold
	return RuntimeSettingsExpected{
		ToolsDirectory: &tools, WorkDirectory: &work, OutputDirectory: &output,
		PublicationFormat: &format, PublicationPathTemplate: &template,
		PublicationRemoveSources: &removeSources, PublicationAutoCompleteAlbums: &autoCompleteAlbums,
		SourceFileConcurrency: &concurrency,
		MatchingPairThreshold: &threshold,
	}
}

type Registry struct {
	store                     Store
	level                     *slog.LevelVar
	now                       func() time.Time
	runtimeUpdateMu           sync.Mutex
	concurrencyObserver       func(int)
	backgroundLoadMu          sync.Mutex
	backgroundLoadObserver    func(BackgroundLoadSettings)
	musicBrainzTargetMu       sync.Mutex
	musicBrainzTargetObserver func(mode, baseURL string)
}

func New(store Store, level *slog.LevelVar) *Registry {
	if level == nil {
		level = new(slog.LevelVar)
		level.Set(slog.LevelInfo)
	}
	return &Registry{store: store, level: level, now: time.Now}
}

func NewRegistryWithClock(store Store, clock func() time.Time) *Registry {
	return &Registry{store: store, level: new(slog.LevelVar), now: clock}
}

func (r *Registry) InitializePlatform(ctx context.Context, current Platform) (PlatformState, error) {
	if !current.Supported() {
		return PlatformState{Platform: current, Diagnostic: true, Reason: "unsupported platform"}, nil
	}
	goos, arch, complete, err := r.store.InitializePlatform(ctx, current.GOOS, current.GOARCH)
	if err != nil {
		return PlatformState{}, err
	}
	persisted := Platform{GOOS: goos, GOARCH: arch}
	if !complete {
		return PlatformState{Platform: persisted, Diagnostic: true, Reason: "instance platform is incomplete"}, nil
	}
	if persisted != current {
		return PlatformState{Platform: persisted, Diagnostic: true, Reason: "instance platform differs from current process"}, nil
	}
	return PlatformState{Platform: persisted}, nil
}

func CurrentPlatform() Platform { return Platform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH} }

func (r *Registry) SetLogLevel(ctx context.Context, value string) error {
	if _, err := serializeSetting(logSetting, value); err != nil {
		return err
	}
	level, ok := parseLogLevel(value)
	if !ok {
		return fmt.Errorf("invalid log level %q", value)
	}
	if err := r.store.Set(ctx, LogLevelKey, value); err != nil {
		return err
	}
	r.level.Set(level)
	return nil
}

// SetAcoustIDApplicationKey saves the exact supplied application key with its
// successful upstream verification proof.
func (r *Registry) SetAcoustIDApplicationKey(ctx context.Context, value string) error {
	if value == "" || len(value) > 4096 {
		return fmt.Errorf("AcoustID application key is invalid")
	}
	store, ok := r.store.(acoustIDCredentialStore)
	if !ok {
		return fmt.Errorf("atomic AcoustID credential storage is unavailable")
	}
	return store.SetOrDeleteAcoustIDCredential(ctx, &value, true)
}

// DeleteAcoustIDApplicationKey removes the application key entirely. Its
// absence is the sole signal that AcoustID lookup is unavailable.
func (r *Registry) DeleteAcoustIDApplicationKey(ctx context.Context) error {
	store, ok := r.store.(acoustIDCredentialStore)
	if !ok {
		return fmt.Errorf("atomic AcoustID credential storage is unavailable")
	}
	return store.SetOrDeleteAcoustIDCredential(ctx, nil, false)
}

// ReadAcoustIDCredential returns the secret together with its coherently read
// opaque configuration revision for internal provider execution only.
func (r *Registry) ReadAcoustIDCredential(ctx context.Context) (key string, present bool, revision string, err error) {
	store, ok := r.store.(acoustIDCredentialStore)
	if !ok {
		return "", false, "", fmt.Errorf("atomic AcoustID credential storage is unavailable")
	}
	return store.ReadAcoustIDCredential(ctx)
}

func (r *Registry) LoadLogLevel(ctx context.Context) error {
	value, exists, err := readSetting(ctx, r.store, logSetting)
	if err != nil || !exists {
		return err
	}
	level, ok := parseLogLevel(value)
	if !ok {
		return fmt.Errorf("stored invalid log level %q", value)
	}
	r.level.Set(level)
	return nil
}

func (r *Registry) CompleteSetup(ctx context.Context) error {
	value, err := serializeSetting(setupCompletedSetting, r.now().UTC())
	if err != nil {
		return err
	}
	if store, ok := r.store.(SetupCompletionStore); ok {
		return store.CompleteSetupOnce(ctx, value)
	}
	_, err = r.store.SetIfAbsent(ctx, SetupCompletedAtKey, value)
	return err
}

// CompleteSetupIfCurrent binds the final successful connectivity check to the
// validated runtime settings. The store must compare and complete atomically.
func (r *Registry) CompleteSetupIfCurrent(ctx context.Context, platform Platform, runtime RuntimeSettings, checked MusicBrainzConfig) error {
	store, ok := r.store.(verifiedSetupCompletionStore)
	if !ok {
		return fmt.Errorf("atomic setup completion is unavailable")
	}
	value, err := serializeSetting(setupCompletedSetting, r.now().UTC())
	if err != nil {
		return err
	}
	if runtime.OutputCaseSensitive == nil {
		return fmt.Errorf("output filesystem semantics are missing")
	}
	return store.CompleteSetupIfCurrent(ctx, map[string]string{
		PlatformGOOSKey:               platform.GOOS,
		PlatformGOARCHKey:             platform.GOARCH,
		ToolsDirectoryKey:             runtime.ToolsDirectory,
		OutputDirectoryKey:            runtime.OutputDirectory,
		OutputCaseSensitiveKey:        strconv.FormatBool(*runtime.OutputCaseSensitive),
		OutputUnicodeNormalizationKey: runtime.OutputUnicodeNormalization,
		PublicationFormatKey:          runtime.PublicationFormat,
		ActiveFFmpegInstallationKey:   runtime.ActiveFFmpegInstallation,
		ActiveFPCalcInstallationKey:   runtime.ActiveFPCalcInstallation,
		MusicBrainzModeKey:            checked.Mode,
		MusicBrainzBaseURLKey:         checked.BaseURL,
		MusicBrainzConfigIdentityKey:  checked.Identity,
	}, value)
}

func (r *Registry) SetupCompleted(ctx context.Context) (bool, error) {
	_, ok, err := r.store.Get(ctx, SetupCompletedAtKey)
	return ok, err
}

// GetToolsDirectory returns the normalized tools directory path.
func (r *Registry) GetToolsDirectory(ctx context.Context) (string, bool, error) {
	return readSetting(ctx, r.store, toolsRootSetting)
}

// SetToolsDirectory validates and stores the normalized tools directory path.
func (r *Registry) SetToolsDirectory(ctx context.Context, path string, outputDirectory string) error {
	normalized, err := NormalizePath(path)
	if err != nil {
		return fmt.Errorf("tools directory: %w", err)
	}
	if outputDirectory != "" && PathsOverlap(normalized, outputDirectory) {
		return fmt.Errorf("tools directory overlaps with output directory")
	}
	if err := ProbeWritable(normalized); err != nil {
		return fmt.Errorf("tools directory: %w", err)
	}
	value, err := serializeSetting(toolsRootSetting, normalized)
	if err != nil {
		return err
	}
	return r.store.Set(ctx, ToolsDirectoryKey, value)
}

// GetOutputDirectory returns the normalized output directory path.
func (r *Registry) GetOutputDirectory(ctx context.Context) (string, bool, error) {
	return readSetting(ctx, r.store, outputRootSetting)
}

func (r *Registry) GetWorkDirectory(ctx context.Context) (string, bool, error) {
	return readSetting(ctx, r.store, workRootSetting)
}

// SetOutputDirectory validates, probes filesystem semantics, and stores the output directory.
func (r *Registry) SetOutputDirectory(ctx context.Context, path string, toolsDirectory string) error {
	normalized, err := NormalizePath(path)
	if err != nil {
		return fmt.Errorf("output directory: %w", err)
	}
	if toolsDirectory != "" && PathsOverlap(normalized, toolsDirectory) {
		return fmt.Errorf("output directory overlaps with tools directory")
	}
	semantics, err := ProbeOutputDirectory(normalized, true)
	if err != nil {
		return fmt.Errorf("output directory: %w", err)
	}
	normalized, err = serializeSetting(outputRootSetting, normalized)
	if err != nil {
		return err
	}
	caseSensitive, err := serializeSetting(outputCaseSetting, semantics.CaseSensitive)
	if err != nil {
		return err
	}
	unicodeNormalization, err := serializeSetting(outputUnicodeSetting, semantics.UnicodeNormalization)
	if err != nil {
		return err
	}

	// Store all three values atomically by validating first, then setting
	return r.store.SetMany(ctx, map[string]string{
		OutputDirectoryKey:            normalized,
		OutputCaseSensitiveKey:        caseSensitive,
		OutputUnicodeNormalizationKey: unicodeNormalization,
	})
}

func (r *Registry) UpdateRuntime(ctx context.Context, update RuntimeUpdate) error {
	r.runtimeUpdateMu.Lock()
	defer r.runtimeUpdateMu.Unlock()
	values, err := runtimeUpdateValues(update)
	if err != nil {
		return err
	}
	if len(values) == 0 {
		return nil
	}
	if update.Expected != nil {
		expected, err := normalizeRuntimeExpected(*update.Expected)
		if err != nil {
			return err
		}
		if err := validateRuntimeExpected(expected, values); err != nil {
			return err
		}
		update.Expected = &expected
	}
	if store, ok := r.store.(runtimeUpdateStore); ok {
		if (update.ToolsDirectory != nil || update.WorkDirectory != nil || update.OutputDirectory != nil || update.OutputCaseSensitive != nil || update.OutputUnicodeNormalization != nil) &&
			(update.ExpectedToolsDirectory == nil || update.ExpectedOutputDirectory == nil) {
			return fmt.Errorf("runtime path updates require expected current roots")
		}
		expectedTools, expectedOutput := "", ""
		if update.ExpectedToolsDirectory != nil {
			expectedTools = *update.ExpectedToolsDirectory
		}
		if update.ExpectedOutputDirectory != nil {
			expectedOutput = *update.ExpectedOutputDirectory
		}
		var err error
		if update.Expected != nil {
			conditionalStore, ok := r.store.(conditionalRuntimeUpdateStore)
			if !ok {
				return fmt.Errorf("conditional runtime settings storage is unavailable")
			}
			err = conditionalStore.UpdateRuntimeIfCurrent(ctx, expectedTools, expectedOutput, *update.Expected, values)
		} else {
			err = store.UpdateRuntime(ctx, expectedTools, expectedOutput, values)
		}
		if err == nil {
			r.notifyConcurrencyUpdate(values)
		}
		return err
	}
	if update.ToolsDirectory != nil || update.WorkDirectory != nil || update.OutputDirectory != nil || update.OutputCaseSensitive != nil || update.OutputUnicodeNormalization != nil {
		return fmt.Errorf("runtime path updates require transactional settings storage")
	}
	if update.Expected != nil {
		return fmt.Errorf("conditional runtime settings storage is unavailable")
	}
	err = r.store.SetMany(ctx, values)
	if err == nil {
		r.notifyConcurrencyUpdate(values)
	}
	return err
}

func validateRuntimeExpected(expected RuntimeSettingsExpected, values map[string]string) error {
	checks := []struct {
		name string
		set  bool
	}{
		{ToolsDirectoryKey, expected.ToolsDirectory != nil},
		{WorkDirectoryKey, expected.WorkDirectory != nil},
		{OutputDirectoryKey, expected.OutputDirectory != nil},
		{PublicationFormatKey, expected.PublicationFormat != nil},
		{PublicationPathTemplateKey, expected.PublicationPathTemplate != nil},
		{PublicationRemoveSourcesKey, expected.PublicationRemoveSources != nil},
		{PublicationAutoCompleteAlbumsKey, expected.PublicationAutoCompleteAlbums != nil},
		{SourceFileConcurrencyKey, expected.SourceFileConcurrency != nil},
		{MatchingPairThresholdKey, expected.MatchingPairThreshold != nil},
	}
	for _, check := range checks {
		if _, changed := values[check.name]; changed && !check.set {
			return fmt.Errorf("expected saved value is required for %s", check.name)
		}
	}
	return nil
}

func normalizeRuntimeExpected(expected RuntimeSettingsExpected) (RuntimeSettingsExpected, error) {
	if expected.ToolsDirectory != nil {
		value, err := normalizeExpectedPath(*expected.ToolsDirectory, toolsRootSetting, "tools directory")
		if err != nil {
			return RuntimeSettingsExpected{}, err
		}
		expected.ToolsDirectory = &value
	}
	if expected.WorkDirectory != nil {
		value, err := normalizeExpectedPath(*expected.WorkDirectory, workRootSetting, "work directory")
		if err != nil {
			return RuntimeSettingsExpected{}, err
		}
		expected.WorkDirectory = &value
	}
	if expected.OutputDirectory != nil {
		value, err := normalizeExpectedPath(*expected.OutputDirectory, outputRootSetting, "output directory")
		if err != nil {
			return RuntimeSettingsExpected{}, err
		}
		expected.OutputDirectory = &value
	}
	if expected.PublicationFormat != nil {
		if *expected.PublicationFormat != "" {
			value, err := serializeSetting(publicationSetting, *expected.PublicationFormat)
			if err != nil {
				return RuntimeSettingsExpected{}, err
			}
			expected.PublicationFormat = &value
		}
	}
	if expected.PublicationPathTemplate != nil {
		value, err := serializeSetting(publicationPathTemplateSetting, *expected.PublicationPathTemplate)
		if err != nil {
			return RuntimeSettingsExpected{}, err
		}
		expected.PublicationPathTemplate = &value
	}
	if expected.PublicationRemoveSources != nil {
		_, err := serializeSetting(publicationRemoveSourcesSetting, *expected.PublicationRemoveSources)
		if err != nil {
			return RuntimeSettingsExpected{}, err
		}
	}
	if expected.PublicationAutoCompleteAlbums != nil {
		_, err := serializeSetting(publicationAutoCompleteAlbumsSetting, *expected.PublicationAutoCompleteAlbums)
		if err != nil {
			return RuntimeSettingsExpected{}, err
		}
	}
	if expected.SourceFileConcurrency != nil {
		_, err := serializeSetting(sourceFileConcurrencySetting, *expected.SourceFileConcurrency)
		if err != nil {
			return RuntimeSettingsExpected{}, err
		}
	}
	if expected.MatchingPairThreshold != nil {
		_, err := serializeSetting(matchingPairThresholdSetting, *expected.MatchingPairThreshold)
		if err != nil {
			return RuntimeSettingsExpected{}, err
		}
	}
	return expected, nil
}

// NormalizeRuntimeSettingsExpected validates and canonicalizes the values in a
// browser's expected runtime projection before persistence compares them.
func NormalizeRuntimeSettingsExpected(expected RuntimeSettingsExpected) (RuntimeSettingsExpected, error) {
	return normalizeRuntimeExpected(expected)
}

func normalizeExpectedPath(value string, definition settingDefinition[string], label string) (string, error) {
	if value == "" {
		return "", nil
	}
	normalized, err := NormalizePath(value)
	if err != nil {
		return "", fmt.Errorf("expected %s: %w", label, err)
	}
	return serializeSetting(definition, normalized)
}

// WithConcurrencyObserver applies the newly committed analysis limit before
// the next runtime update can commit.
func (r *Registry) WithConcurrencyObserver(observer func(int)) *Registry {
	r.runtimeUpdateMu.Lock()
	defer r.runtimeUpdateMu.Unlock()
	r.concurrencyObserver = observer
	return r
}

func (r *Registry) notifyConcurrencyUpdate(values map[string]string) {
	if value, changed := values[SourceFileConcurrencyKey]; changed && r.concurrencyObserver != nil {
		// All runtime write paths serialize and validate the limit first.
		limit, _ := strconv.Atoi(value)
		r.concurrencyObserver(limit)
	}
}

// CoordinateRuntimeReset serializes a durable output reset with all runtime updates.
// The callback receives roots read once under the lock and already serialized values
// for the atomic reset transaction.
func (r *Registry) CoordinateRuntimeReset(ctx context.Context, expectedTools, expectedOutput string, update RuntimeUpdate, run func(string, string, map[string]string) error) error {
	r.runtimeUpdateMu.Lock()
	defer r.runtimeUpdateMu.Unlock()
	values, err := runtimeUpdateValues(update)
	if err != nil {
		return err
	}
	if update.Expected != nil {
		expected, err := normalizeRuntimeExpected(*update.Expected)
		if err != nil {
			return err
		}
		if err := validateRuntimeExpected(expected, values); err != nil {
			return err
		}
		update.Expected = &expected
	}
	if run == nil {
		return fmt.Errorf("runtime reset callback is required")
	}
	err = run(expectedTools, expectedOutput, values)
	if err == nil {
		r.notifyConcurrencyUpdate(values)
	}
	return err
}

func runtimeUpdateValues(update RuntimeUpdate) (map[string]string, error) {
	values := make(map[string]string)
	if update.ToolsDirectory != nil {
		normalized, err := NormalizePath(*update.ToolsDirectory)
		if err != nil {
			return nil, fmt.Errorf("tools directory: %w", err)
		}
		value, err := serializeSetting(toolsRootSetting, normalized)
		if err != nil {
			return nil, fmt.Errorf("tools directory: %w", err)
		}
		values[ToolsDirectoryKey] = value
	}
	if update.WorkDirectory != nil {
		normalized, err := NormalizePath(*update.WorkDirectory)
		if err != nil {
			return nil, fmt.Errorf("work directory: %w", err)
		}
		value, err := serializeSetting(workRootSetting, normalized)
		if err != nil {
			return nil, fmt.Errorf("work directory: %w", err)
		}
		values[WorkDirectoryKey] = value
	}
	if update.OutputDirectory != nil {
		normalized, err := NormalizePath(*update.OutputDirectory)
		if err != nil {
			return nil, fmt.Errorf("output directory: %w", err)
		}
		value, err := serializeSetting(outputRootSetting, normalized)
		if err != nil {
			return nil, fmt.Errorf("output directory: %w", err)
		}
		values[OutputDirectoryKey] = value
	}
	if update.OutputCaseSensitive != nil {
		value, err := serializeSetting(outputCaseSetting, *update.OutputCaseSensitive)
		if err != nil {
			return nil, fmt.Errorf("output case sensitivity: %w", err)
		}
		values[OutputCaseSensitiveKey] = value
	}
	if update.OutputUnicodeNormalization != nil {
		value, err := serializeSetting(outputUnicodeSetting, *update.OutputUnicodeNormalization)
		if err != nil {
			return nil, fmt.Errorf("output Unicode normalization: %w", err)
		}
		values[OutputUnicodeNormalizationKey] = value
	}
	if update.PublicationFormat != nil {
		value, err := serializeSetting(publicationSetting, *update.PublicationFormat)
		if err != nil {
			return nil, fmt.Errorf("publication format: %w", err)
		}
		values[PublicationFormatKey] = value
	}
	if update.PublicationPathTemplate != nil {
		value, err := serializeSetting(publicationPathTemplateSetting, *update.PublicationPathTemplate)
		if err != nil {
			return nil, fmt.Errorf("publication path template: %w", err)
		}
		values[PublicationPathTemplateKey] = value
	}
	if update.PublicationRemoveSources != nil {
		value, err := serializeSetting(publicationRemoveSourcesSetting, *update.PublicationRemoveSources)
		if err != nil {
			return nil, fmt.Errorf("publication source removal: %w", err)
		}
		values[PublicationRemoveSourcesKey] = value
	}
	if update.PublicationAutoCompleteAlbums != nil {
		value, err := serializeSetting(publicationAutoCompleteAlbumsSetting, *update.PublicationAutoCompleteAlbums)
		if err != nil {
			return nil, fmt.Errorf("publication album auto-completion: %w", err)
		}
		values[PublicationAutoCompleteAlbumsKey] = value
	}
	if update.SourceFileConcurrency != nil {
		value, err := serializeSetting(sourceFileConcurrencySetting, *update.SourceFileConcurrency)
		if err != nil {
			return nil, fmt.Errorf("source file concurrency: %w", err)
		}
		values[SourceFileConcurrencyKey] = value
	}
	if update.MatchingPairThreshold != nil {
		threshold := *update.MatchingPairThreshold
		if threshold == 0 {
			threshold = 0 // Normalize signed zero before storing the decimal.
		}
		value, err := serializeSetting(matchingPairThresholdSetting, threshold)
		if err != nil {
			return nil, fmt.Errorf("matching pair threshold: %w", err)
		}
		values[MatchingPairThresholdKey] = value
	}
	return values, nil
}

// GetPublicationFormat returns "source" or "mka".
func (r *Registry) GetPublicationFormat(ctx context.Context) (string, bool, error) {
	return readSetting(ctx, r.store, publicationSetting)
}

// GetMusicBrainzConfig returns the current MusicBrainz configuration.
func (r *Registry) GetMusicBrainzConfig(ctx context.Context) (MusicBrainzConfig, error) {
	if store, ok := r.store.(musicBrainzConfigSnapshotStore); ok {
		values, err := store.GetMusicBrainzConfigValues(ctx)
		if err != nil {
			return MusicBrainzConfig{}, err
		}
		return parseMusicBrainzConfigValues(values)
	}
	mode, _, err := readSetting(ctx, r.store, musicBrainzModeSetting)
	if err != nil {
		return MusicBrainzConfig{}, err
	}
	baseURL, _, err := readSetting(ctx, r.store, musicBrainzURLSetting)
	if err != nil {
		return MusicBrainzConfig{}, err
	}
	identity, _, err := readSetting(ctx, r.store, musicBrainzIdentitySetting)
	if err != nil {
		return MusicBrainzConfig{}, err
	}

	var verifiedAt *time.Time
	if verifiedStr, exists, err := r.store.Get(ctx, MusicBrainzVerifiedAtKey); err != nil {
		return MusicBrainzConfig{}, err
	} else if exists && verifiedStr != "" {
		parsed, parseErr := musicBrainzVerifiedSetting.parse(verifiedStr)
		if parseErr != nil {
			return MusicBrainzConfig{}, fmt.Errorf("invalid stored MusicBrainz verification: %w", parseErr)
		}
		verifiedAt = &parsed
	}

	return MusicBrainzConfig{Mode: mode, BaseURL: baseURL, Identity: identity, VerifiedAt: verifiedAt}, nil
}

func parseMusicBrainzConfigValues(values map[string]string) (MusicBrainzConfig, error) {
	mode, err := parseSnapshotSetting(values, musicBrainzModeSetting)
	if err != nil {
		return MusicBrainzConfig{}, err
	}
	baseURL, err := parseSnapshotSetting(values, musicBrainzURLSetting)
	if err != nil {
		return MusicBrainzConfig{}, err
	}
	identity, err := parseSnapshotSetting(values, musicBrainzIdentitySetting)
	if err != nil {
		return MusicBrainzConfig{}, err
	}
	var verifiedAt *time.Time
	if value := values[MusicBrainzVerifiedAtKey]; value != "" {
		parsed, parseErr := musicBrainzVerifiedSetting.parse(value)
		if parseErr != nil {
			return MusicBrainzConfig{}, fmt.Errorf("invalid stored MusicBrainz verification: %w", parseErr)
		}
		verifiedAt = &parsed
	}
	return MusicBrainzConfig{Mode: mode, BaseURL: baseURL, Identity: identity, VerifiedAt: verifiedAt, BasicAuthConfigured: values["musicbrainz_basic_auth_configured"] == "true"}, nil
}

// ReadMusicBrainzBasicAuth returns credentials only for the exact saved snapshot.
func (r *Registry) ReadMusicBrainzBasicAuth(ctx context.Context, config MusicBrainzConfig) (musicbrainz.BasicAuth, error) {
	if store, ok := r.store.(musicBrainzBasicAuthStore); ok {
		return store.ReadMusicBrainzBasicAuth(ctx, config)
	}
	current, err := r.GetMusicBrainzConfig(ctx)
	if err != nil {
		return musicbrainz.BasicAuth{}, err
	}
	if current.Mode != config.Mode || current.BaseURL != config.BaseURL || current.Identity != config.Identity || current.BasicAuthConfigured || config.BasicAuthConfigured {
		return musicbrainz.BasicAuth{}, ErrSettingsConflict
	}
	return musicbrainz.BasicAuth{}, nil
}

func parseSnapshotSetting[T any](values map[string]string, definition settingDefinition[T]) (T, error) {
	raw, exists := values[definition.name]
	return parseSettingValue(definition, raw, exists)
}

func normalizeMusicBrainzTarget(mode, baseURL string) (string, string, error) {
	mode, err := serializeSetting(musicBrainzModeSetting, mode)
	if err != nil {
		return "", "", err
	}
	if mode == "self-hosted" && baseURL == "" {
		return "", "", fmt.Errorf("self-hosted mode requires valid HTTP(S) base URL")
	}
	if mode == "public" {
		baseURL = "" // Public mode ignores base URL
	}
	baseURL, err = serializeSetting(musicBrainzURLSetting, baseURL)
	if err != nil {
		return "", "", err
	}
	if mode == "self-hosted" {
		if err := musicbrainz.ValidateWebsiteBaseURL(baseURL); err != nil {
			return "", "", fmt.Errorf("self-hosted mode requires the MusicBrainz website URL without /ws/2")
		}
	}
	return mode, baseURL, nil
}

// SetMusicBrainzConfig validates and stores MusicBrainz configuration.
// Changing the effective provider target invalidates the previous verification.
func (r *Registry) SetMusicBrainzConfig(ctx context.Context, mode, baseURL string) error {
	mode, baseURL, err := normalizeMusicBrainzTarget(mode, baseURL)
	if err != nil {
		return err
	}
	r.musicBrainzTargetMu.Lock()
	defer r.musicBrainzTargetMu.Unlock()
	if err := r.store.SetMany(ctx, map[string]string{
		MusicBrainzModeKey:           mode,
		MusicBrainzBaseURLKey:        baseURL,
		MusicBrainzConfigIdentityKey: uuid.NewString(),
		MusicBrainzVerifiedAtKey:     "",
	}); err != nil {
		return err
	}
	r.notifyMusicBrainzTarget(mode, baseURL)
	return nil
}

// SetSetupMusicBrainzConfig saves the MusicBrainz provider target while Setup is
// still open and returns the opaque configuration identity that was actually
// persisted. A save for the already-saved target preserves the existing
// identity and verification; a target change (including saving the initial
// public default for the first time) rotates the identity and clears
// verification.
func (r *Registry) SetSetupMusicBrainzConfig(ctx context.Context, mode, baseURL string, edits ...SetupMusicBrainzAuthUpdate) (string, error) {
	mode, baseURL, err := normalizeMusicBrainzTarget(mode, baseURL)
	if err != nil {
		return "", err
	}
	identity, err := serializeSetting(musicBrainzIdentitySetting, uuid.NewString())
	if err != nil {
		return "", err
	}
	r.musicBrainzTargetMu.Lock()
	defer r.musicBrainzTargetMu.Unlock()
	if len(edits) > 0 && (edits[0].BasicAuth != nil || edits[0].ExpectedConfigurationIdentity != nil) {
		if edits[0].BasicAuth != nil && edits[0].ExpectedConfigurationIdentity == nil {
			return "", fmt.Errorf("expected MusicBrainz identity is required")
		}
		if err := ValidateMusicBrainzBasicAuth(mode, baseURL, edits[0].BasicAuth); err != nil {
			return "", err
		}
		store, ok := r.store.(musicBrainzBasicAuthStore)
		if !ok {
			return "", fmt.Errorf("MusicBrainz credential storage is unavailable")
		}
		persisted, err := store.SetSetupMusicBrainzConfigWithAuth(ctx, mode, baseURL, identity, edits[0].BasicAuth, edits[0].ExpectedConfigurationIdentity)
		if err == nil {
			r.notifyMusicBrainzTarget(mode, baseURL)
		}
		return persisted, err
	}
	if store, ok := r.store.(setupMusicBrainzConfigStore); ok {
		persisted, err := store.SetSetupMusicBrainzConfig(ctx, mode, baseURL, identity)
		if err != nil {
			return "", err
		}
		if _, err := serializeSetting(musicBrainzIdentitySetting, persisted); err != nil {
			return "", fmt.Errorf("stored setup MusicBrainz identity: %w", err)
		}
		r.notifyMusicBrainzTarget(mode, baseURL)
		return persisted, nil
	}
	// Isolated in-memory stores have no transaction in which Setup completion
	// and the configuration write can share a lock; keep the same write shape
	// so their persisted identity remains readable.
	if err := r.store.SetMany(ctx, map[string]string{
		MusicBrainzModeKey:           mode,
		MusicBrainzBaseURLKey:        baseURL,
		MusicBrainzConfigIdentityKey: identity,
		MusicBrainzVerifiedAtKey:     "",
	}); err != nil {
		return "", err
	}
	persisted, exists, err := r.store.Get(ctx, MusicBrainzConfigIdentityKey)
	if err != nil {
		return "", err
	}
	if !exists {
		return "", fmt.Errorf("setup MusicBrainz configuration identity was not persisted")
	}
	r.notifyMusicBrainzTarget(mode, baseURL)
	return persisted, nil
}

// UpdateMusicBrainzSettings atomically applies the provider target group and
// independently supplied throttle and delay fields against their saved values.
func (r *Registry) UpdateMusicBrainzSettings(ctx context.Context, expected MusicBrainzSettingsExpected, mode, baseURL *string, throttle *bool, delaySeconds *float64, edits ...*MusicBrainzBasicAuthEdit) error {
	return r.updateMusicBrainzSettings(ctx, expected, mode, baseURL, throttle, delaySeconds, nil, edits...)
}

func (r *Registry) UpdateMusicBrainzSettingsWithIdentity(ctx context.Context, expected MusicBrainzSettingsExpected, mode, baseURL *string, throttle *bool, delaySeconds *float64, edits ...*MusicBrainzBasicAuthEdit) (string, error) {
	var identity string
	err := r.updateMusicBrainzSettings(ctx, expected, mode, baseURL, throttle, delaySeconds, &identity, edits...)
	return identity, err
}

func (r *Registry) updateMusicBrainzSettings(ctx context.Context, expected MusicBrainzSettingsExpected, mode, baseURL *string, throttle *bool, delaySeconds *float64, identity *string, edits ...*MusicBrainzBasicAuthEdit) error {
	var edit *MusicBrainzBasicAuthEdit
	if len(edits) > 0 {
		edit = edits[0]
	}
	if edit != nil && expected.ConfigurationIdentity == nil {
		return fmt.Errorf("expected MusicBrainz configuration identity is required")
	}
	if mode == nil && throttle == nil && delaySeconds == nil && expected.MetadataTTLHoursUpdate == nil && edit == nil && identity == nil {
		return nil
	}
	if (mode == nil) != (baseURL == nil) || (expected.Mode == nil) != (expected.BaseURL == nil) {
		return fmt.Errorf("MusicBrainz mode and base URL must be supplied together")
	}
	if (mode == nil) != (expected.Mode == nil) {
		return fmt.Errorf("expected MusicBrainz target is required when changing the target")
	}
	if mode != nil {
		serializedMode, err := serializeSetting(musicBrainzModeSetting, *mode)
		if err != nil {
			return err
		}
		if serializedMode == "public" {
			*baseURL = ""
		} else if *baseURL == "" {
			return fmt.Errorf("self-hosted mode requires valid HTTP(S) base URL")
		}
		serializedURL, err := serializeSetting(musicBrainzURLSetting, *baseURL)
		if err != nil {
			return err
		}
		if serializedMode == "self-hosted" {
			if err := musicbrainz.ValidateWebsiteBaseURL(serializedURL); err != nil {
				return fmt.Errorf("self-hosted mode requires the MusicBrainz website URL without /ws/2")
			}
		}
		*mode, *baseURL = serializedMode, serializedURL
		expectedMode, err := serializeSetting(musicBrainzModeSetting, *expected.Mode)
		if err != nil {
			return fmt.Errorf("expected MusicBrainz mode: %w", err)
		}
		if expectedMode == "self-hosted" && *expected.BaseURL == "" {
			return fmt.Errorf("expected self-hosted mode requires valid HTTP(S) base URL")
		}
		expectedURL, err := serializeSetting(musicBrainzURLSetting, *expected.BaseURL)
		if err != nil {
			return fmt.Errorf("expected MusicBrainz base URL: %w", err)
		}
		expected.Mode, expected.BaseURL = &expectedMode, &expectedURL
	}
	if throttle != nil && expected.SelfHostedThrottle == nil {
		return fmt.Errorf("expected saved value is required for MusicBrainz self-hosted throttle")
	}
	if delaySeconds != nil && expected.SelfHostedDelaySeconds == nil {
		return fmt.Errorf("expected saved value is required for MusicBrainz self-hosted delay")
	}
	if expected.MetadataTTLHoursUpdate != nil && expected.MetadataTTLHours == nil {
		return fmt.Errorf("expected saved value is required for MusicBrainz metadata TTL")
	}
	for _, value := range []*int{expected.MetadataTTLHours, expected.MetadataTTLHoursUpdate} {
		if value != nil {
			if _, err := serializeSetting(musicBrainzMetadataTTLHoursSetting, *value); err != nil {
				return err
			}
		}
	}
	if expected.SelfHostedThrottle != nil {
		if _, err := serializeSetting(musicBrainzSelfHostedThrottleSetting, *expected.SelfHostedThrottle); err != nil {
			return fmt.Errorf("expected MusicBrainz self-hosted throttle: %w", err)
		}
	}
	if expected.SelfHostedDelaySeconds != nil {
		if _, err := serializeSetting(musicBrainzSelfHostedDelaySetting, *expected.SelfHostedDelaySeconds); err != nil {
			return fmt.Errorf("expected MusicBrainz self-hosted delay: %w", err)
		}
	}
	if throttle != nil {
		if _, err := serializeSetting(musicBrainzSelfHostedThrottleSetting, *throttle); err != nil {
			return err
		}
	}
	if delaySeconds != nil {
		if _, err := serializeSetting(musicBrainzSelfHostedDelaySetting, *delaySeconds); err != nil {
			return err
		}
	}
	store, ok := r.store.(conditionalMusicBrainzSettingsStore)
	if !ok {
		return fmt.Errorf("conditional MusicBrainz settings storage is unavailable")
	}
	r.musicBrainzTargetMu.Lock()
	defer r.musicBrainzTargetMu.Unlock()
	if identity != nil {
		identityStore, ok := r.store.(musicBrainzSettingsIdentityStore)
		if !ok {
			return fmt.Errorf("MusicBrainz identity storage is unavailable")
		}
		var err error
		*identity, err = identityStore.UpdateMusicBrainzSettingsWithIdentity(ctx, expected, mode, baseURL, throttle, delaySeconds, edit)
		if err != nil {
			return err
		}
	} else if edit != nil {
		authStore, ok := r.store.(musicBrainzBasicAuthStore)
		if !ok {
			return fmt.Errorf("MusicBrainz credential storage is unavailable")
		}
		if err := authStore.UpdateMusicBrainzSettingsWithAuth(ctx, expected, mode, baseURL, throttle, delaySeconds, edit); err != nil {
			return err
		}
	} else if err := store.UpdateMusicBrainzSettingsIfCurrent(ctx, expected, mode, baseURL, throttle, delaySeconds); err != nil {
		return err
	}
	if mode != nil {
		r.notifyMusicBrainzTarget(*mode, *baseURL)
	}
	return nil
}

// SetMusicBrainzTargetObserver installs a callback for committed target changes.
// The callback must not re-enter target-setting methods.
func (r *Registry) SetMusicBrainzTargetObserver(observer func(mode, baseURL string)) {
	r.musicBrainzTargetMu.Lock()
	defer r.musicBrainzTargetMu.Unlock()
	r.musicBrainzTargetObserver = observer
}

func (r *Registry) notifyMusicBrainzTarget(mode, baseURL string) {
	if r.musicBrainzTargetObserver != nil {
		r.musicBrainzTargetObserver(mode, baseURL)
	}
}

// MarkMusicBrainzVerified records successful connectivity check.
func (r *Registry) MarkMusicBrainzVerified(ctx context.Context) error {
	return r.store.Set(ctx, MusicBrainzVerifiedAtKey, r.now().UTC().Format(time.RFC3339Nano))
}

// SetMusicBrainzVerified records successful connectivity check for the given configuration.
// This method should be called after a successful CheckMusicBrainz call.
func (r *Registry) SetMusicBrainzVerified(ctx context.Context, config MusicBrainzConfig) error {
	verifiedAt, err := serializeSetting(musicBrainzVerifiedSetting, r.now().UTC())
	if err != nil {
		return err
	}
	if store, ok := r.store.(musicBrainzVerificationStore); ok {
		matched, err := store.SetMusicBrainzVerifiedIfCurrent(ctx, config.Mode, config.BaseURL, config.Identity, verifiedAt)
		if err != nil {
			return err
		}
		if !matched {
			return fmt.Errorf("configuration changed since check was initiated")
		}
		return nil
	}
	// In-memory stores used by isolated service tests have no DB transaction.
	current, err := r.GetMusicBrainzConfig(ctx)
	if err != nil {
		return err
	}
	if current.Identity != config.Identity || (config.Identity == "" && (current.Mode != config.Mode || current.BaseURL != config.BaseURL)) {
		return fmt.Errorf("configuration changed since check was initiated")
	}
	return r.store.Set(ctx, MusicBrainzVerifiedAtKey, verifiedAt)
}

// GetLRCLIBEnabled returns whether LRCLIB integration is enabled.
func (r *Registry) GetLRCLIBEnabled(ctx context.Context) (bool, error) {
	value, _, err := readSetting(ctx, r.store, lrclibSetting)
	return value, err
}

// GetSHA256Enabled returns whether SHA-256 sampling is enabled.
func (r *Registry) GetSHA256Enabled(ctx context.Context) (bool, error) {
	value, _, err := readSetting(ctx, r.store, sha256Setting)
	return value, err
}

// GetSourceFileConcurrency returns the maximum number of files processed at once.
func (r *Registry) GetSourceFileConcurrency(ctx context.Context) (int, error) {
	value, _, err := readSetting(ctx, r.store, sourceFileConcurrencySetting)
	return value, err
}

// GetMusicBrainzMetadataTTLHours returns the metadata refresh interval in hours.
func (r *Registry) GetMusicBrainzMetadataTTLHours(ctx context.Context) (int, error) {
	value, _, err := readSetting(ctx, r.store, musicBrainzMetadataTTLHoursSetting)
	return value, err
}

// LoadSourceFileConcurrency normalizes an older, unbounded setting before
// River starts. Other invalid stored values are still configuration errors.
func (r *Registry) LoadSourceFileConcurrency(ctx context.Context) (limit int, clamped bool, err error) {
	raw, exists, err := r.store.Get(ctx, SourceFileConcurrencyKey)
	if err != nil {
		return 0, false, err
	}
	if value, parseErr := strconv.Atoi(raw); exists && parseErr == nil && value > MaxBackgroundWorkers {
		if err := r.SetSourceFileConcurrency(ctx, MaxBackgroundWorkers); err != nil {
			return 0, false, err
		}
		return MaxBackgroundWorkers, true, nil
	}
	value, err := parseSettingValue(sourceFileConcurrencySetting, raw, exists)
	return value, false, err
}

// GetMatchingPairThreshold returns the automatic file-to-position matching threshold.
func (r *Registry) GetMatchingPairThreshold(ctx context.Context) (float64, error) {
	value, _, err := readSetting(ctx, r.store, matchingPairThresholdSetting)
	return value, err
}

// SetSourceFileConcurrency validates and stores the per-file processing limit.
func (r *Registry) SetSourceFileConcurrency(ctx context.Context, concurrency int) error {
	value, err := serializeSetting(sourceFileConcurrencySetting, concurrency)
	if err != nil {
		return err
	}
	r.runtimeUpdateMu.Lock()
	defer r.runtimeUpdateMu.Unlock()
	if err := r.store.Set(ctx, SourceFileConcurrencyKey, value); err != nil {
		return err
	}
	r.notifyConcurrencyUpdate(map[string]string{SourceFileConcurrencyKey: value})
	return nil
}

func (r *Registry) ReadRuntimeSettings(ctx context.Context) (RuntimeSettings, error) {
	store, ok := r.store.(runtimeSettingsSnapshotStore)
	if !ok {
		return RuntimeSettings{}, fmt.Errorf("coherent runtime settings snapshot is unavailable")
	}
	values, err := store.GetRuntimeSettingsValues(ctx)
	if err != nil {
		return RuntimeSettings{}, fmt.Errorf("read runtime settings: %w", err)
	}
	return parseRuntimeSettingsValues(values)
}

// parseRuntimeSettingsValues decodes one coherent runtime snapshot with the same
// typed validation, defaults, and presence semantics as the individual getters.
func parseRuntimeSettingsValues(snapshot RuntimeSettingsValues) (RuntimeSettings, error) {
	values := snapshot.Values
	tools, err := parseSnapshotSetting(values, toolsRootSetting)
	if err != nil {
		return RuntimeSettings{}, err
	}
	work, err := parseSnapshotSetting(values, workRootSetting)
	if err != nil {
		return RuntimeSettings{}, err
	}
	output, err := parseSnapshotSetting(values, outputRootSetting)
	if err != nil {
		return RuntimeSettings{}, err
	}
	format, err := parseSnapshotSetting(values, publicationSetting)
	if err != nil {
		return RuntimeSettings{}, err
	}
	template, err := parseSnapshotSetting(values, publicationPathTemplateSetting)
	if err != nil {
		return RuntimeSettings{}, err
	}
	removeSources, err := parseSnapshotSetting(values, publicationRemoveSourcesSetting)
	if err != nil {
		return RuntimeSettings{}, err
	}
	autoCompleteAlbums, err := parseSnapshotSetting(values, publicationAutoCompleteAlbumsSetting)
	if err != nil {
		return RuntimeSettings{}, err
	}
	musicBrainz, err := parseMusicBrainzConfigValues(values)
	if err != nil {
		return RuntimeSettings{}, err
	}
	lrclib, err := parseSnapshotSetting(values, lrclibSetting)
	if err != nil {
		return RuntimeSettings{}, err
	}
	logLevel, err := parseSnapshotSetting(values, logSetting)
	if err != nil {
		return RuntimeSettings{}, err
	}
	ffmpeg, fpcalc := "", ""
	if _, exists := values[ActiveFFmpegInstallationKey]; exists {
		parsed, err := parseSnapshotSetting(values, activeFFmpegSetting)
		if err != nil {
			return RuntimeSettings{}, err
		}
		ffmpeg = parsed.String()
	}
	if _, exists := values[ActiveFPCalcInstallationKey]; exists {
		parsed, err := parseSnapshotSetting(values, activeFPCalcSetting)
		if err != nil {
			return RuntimeSettings{}, err
		}
		fpcalc = parsed.String()
	}
	var caseSensitive *bool
	if _, exists := values[OutputCaseSensitiveKey]; exists {
		parsed, err := parseSnapshotSetting(values, outputCaseSetting)
		if err != nil {
			return RuntimeSettings{}, err
		}
		caseSensitive = &parsed
	}
	unicodeNormalization, err := parseSnapshotSetting(values, outputUnicodeSetting)
	if err != nil {
		return RuntimeSettings{}, err
	}
	acoustIDVerified := snapshot.AcoustIDApplicationKeyVerified
	fileConcurrency, err := parseSnapshotSetting(values, sourceFileConcurrencySetting)
	if err != nil {
		return RuntimeSettings{}, err
	}
	matchingPairThreshold, err := parseSnapshotSetting(values, matchingPairThresholdSetting)
	if err != nil {
		return RuntimeSettings{}, err
	}
	selfHostedThrottle, err := parseSnapshotSetting(values, musicBrainzSelfHostedThrottleSetting)
	if err != nil {
		return RuntimeSettings{}, err
	}
	selfHostedDelay, err := parseSnapshotSetting(values, musicBrainzSelfHostedDelaySetting)
	if err != nil {
		return RuntimeSettings{}, err
	}
	metadataTTL, err := parseSnapshotSetting(values, musicBrainzMetadataTTLHoursSetting)
	if err != nil {
		return RuntimeSettings{}, err
	}
	return RuntimeSettings{
		MusicBrainzMetadataTTLHours:       metadataTTL,
		SourceFileConcurrency:             fileConcurrency,
		MatchingPairThreshold:             matchingPairThreshold,
		ToolsDirectory:                    tools,
		WorkDirectory:                     work,
		OutputDirectory:                   output,
		PublicationFormat:                 format,
		PublicationPathTemplate:           template,
		PublicationRemoveSources:          removeSources,
		PublicationAutoCompleteAlbums:     autoCompleteAlbums,
		MusicBrainzMode:                   musicBrainz.Mode,
		MusicBrainzBaseURL:                musicBrainz.BaseURL,
		MusicBrainzConfigIdentity:         musicBrainz.Identity,
		MusicBrainzBasicAuthConfigured:    snapshot.MusicBrainzBasicAuthConfigured,
		MusicBrainzVerifiedAt:             musicBrainz.VerifiedAt,
		LRCLIBEnabled:                     lrclib,
		LogLevel:                          logLevel,
		ActiveFFmpegInstallation:          ffmpeg,
		ActiveFPCalcInstallation:          fpcalc,
		OutputCaseSensitive:               caseSensitive,
		OutputUnicodeNormalization:        unicodeNormalization,
		HasAcoustIDApplicationKey:         snapshot.HasAcoustIDApplicationKey,
		AcoustIDApplicationKeyVerified:    snapshot.HasAcoustIDApplicationKey && acoustIDVerified,
		HasGitHubToken:                    snapshot.HasGitHubToken,
		MusicBrainzSelfHostedThrottle:     selfHostedThrottle,
		MusicBrainzSelfHostedDelaySeconds: selfHostedDelay,
	}, nil
}

// ReadPublicationPlanningSettings reads the exact runtime settings consumed by
// a publication planner from one store snapshot. It deliberately excludes
// unrelated settings and secrets.
func (r *Registry) ReadPublicationPlanningSettings(ctx context.Context) (RuntimeSettings, error) {
	store, ok := r.store.(publicationPlanningSnapshotStore)
	if !ok {
		return RuntimeSettings{}, fmt.Errorf("coherent publication settings snapshot is unavailable")
	}
	values, err := store.GetPublicationPlanningValues(ctx)
	if err != nil {
		return RuntimeSettings{}, fmt.Errorf("read publication planning settings: %w", err)
	}
	return ParsePublicationPlanningValues(values)
}

// ParsePublicationPlanningValues decodes the exact settings needed by a
// publication planner from a previously captured settings snapshot.
func ParsePublicationPlanningValues(values map[string]string) (RuntimeSettings, error) {
	toolsRoot, err := parseSnapshotSetting(values, toolsRootSetting)
	if err != nil {
		return RuntimeSettings{}, err
	}
	output, err := parseSnapshotSetting(values, outputRootSetting)
	if err != nil {
		return RuntimeSettings{}, err
	}
	format, err := parseSnapshotSetting(values, publicationSetting)
	if err != nil {
		return RuntimeSettings{}, err
	}
	template, err := parseSnapshotSetting(values, publicationPathTemplateSetting)
	if err != nil {
		return RuntimeSettings{}, err
	}
	var caseSensitive *bool
	if _, exists := values[OutputCaseSensitiveKey]; exists {
		parsed, err := parseSnapshotSetting(values, outputCaseSetting)
		if err != nil {
			return RuntimeSettings{}, err
		}
		caseSensitive = &parsed
	}
	unicodeNormalization, err := parseSnapshotSetting(values, outputUnicodeSetting)
	if err != nil {
		return RuntimeSettings{}, err
	}
	ffmpeg, err := parseSnapshotSetting(values, activeFFmpegSetting)
	if err != nil {
		return RuntimeSettings{}, err
	}
	fpcalc, err := parseSnapshotSetting(values, activeFPCalcSetting)
	if err != nil {
		return RuntimeSettings{}, err
	}
	lrclib, err := parseSnapshotSetting(values, lrclibSetting)
	if err != nil {
		return RuntimeSettings{}, err
	}
	return RuntimeSettings{
		ToolsDirectory: toolsRoot, OutputDirectory: output, PublicationFormat: format, PublicationPathTemplate: template,
		OutputCaseSensitive: caseSensitive, OutputUnicodeNormalization: unicodeNormalization,
		ActiveFFmpegInstallation: ffmpeg.String(), ActiveFPCalcInstallation: fpcalc.String(), LRCLIBEnabled: lrclib,
	}, nil
}

// UpdateMusicBrainzProviderSettings atomically stores only the supplied fields,
// preserving concurrent updates to the other optional field.
func (r *Registry) UpdateMusicBrainzProviderSettings(ctx context.Context, throttle *bool, delaySeconds *float64) error {
	values := make(map[string]string, 2)
	if throttle != nil {
		value, err := serializeSetting(musicBrainzSelfHostedThrottleSetting, *throttle)
		if err != nil {
			return err
		}
		values[MusicBrainzSelfHostedThrottleKey] = value
	}
	if delaySeconds != nil {
		value, err := serializeSetting(musicBrainzSelfHostedDelaySetting, *delaySeconds)
		if err != nil {
			return err
		}
		values[MusicBrainzSelfHostedDelayKey] = value
	}
	if len(values) == 0 {
		return nil
	}
	return r.store.SetMany(ctx, values)
}

func (r *Registry) GetMusicBrainzProviderSettings(ctx context.Context) (bool, float64, error) {
	throttle, _, err := readSetting(ctx, r.store, musicBrainzSelfHostedThrottleSetting)
	if err != nil {
		return false, 0, err
	}
	delay, _, err := readSetting(ctx, r.store, musicBrainzSelfHostedDelaySetting)
	if err != nil {
		return false, 0, err
	}
	return throttle, delay, nil
}

// GetMusicBrainzSelfHostedConcurrency returns the saved request capacity.
func (r *Registry) GetMusicBrainzSelfHostedConcurrency(ctx context.Context) (int, error) {
	value, _, err := readSetting(ctx, r.store, musicBrainzSelfHostedConcurrencySetting)
	return value, err
}

// SetLRCLIBEnabled stores the LRCLIB integration flag.
func (r *Registry) SetLRCLIBEnabled(ctx context.Context, enabled bool) error {
	value, err := serializeSetting(lrclibSetting, enabled)
	if err != nil {
		return err
	}
	return r.store.Set(ctx, LRCLIBEnabledKey, value)
}

// SetSHA256Enabled stores the SHA-256 sampling flag.
func (r *Registry) SetSHA256Enabled(ctx context.Context, enabled bool) error {
	value, err := serializeSetting(sha256Setting, enabled)
	if err != nil {
		return err
	}
	return r.store.Set(ctx, SHA256EnabledKey, value)
}

func parseLogLevel(value string) (slog.Level, bool) {
	switch strings.ToLower(value) {
	case "debug":
		return slog.LevelDebug, true
	case "info":
		return slog.LevelInfo, true
	case "warn":
		return slog.LevelWarn, true
	case "error":
		return slog.LevelError, true
	}
	return 0, false
}
