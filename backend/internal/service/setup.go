package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/acoustid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

var (
	ErrSettingsConflict                  = settings.ErrSettingsConflict
	ErrMusicBrainzAuthenticationRejected = errors.New("MusicBrainz authentication rejected")
	ErrSetupStateUnavailable             = errors.New("setup state is unavailable")
	ErrGitHubTokenMalformed              = errors.New("GitHub token is malformed")
	ErrGitHubTokenRejected               = errors.New("GitHub rejected the token")
	ErrGitHubTokenValidationUnavailable  = errors.New("GitHub token validation is unavailable")
	ErrGitHubTokenRateLimited            = errors.New("GitHub token validation was rate limited")
	ErrAcoustIDKeyRejected               = errors.New("AcoustID rejected the credentials")
	ErrAcoustIDKeyValidationUnavailable  = errors.New("AcoustID credential validation is unavailable")
)

type SetupState struct {
	Completed           bool
	ConfigurationHealth settings.ConfigurationHealth
	Platform            settings.PlatformState
	Runtime             settings.RuntimeSettings
	GenreCatalog        GenreCatalogSetupState
}

// AcoustIDKeyVerifier probes both keys before the pair can be saved.
type AcoustIDKeyVerifier interface {
	VerifyKeys(context.Context, string, string) error
}

var ErrAcoustIDKeysIncomplete = errors.New("invalid or incomplete AcoustID credentials")

func (s *SetupService) SetAcoustIDKeys(ctx context.Context, applicationKey, userKey *string) error {
	if applicationKey == nil && userKey == nil {
		return ErrAcoustIDKeysIncomplete
	}
	pair, err := s.registry.ReadAcoustIDCredentials(ctx)
	if err != nil {
		return errors.New("cannot read AcoustID configuration")
	}
	saved := pair
	if applicationKey != nil && userKey != nil &&
		(strings.TrimSpace(pair.ApplicationKey) != "" || strings.TrimSpace(pair.UserKey) != "") &&
		*applicationKey != pair.ApplicationKey && *userKey != pair.UserKey {
		return ErrAcoustIDKeysIncomplete
	}
	if applicationKey != nil {
		pair.ApplicationKey = *applicationKey
	}
	if userKey != nil {
		pair.UserKey = *userKey
	}
	if !pair.ValidKeys() || strings.IndexFunc(pair.ApplicationKey, unicode.IsControl) >= 0 || strings.IndexFunc(pair.UserKey, unicode.IsControl) >= 0 {
		return ErrAcoustIDKeysIncomplete
	}
	if s.acoustIDVerifier == nil {
		return ErrAcoustIDKeyValidationUnavailable
	}
	probe := guardAcoustIDSnapshot(ctx, s.registry, saved)
	if err := s.acoustIDVerifier.VerifyKeys(probe, pair.ApplicationKey, pair.UserKey); err != nil {
		switch {
		case errors.Is(err, acoustid.ErrCredentialsChanged):
			return settings.ErrAcoustIDConfigurationChanged
		case errors.Is(err, acoustid.ErrApplicationKeyRejected), errors.Is(err, acoustid.ErrUserKeyRequired), errors.Is(err, acoustid.ErrKeysRejected):
			return ErrAcoustIDKeyRejected
		case errors.Is(err, acoustid.ErrInvalidInput):
			return ErrAcoustIDKeysIncomplete
		default:
			return ErrAcoustIDKeyValidationUnavailable
		}
	}
	// The network probe must not hold the settings lock. Reject a concurrent
	// edit instead of overwriting the partner key with our earlier snapshot.
	err = s.registry.SaveAcoustIDCredentials(ctx, pair.Revision, pair.ApplicationKey, pair.UserKey)
	if errors.Is(err, settings.ErrAcoustIDConfigurationChanged) {
		return settings.ErrAcoustIDConfigurationChanged
	}
	if err != nil {
		return errors.New("cannot save AcoustID configuration")
	}
	return nil
}

func (s *SetupService) DeleteAcoustIDUserKey(ctx context.Context) error {
	return s.registry.DeleteAcoustIDUserKey(ctx)
}

func (s *SetupService) DeleteAcoustIDApplicationKey(ctx context.Context) error {
	if err := s.registry.DeleteAcoustIDApplicationKey(ctx); err != nil {
		return fmt.Errorf("delete AcoustID application key: %w", err)
	}
	return nil
}

func (s *SetupService) SetGitHubToken(ctx context.Context, token string) error {
	if len(token) == 0 || len(token) > 512 || token != strings.TrimSpace(token) || strings.IndexFunc(token, unicode.IsControl) >= 0 || strings.ContainsAny(token, " \t") {
		return ErrGitHubTokenMalformed
	}
	checker := s.githubTokenChecker
	if checker == nil {
		checker = tools.NewGitHubTokenChecker(nil)
	}
	if err := checker.Check(ctx, token); err != nil {
		if errors.Is(err, tools.ErrGitHubTokenRejected) {
			return ErrGitHubTokenRejected
		}
		var rateLimit *tools.GitHubRateLimitError
		if errors.As(err, &rateLimit) {
			return fmt.Errorf("%w: %v", ErrGitHubTokenRateLimited, rateLimit)
		}
		return ErrGitHubTokenValidationUnavailable
	}
	return s.registry.SetGitHubToken(ctx, token)
}

func (s *SetupService) DeleteGitHubToken(ctx context.Context) error {
	return s.registry.DeleteGitHubToken(ctx)
}

type PathValidation struct {
	ToolsDirectory             string
	OutputDirectory            string
	OutputCaseSensitive        bool
	OutputUnicodeNormalization string
}

type DirectoryListing struct {
	CurrentPath string
	ParentPath  string
	Roots       []string
	Directories []string
	Offset      int
	NextOffset  *int
}

type SetupService struct {
	store              settings.Store
	registry           *settings.Registry
	platform           settings.PlatformState
	musicbrainzClient  musicbrainz.Checker
	installations      InstallationLookup
	outputReset        *OutputReset
	githubTokenChecker GitHubTokenChecker
	acoustIDVerifier   AcoustIDKeyVerifier
	genreCatalog       setupGenreCatalog
}

type setupGenreCatalog interface {
	SetupState(context.Context, string, bool) (GenreCatalogSetupState, error)
	StartSetupRefresh(context.Context, string) (OperationSnapshot, error)
}

func (s *SetupService) WithGenreCatalog(catalog setupGenreCatalog) *SetupService {
	s.genreCatalog = catalog
	return s
}

type GitHubTokenChecker interface {
	Check(context.Context, string) error
}

func (s *SetupService) WithAcoustIDVerifier(verifier AcoustIDKeyVerifier) *SetupService {
	s.acoustIDVerifier = verifier
	return s
}

func (s *SetupService) WithOutputReset(outputReset *OutputReset) *SetupService {
	s.outputReset = outputReset
	if outputReset != nil {
		outputReset.registry = s.registry
	}
	return s
}

type InstallationLookup interface {
	GetInstallation(context.Context, uuid.UUID) (*persistence.ToolInstallation, error)
	ListInstallations(context.Context, string, string, string) ([]persistence.ToolInstallation, error)
}

func NewSetup(store settings.Store, registry *settings.Registry, platform settings.PlatformState, installations InstallationLookup, checker musicbrainz.Checker) *SetupService {
	return &SetupService{
		store:             store,
		registry:          registry,
		platform:          platform,
		musicbrainzClient: checker,
		installations:     installations,
	}
}

// SetupCompleted reports whether first-run Setup is complete. Route guards use
// this narrow read instead of the full state and its configuration health probes.
func (s *SetupService) SetupCompleted(ctx context.Context) (bool, error) {
	return s.registry.SetupCompleted(ctx)
}

// PlatformState returns the platform state frozen when the service started.
func (s *SetupService) PlatformState() settings.PlatformState {
	return s.platform
}

func (s *SetupService) State(ctx context.Context) (SetupState, error) {
	return s.state(ctx, false)
}

// BrowseDirectories lists existing directories only. It never creates
// directories and never probes paths for writability.
func (s *SetupService) BrowseDirectories(ctx context.Context, path string, offset, limit int) (listing DirectoryListing, resultErr error) {
	if offset < 0 || limit < 1 || limit > 200 {
		return DirectoryListing{}, fmt.Errorf("invalid directory listing page")
	}
	if err := ctx.Err(); err != nil {
		return DirectoryListing{}, err
	}
	if path == "" {
		root, err := defaultBrowseRoot()
		if err != nil {
			return DirectoryListing{}, err
		}
		path = root
	}
	if !filepath.IsAbs(path) {
		return DirectoryListing{}, fmt.Errorf("path must be absolute")
	}
	current, err := settings.NormalizePath(path)
	if err != nil {
		return DirectoryListing{}, fmt.Errorf("normalize directory: %w", err)
	}
	info, err := os.Stat(current)
	if err != nil || !info.IsDir() {
		return DirectoryListing{}, fmt.Errorf("directory is unavailable")
	}
	directory, err := os.Open(current)
	if err != nil {
		return DirectoryListing{}, fmt.Errorf("read directory: %w", err)
	}
	defer func() {
		if err := directory.Close(); err != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("close directory: %w", err))
		}
	}()
	const scanLimit = 1000
	const batchSize = 100
	remainingOffset := offset
	for remainingOffset > 0 {
		if err := ctx.Err(); err != nil {
			return DirectoryListing{}, err
		}
		batch, readErr := directory.ReadDir(min(batchSize, remainingOffset))
		remainingOffset -= len(batch)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return DirectoryListing{}, fmt.Errorf("read directory: %w", readErr)
		}
		if errors.Is(readErr, io.EOF) && remainingOffset > 0 {
			return DirectoryListing{}, fmt.Errorf("directory listing offset is unavailable")
		}
		if len(batch) == 0 && remainingOffset > 0 {
			return DirectoryListing{}, fmt.Errorf("directory listing offset is unavailable")
		}
	}
	if err := ctx.Err(); err != nil {
		return DirectoryListing{}, err
	}
	directories := make([]string, 0, limit)
	scanned := 0
	var next *int
	for scanned < scanLimit && len(directories) < limit {
		if err := ctx.Err(); err != nil {
			return DirectoryListing{}, err
		}
		batch, readErr := directory.ReadDir(min(batchSize, scanLimit-scanned))
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return DirectoryListing{}, fmt.Errorf("read directory: %w", readErr)
		}
		for _, entry := range batch {
			scanned++
			child := filepath.Join(current, entry.Name())
			isDirectory := entry.IsDir()
			if !isDirectory && entry.Type()&os.ModeSymlink != 0 {
				if err := ctx.Err(); err != nil {
					return DirectoryListing{}, err
				}
				info, statErr := os.Stat(child)
				isDirectory = statErr == nil && info.IsDir()
			}
			if isDirectory {
				directories = append(directories, child)
			}
			if len(directories) == limit {
				break
			}
		}
		if len(directories) == limit {
			n := offset + scanned
			next = &n
			break
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
	}
	if next == nil && scanned == scanLimit {
		n := offset + scanned
		next = &n
	}
	parent := filepath.Dir(current)
	roots := []string{string(filepath.Separator)}
	if runtime.GOOS == "windows" {
		roots = roots[:0]
		for drive := 'A'; drive <= 'Z'; drive++ {
			root := string(drive) + ":\\"
			if _, err := os.Stat(root); err == nil {
				roots = append(roots, root)
			}
		}
	}
	return DirectoryListing{CurrentPath: current, ParentPath: parent, Roots: roots, Directories: directories, Offset: offset, NextOffset: next}, nil
}

// defaultBrowseRoot returns the top of the native filesystem: the bare
// separator on Unix-like systems and the working directory's volume on Windows,
// where a bare separator is not an absolute path.
func defaultBrowseRoot() (string, error) {
	separator := string(filepath.Separator)
	if runtime.GOOS != "windows" {
		return separator, nil
	}
	workingDirectory, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("determine default directory: %w", err)
	}
	return filepath.VolumeName(workingDirectory) + separator, nil
}

func (s *SetupService) state(ctx context.Context, completing bool) (SetupState, error) {
	completed, err := s.registry.SetupCompleted(ctx)
	if err != nil {
		return SetupState{}, err
	}
	runtimeSettings, err := s.registry.ReadRuntimeSettings(ctx)
	if err != nil {
		return SetupState{}, fmt.Errorf("read setup runtime settings: %w", err)
	}
	// Validate the same values that Complete later compares under database locks.
	health := settings.ConfigurationHealth{Healthy: true}
	if s.platform.Diagnostic {
		health.Healthy = false
		health.Problems = append(health.Problems, s.platform.Reason)
	}
	for _, required := range []struct{ key, value string }{
		{settings.ToolsDirectoryKey, runtimeSettings.ToolsDirectory},
		{settings.OutputDirectoryKey, runtimeSettings.OutputDirectory},
		{settings.PublicationFormatKey, runtimeSettings.PublicationFormat},
		{settings.ActiveFFmpegInstallationKey, runtimeSettings.ActiveFFmpegInstallation},
		{settings.ActiveFPCalcInstallationKey, runtimeSettings.ActiveFPCalcInstallation},
	} {
		if required.value == "" {
			health.Healthy = false
			health.Problems = append(health.Problems, "missing or invalid "+required.key)
		}
	}
	if !s.platform.Platform.Supported() {
		health.Healthy = false
		health.Problems = append(health.Problems, "unsupported instance platform")
	}
	for _, required := range []struct {
		packageKind string
		id          string
	}{
		{packageKind: "ffmpeg", id: runtimeSettings.ActiveFFmpegInstallation},
		{packageKind: "fpcalc", id: runtimeSettings.ActiveFPCalcInstallation},
	} {
		if s.installations == nil {
			health.Healthy = false
			health.Problems = append(health.Problems, required.packageKind+" installation validation unavailable")
			continue
		}
		id, parseErr := uuid.Parse(required.id)
		if parseErr != nil {
			health.Healthy = false
			health.Problems = append(health.Problems, "active "+required.packageKind+" installation is invalid")
			continue
		}
		installation, err := s.installations.GetInstallation(ctx, id)
		if err != nil {
			health.Healthy = false
			health.Problems = append(health.Problems, "active "+required.packageKind+" installation is unavailable")
			continue
		}
		if installation.PackageKind != required.packageKind ||
			installation.PlatformGOOS != s.platform.Platform.GOOS ||
			installation.PlatformGOARCH != s.platform.Platform.GOARCH ||
			installation.State != "ready" {
			health.Healthy = false
			health.Problems = append(health.Problems, "active "+required.packageKind+" installation is not ready for this platform")
			continue
		}
		var versions map[string]string
		if installation.VerifiedAt == nil || json.Unmarshal(installation.ExecutableVerificationOutput, &versions) != nil {
			health.Healthy = false
			health.Problems = append(health.Problems, "active "+required.packageKind+" installation has no verified executables")
			continue
		}
		for _, name := range tools.ExpectedExecutables(tools.PackageKind(required.packageKind), s.platform.Platform.GOOS) {
			if strings.TrimSpace(versions[name]) == "" {
				health.Healthy = false
				health.Problems = append(health.Problems, "active "+required.packageKind+" installation has no verified "+name)
			}
		}
	}
	if !completing && runtimeSettings.MusicBrainzVerifiedAt == nil {
		health.Healthy = false
		health.Problems = append(health.Problems, "musicbrainz not verified")
	}
	if runtimeSettings.ToolsDirectory != "" && runtimeSettings.OutputDirectory != "" &&
		settings.PathsOverlap(runtimeSettings.ToolsDirectory, runtimeSettings.OutputDirectory) {
		health.Healthy = false
		health.Problems = append(health.Problems, "tools directory overlaps output directory")
	}
	if runtimeSettings.ToolsDirectory != "" {
		info, err := os.Stat(runtimeSettings.ToolsDirectory)
		if err != nil || !info.IsDir() || settings.ProbeWritable(runtimeSettings.ToolsDirectory) != nil {
			health.Healthy = false
			health.Problems = append(health.Problems, "tools directory is unavailable or not writable")
		}
	}
	if runtimeSettings.OutputDirectory != "" {
		info, err := os.Stat(runtimeSettings.OutputDirectory)
		if err != nil || !info.IsDir() {
			health.Healthy = false
			health.Problems = append(health.Problems, "output directory is unavailable")
		} else {
			// Runtime settings already identify the approved output root. It may
			// contain reset-created areas or published files before setup completes.
			current, probeErr := settings.ProbeOutputDirectory(runtimeSettings.OutputDirectory, false)
			if probeErr != nil {
				health.Healthy = false
				health.Problems = append(health.Problems, "output directory is not ready")
			} else if runtimeSettings.OutputCaseSensitive == nil || runtimeSettings.OutputUnicodeNormalization == "" {
				health.Healthy = false
				health.Problems = append(health.Problems, "output filesystem semantics are missing")
			} else if current.CaseSensitive != *runtimeSettings.OutputCaseSensitive ||
				current.UnicodeNormalization != runtimeSettings.OutputUnicodeNormalization {
				health.Healthy = false
				health.Problems = append(health.Problems, "output filesystem semantics changed")
			}
		}
	}
	catalog := GenreCatalogSetupState{Status: "idle"}
	if !completed && s.genreCatalog != nil {
		catalog, err = s.genreCatalog.SetupState(ctx, runtimeSettings.MusicBrainzConfigIdentity, runtimeSettings.MusicBrainzVerifiedAt != nil)
		if err != nil {
			return SetupState{}, fmt.Errorf("read setup genre catalog readiness: %w", err)
		}
	}
	return SetupState{
		Completed: completed, ConfigurationHealth: health, Platform: s.platform,
		Runtime: runtimeSettings, GenreCatalog: catalog,
	}, nil
}

// RuntimeUpdateRequest is a presence-aware request to update runtime settings.
// Nil fields are preserved; supplied values follow the same validation and
// transaction path as setup runtime updates.
type RuntimeUpdateRequest struct {
	ToolsDirectory                *string
	WorkDirectory                 *string
	OutputDirectory               *string
	PublicationFormat             *string
	PublicationPathTemplate       *string
	PublicationRemoveSources      *bool
	PublicationAutoCompleteAlbums *bool
	SourceFileConcurrency         *int
	MatchingPairThreshold         *float64
	Expected                      *settings.RuntimeSettingsExpected
}

// SaveRuntimeUpdate saves all supplied runtime values atomically.
func (s *SetupService) SaveRuntimeUpdate(ctx context.Context, request RuntimeUpdateRequest) error {
	return s.saveRuntimeRequest(ctx, request)
}

func (s *SetupService) saveRuntimeRequest(ctx context.Context, request RuntimeUpdateRequest) error {
	toolsDirectory, outputDirectory, publicationFormat := request.ToolsDirectory, request.OutputDirectory, request.PublicationFormat
	update := settings.RuntimeUpdate{}
	update.WorkDirectory = request.WorkDirectory
	update.Expected = request.Expected
	currentTools, hasTools, err := s.registry.GetToolsDirectory(ctx)
	if err != nil {
		return fmt.Errorf("get tools directory: %w", err)
	}
	currentOutput, hasOutput, err := s.registry.GetOutputDirectory(ctx)
	if err != nil {
		return fmt.Errorf("get output directory: %w", err)
	}
	expectedTools, expectedOutput := currentTools, currentOutput
	if !hasTools {
		expectedTools = ""
	}
	if !hasOutput {
		expectedOutput = ""
	}
	if request.Expected != nil {
		if request.Expected.ToolsDirectory != nil {
			expectedTools = *request.Expected.ToolsDirectory
		}
		if request.Expected.OutputDirectory != nil {
			expectedOutput = *request.Expected.OutputDirectory
		}
	}
	update.ExpectedToolsDirectory = &expectedTools
	update.ExpectedOutputDirectory = &expectedOutput
	if publicationFormat != nil && *publicationFormat != "" {
		update.PublicationFormat = publicationFormat
	}
	update.PublicationPathTemplate = request.PublicationPathTemplate
	update.PublicationRemoveSources = request.PublicationRemoveSources
	update.PublicationAutoCompleteAlbums = request.PublicationAutoCompleteAlbums
	update.SourceFileConcurrency = request.SourceFileConcurrency
	update.MatchingPairThreshold = request.MatchingPairThreshold
	if toolsDirectory != nil {
		if *toolsDirectory == "" {
			return fmt.Errorf("tools directory is required")
		}
		normalized, err := settings.NormalizePath(*toolsDirectory)
		if err != nil {
			return fmt.Errorf("tools directory: %w", err)
		}
		if err := settings.ProbeWritable(normalized); err != nil {
			return fmt.Errorf("tools directory: %w", err)
		}
		if hasTools && normalized != currentTools {
			if s.installations == nil {
				return fmt.Errorf("tools directory changes require the managed-tools move service")
			}
			installed, err := s.installations.ListInstallations(ctx, "", "", "")
			if err != nil {
				return fmt.Errorf("check managed installations: %w", err)
			}
			if len(installed) != 0 {
				return fmt.Errorf("tools directory cannot change while installations exist; use the move operation")
			}
		}
		currentTools, hasTools = normalized, true
		update.ToolsDirectory = &normalized
	}
	if outputDirectory != nil {
		if *outputDirectory == "" {
			return fmt.Errorf("output directory is required")
		}
		normalized, err := settings.NormalizePath(*outputDirectory)
		if err != nil {
			return fmt.Errorf("output directory: %w", err)
		}
		currentOutput, hasOutput = normalized, true
		update.OutputDirectory = &normalized
		if normalized != expectedOutput || request.Expected != nil {
			if s.outputReset == nil {
				return fmt.Errorf("output directory updates require the durable output reset service")
			}
			_, err = s.outputReset.ResetRuntime(ctx, expectedTools, expectedOutput, normalized, update)
			return err
		}
		semantics, err := settings.ProbeOutputDirectory(normalized, false)
		if err != nil {
			return fmt.Errorf("output directory semantics: %w", err)
		}
		update.OutputCaseSensitive = &semantics.CaseSensitive
		update.OutputUnicodeNormalization = &semantics.UnicodeNormalization
	}
	if hasTools && hasOutput && settings.PathsOverlap(currentTools, currentOutput) {
		return fmt.Errorf("tools directory overlaps with output directory")
	}
	return s.registry.UpdateRuntime(ctx, update)
}

// ValidatePaths checks proposed paths without changing runtime settings or
// creating missing directories. Empty arguments use the saved paths.
func (s *SetupService) ValidatePaths(ctx context.Context, toolsDir, outputDir string) (PathValidation, error) {
	savedTools, _, err := s.registry.GetToolsDirectory(ctx)
	if err != nil {
		return PathValidation{}, fmt.Errorf("read tools directory: %w", err)
	}
	savedOutput, _, err := s.registry.GetOutputDirectory(ctx)
	if err != nil {
		return PathValidation{}, fmt.Errorf("read output directory: %w", err)
	}
	if toolsDir == "" {
		toolsDir = savedTools
	}
	if outputDir == "" {
		outputDir = savedOutput
	}
	if toolsDir == "" {
		return PathValidation{}, fmt.Errorf("tools directory is required")
	}
	if outputDir == "" {
		return PathValidation{}, fmt.Errorf("output directory is required")
	}
	toolsPath, err := settings.NormalizePath(toolsDir)
	if err != nil {
		return PathValidation{}, fmt.Errorf("tools directory: %w", err)
	}
	outputPath, err := settings.NormalizePath(outputDir)
	if err != nil {
		return PathValidation{}, fmt.Errorf("output directory: %w", err)
	}
	if settings.PathsOverlap(toolsPath, outputPath) {
		return PathValidation{}, fmt.Errorf("tools directory overlaps output directory")
	}
	toolsProbe, _, err := existingProbeDirectory(toolsPath)
	if err != nil {
		return PathValidation{}, fmt.Errorf("tools directory: %w", err)
	}
	if err := settings.ProbeWritable(toolsProbe); err != nil {
		return PathValidation{}, fmt.Errorf("tools directory is not writable or creatable: %w", err)
	}
	outputProbe, exists, err := existingProbeDirectory(outputPath)
	if err != nil {
		return PathValidation{}, fmt.Errorf("output directory: %w", err)
	}
	savedOutputPath := ""
	if savedOutput != "" {
		savedOutputPath, err = settings.NormalizePath(savedOutput)
		if err != nil {
			return PathValidation{}, fmt.Errorf("read saved output directory: %w", err)
		}
	}
	semantics, err := settings.ProbeOutputDirectory(outputProbe, exists && outputPath != savedOutputPath)
	if err != nil {
		return PathValidation{}, fmt.Errorf("output directory is not writable or empty or semantics could not be probed: %w", err)
	}
	return PathValidation{
		ToolsDirectory:             toolsPath,
		OutputDirectory:            outputPath,
		OutputCaseSensitive:        semantics.CaseSensitive,
		OutputUnicodeNormalization: semantics.UnicodeNormalization,
	}, nil
}

func existingProbeDirectory(path string) (string, bool, error) {
	for current := path; ; current = filepath.Dir(current) {
		info, err := os.Stat(current)
		if err == nil {
			if !info.IsDir() {
				return "", false, fmt.Errorf("path is not a directory")
			}
			return current, current == path, nil
		}
		if !os.IsNotExist(err) || current == filepath.Dir(current) {
			return "", false, fmt.Errorf("inspect directory: %w", err)
		}
	}
}

// CheckMusicBrainz verifies connectivity to the configured MusicBrainz endpoint
// and saves the verification timestamp on success.
func (s *SetupService) CheckMusicBrainz(ctx context.Context) error {
	config, err := s.registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		return fmt.Errorf("failed to load MusicBrainz config: %w", err)
	}
	return s.checkMusicBrainz(ctx, config)
}

func (s *SetupService) CheckSetupMusicBrainz(ctx context.Context, identity string) error {
	if identity == "" {
		return ErrSettingsConflict
	}
	return s.CheckMusicBrainzWithIdentity(ctx, identity)
}

func (s *SetupService) CheckMusicBrainzWithIdentity(ctx context.Context, identity string) error {
	config, err := s.registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		return fmt.Errorf("read setup MusicBrainz configuration: %w", err)
	}
	if config.Identity != identity {
		return ErrSettingsConflict
	}
	return s.checkMusicBrainz(ctx, config)
}

func (s *SetupService) checkMusicBrainz(ctx context.Context, config settings.MusicBrainzConfig) error {
	result, err := s.checkMusicBrainzConnectivity(ctx, config)
	if err != nil {
		return err
	}
	if !result.Success {
		if result.AuthenticationRejected {
			return ErrMusicBrainzAuthenticationRejected
		}
		return fmt.Errorf("MusicBrainz connectivity check failed: %s", result.Error)
	}

	if err := s.registry.SetMusicBrainzVerified(ctx, config); err != nil {
		return fmt.Errorf("failed to save verification result: %w", err)
	}

	return nil
}

func (s *SetupService) checkMusicBrainzConnectivity(ctx context.Context, config settings.MusicBrainzConfig) (musicbrainz.CheckResult, error) {
	if client, ok := s.musicbrainzClient.(*musicbrainz.Client); s.musicbrainzClient == nil || (ok && client == nil) {
		return musicbrainz.CheckResult{}, errors.New("MusicBrainz connectivity checker is unavailable")
	}
	auth, err := s.registry.ReadMusicBrainzBasicAuth(ctx, config)
	if err != nil {
		return musicbrainz.CheckResult{}, fmt.Errorf("read MusicBrainz credentials: %w", err)
	}
	if checker, ok := s.musicbrainzClient.(interface {
		CheckConnectivityWithBasicAuth(context.Context, string, string, musicbrainz.BasicAuth) musicbrainz.CheckResult
	}); ok {
		return checker.CheckConnectivityWithBasicAuth(ctx, config.Mode, config.BaseURL, auth), nil
	}
	if config.BasicAuthConfigured {
		return musicbrainz.CheckResult{}, fmt.Errorf("authenticated MusicBrainz checker is unavailable")
	}
	return s.musicbrainzClient.CheckConnectivity(ctx, config.Mode, config.BaseURL), nil
}

func (s *SetupService) SaveMusicBrainz(ctx context.Context, mode, baseURL string, updates ...settings.SetupMusicBrainzAuthUpdate) (string, error) {
	identity, err := s.registry.SetSetupMusicBrainzConfig(ctx, mode, baseURL, updates...)
	if err != nil {
		return "", fmt.Errorf("save setup MusicBrainz settings: %w", err)
	}
	return identity, nil
}

func (s *SetupService) StartGenreCatalogRefresh(ctx context.Context, identity string) (OperationSnapshot, error) {
	if s.genreCatalog == nil {
		return OperationSnapshot{}, fmt.Errorf("setup genre catalog is unavailable")
	}
	return s.genreCatalog.StartSetupRefresh(ctx, identity)
}

func (s *SetupService) SaveMusicBrainzSettingsWithIdentity(ctx context.Context, mode, baseURL *string, expected settings.MusicBrainzSettingsExpected, throttle *bool, delaySeconds *float64, edit *settings.MusicBrainzBasicAuthEdit) (string, error) {
	identity, err := s.registry.UpdateMusicBrainzSettingsWithIdentity(ctx, expected, mode, baseURL, throttle, delaySeconds, edit)
	if err != nil {
		return "", fmt.Errorf("save MusicBrainz settings: %w", err)
	}
	return identity, nil
}

func (s *SetupService) SetLRCLIBEnabled(ctx context.Context, enabled bool) error {
	if err := s.registry.SetLRCLIBEnabled(ctx, enabled); err != nil {
		return fmt.Errorf("save LRCLIB setting: %w", err)
	}
	return nil
}

func (s *SetupService) SetLogLevel(ctx context.Context, level string) error {
	if err := s.registry.SetLogLevel(ctx, level); err != nil {
		return fmt.Errorf("save log level: %w", err)
	}
	return nil
}

func (s *SetupService) Complete(ctx context.Context, identity string) error {
	if s.platform.Diagnostic || !s.platform.Platform.Supported() {
		return fmt.Errorf("setup is unavailable for the current platform")
	}
	state, err := s.state(ctx, true)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSetupStateUnavailable, err)
	}
	if !state.ConfigurationHealth.Healthy {
		return fmt.Errorf("setup requirements are not met: %s", strings.Join(state.ConfigurationHealth.Problems, ", "))
	}
	config, err := s.registry.GetMusicBrainzConfig(ctx)
	if err != nil {
		return fmt.Errorf("read MusicBrainz configuration: %w", err)
	}
	if identity == "" || config.Identity != identity {
		return ErrSettingsConflict
	}
	if config.VerifiedAt == nil || (s.genreCatalog != nil && (!state.GenreCatalog.Ready || state.Runtime.MusicBrainzConfigIdentity != identity)) {
		return settings.ErrSetupGenreCatalogNotReady
	}
	result, err := s.checkMusicBrainzConnectivity(ctx, config)
	if err != nil {
		return err
	}
	if !result.Success {
		if result.AuthenticationRejected {
			return ErrMusicBrainzAuthenticationRejected
		}
		return fmt.Errorf("MusicBrainz connectivity check failed: %s", result.Error)
	}
	// Re-probe after the potentially slow request, against the exact paths
	// whose saved values the commit will lock and compare.
	if err := settings.ProbeWritable(state.Runtime.ToolsDirectory); err != nil {
		return fmt.Errorf("tools directory is not writable: %w", err)
	}
	semantics, err := settings.ProbeOutputDirectory(state.Runtime.OutputDirectory, false)
	if err != nil {
		return fmt.Errorf("output directory is not ready: %w", err)
	}
	if state.Runtime.OutputCaseSensitive == nil || semantics.CaseSensitive != *state.Runtime.OutputCaseSensitive ||
		semantics.UnicodeNormalization != state.Runtime.OutputUnicodeNormalization {
		return fmt.Errorf("output filesystem semantics changed")
	}
	return s.registry.CompleteSetupIfCurrent(ctx, s.platform.Platform, state.Runtime, config)
}

func (s *SetupService) GetMediaPolicy(ctx context.Context) (domain.MediaPolicy, error) {
	return s.registry.GetMediaPolicy(ctx)
}

func (s *SetupService) SetMediaPolicy(ctx context.Context, policy domain.MediaPolicy) error {
	return s.registry.SetMediaPolicy(ctx, policy)
}
