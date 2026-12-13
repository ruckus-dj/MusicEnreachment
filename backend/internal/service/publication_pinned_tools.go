package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type publicationPinnedToolsRepository interface {
	PublicationToolsForDelivery(context.Context, persistence.PublicationDeliveryGuard) ([]persistence.SourceAnalysisToolSelection, *persistence.ToolInstallation, string, bool, error)
	CheckPublicationDelivery(context.Context, persistence.PublicationDeliveryGuard) (bool, error)
}

// PublicationPinnedToolsResolver resolves only the frozen ffmpeg/ffprobe pair.
// Ready installations are confirmed from their persisted installation record;
// callers cannot silently fall back to PATH/system tools. The runner remains in
// the construction boundary for existing publication command wiring, but it is
// never used to confirm a ready installation.
type PublicationPinnedToolsResolver struct {
	repository publicationPinnedToolsRepository
	runner     tools.CommandRunner
	platform   tools.Platform
}

type PublicationToolExecutables struct {
	FFmpeg  string
	FFprobe string
}

// GuardedPublicationPinnedTools adapts the pair resolver to the staging
// interface, retaining the delivery guard for every lookup.
type GuardedPublicationPinnedTools struct {
	resolver *PublicationPinnedToolsResolver
	guard    persistence.PublicationDeliveryGuard
}

var _ PublicationPinnedTools = (*GuardedPublicationPinnedTools)(nil)

func NewPublicationPinnedToolsResolver(repository publicationPinnedToolsRepository, runner tools.CommandRunner, platform tools.Platform) *PublicationPinnedToolsResolver {
	return &PublicationPinnedToolsResolver{repository: repository, runner: runner, platform: platform}
}

func NewGuardedPublicationPinnedTools(resolver *PublicationPinnedToolsResolver, guard persistence.PublicationDeliveryGuard) *GuardedPublicationPinnedTools {
	if resolver == nil {
		return nil
	}
	return &GuardedPublicationPinnedTools{resolver: resolver, guard: guard}
}

func (adapter *GuardedPublicationPinnedTools) Executable(ctx context.Context, selections []persistence.SourceAnalysisToolSelection, name string) (string, error) {
	if adapter == nil || adapter.resolver == nil {
		return "", fmt.Errorf("publication pinned tools resolver is unavailable")
	}
	pair, valid, err := adapter.resolver.Resolve(ctx, adapter.guard, selections)
	if err != nil {
		return "", err
	}
	if !valid {
		return "", fmt.Errorf("publication pinned tools are unavailable")
	}
	switch name {
	case "ffmpeg":
		return pair.FFmpeg, nil
	case "ffprobe":
		return pair.FFprobe, nil
	default:
		return "", fmt.Errorf("unsupported publication executable %q", name)
	}
}

func (resolver *PublicationPinnedToolsResolver) Resolve(ctx context.Context, guard persistence.PublicationDeliveryGuard, supplied []persistence.SourceAnalysisToolSelection) (PublicationToolExecutables, bool, error) {
	if resolver == nil || resolver.repository == nil || resolver.runner == nil {
		return PublicationToolExecutables{}, false, fmt.Errorf("publication pinned tools require repository and command runner")
	}
	frozen, installation, root, valid, err := resolver.repository.PublicationToolsForDelivery(ctx, guard)
	if err != nil || !valid {
		return PublicationToolExecutables{}, false, err
	}
	if !samePublicationToolSelections(frozen, supplied) {
		return PublicationToolExecutables{}, false, fmt.Errorf("publication tools differ from frozen selections")
	}
	return resolver.resolveHeldSnapshot(ctx, frozen, installation, root, func(ctx context.Context) (bool, error) {
		return resolver.repository.CheckPublicationDelivery(ctx, guard)
	})
}

// resolveHeldSnapshot shares native executable verification between publication
// deliveries and reconciliation producers. The caller must already own durable
// tools-read authority and supply its independent final freshness check.
func (resolver *PublicationPinnedToolsResolver) resolveHeldSnapshot(ctx context.Context, frozen []persistence.SourceAnalysisToolSelection, installation *persistence.ToolInstallation, root string, checkAlive func(context.Context) (bool, error)) (PublicationToolExecutables, bool, error) {
	if resolver == nil || checkAlive == nil {
		return PublicationToolExecutables{}, false, fmt.Errorf("held publication tools require installation confirmation and authority check")
	}
	if !resolver.platform.Supported() || !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return PublicationToolExecutables{}, false, fmt.Errorf("publication tools root or platform is invalid")
	}
	if len(frozen) != 2 {
		return PublicationToolExecutables{}, false, fmt.Errorf("frozen ffmpeg/ffprobe pair is incomplete")
	}
	if installation == nil || installation.State != "ready" || installation.VerifiedAt == nil || installation.PlatformGOOS != resolver.platform.GOOS || installation.PlatformGOARCH != resolver.platform.GOARCH ||
		installation.PackageKind != "ffmpeg" || !filepath.IsAbs(root) {
		return PublicationToolExecutables{}, false, fmt.Errorf("pinned publication installation is not ready for this platform")
	}
	var versions map[string]string
	if err := json.Unmarshal(installation.ExecutableVerificationOutput, &versions); err != nil {
		return PublicationToolExecutables{}, false, fmt.Errorf("pinned publication installation metadata is invalid: %w", err)
	}
	version := installation.Version
	if version == "" {
		return PublicationToolExecutables{}, false, fmt.Errorf("pinned publication installation canonical version is invalid")
	}
	// Both members must be one package installation; the repository holds its
	// package fence while fetching the selection snapshot.
	for _, selection := range frozen {
		banner, ok := tools.VerifiedExecutableVersion(versions, tools.PackageFFmpeg, selection.Executable, resolver.platform.GOOS)
		if selection.InstallationID != installation.ID || selection.PackageKind != "ffmpeg" || selection.RelativePath != filepath.ToSlash(installation.RelativePath) || selection.Executable != "ffmpeg" && selection.Executable != "ffprobe" || !ok || banner != strings.TrimSpace(selection.VersionBanner) || selection.Version != version {
			return PublicationToolExecutables{}, false, fmt.Errorf("invalid frozen publication executable")
		}
	}
	if frozen[0].Executable == frozen[1].Executable {
		return PublicationToolExecutables{}, false, fmt.Errorf("frozen ffmpeg/ffprobe pair is incomplete")
	}
	relative, err := tools.ManagedRelativePath(tools.PackageFFmpeg, installation.ReleaseIdentity)
	if err != nil || filepath.FromSlash(frozen[0].RelativePath) != relative {
		return PublicationToolExecutables{}, false, fmt.Errorf("invalid frozen installation path")
	}
	directory := filepath.Join(root, relative)
	names := [2]string{
		publicationExecutableFileName("ffmpeg", resolver.platform.GOOS),
		publicationExecutableFileName("ffprobe", resolver.platform.GOOS),
	}
	before, err := observePublicationToolPair(ctx, directory, names)
	if err != nil {
		return PublicationToolExecutables{}, false, err
	}
	confirmed, err := tools.ConfirmReadyInstallation(root, tools.ReadyInstallation{
		PackageKind:     tools.PackageFFmpeg,
		ReleaseIdentity: installation.ReleaseIdentity,
		RelativePath:    installation.RelativePath,
		Version:         version,
		GOOS:            resolver.platform.GOOS,
		Evidence:        versions,
	})
	if err != nil || confirmed.Version != version {
		return PublicationToolExecutables{}, false, fmt.Errorf("managed publication package does not match its persisted confirmation: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return PublicationToolExecutables{}, false, err
	}
	stillValid, err := checkAlive(ctx)
	if err != nil || !stillValid {
		return PublicationToolExecutables{}, false, err
	}
	// Reopen the exact registered namespace without following links. The
	// tools-read authority fences app writers; directory metadata is not a
	// version of its children. Compare each regular file's version and bytes.
	after, err := observePublicationToolPair(ctx, directory, names)
	if err != nil {
		return PublicationToolExecutables{}, false, err
	}
	for i := range before {
		if !fileversion.Same(before[i].stamp.SizeBytes, before[i].stamp.MTime, after[i].stamp.SizeBytes, after[i].stamp.MTime) ||
			before[i].mode != after[i].mode || before[i].digest != after[i].digest {
			return PublicationToolExecutables{}, false, fmt.Errorf("managed publication executable changed before return")
		}
	}
	return PublicationToolExecutables{FFmpeg: filepath.Join(directory, names[0]), FFprobe: filepath.Join(directory, names[1])}, true, nil
}

func publicationExecutableFileName(executable, goos string) string {
	if goos == "windows" {
		return executable + ".exe"
	}
	return executable
}

type publicationExecutableVersion struct {
	stamp  fileversion.Stamp
	mode   fs.FileMode
	digest [32]byte
}

func observePublicationToolPair(ctx context.Context, directory string, names [2]string) (versions [2]publicationExecutableVersion, retErr error) {
	dir, err := sourcefs.NewOpener().OpenRoot(ctx, directory)
	if err != nil {
		return versions, fmt.Errorf("open managed publication package directory: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, dir.Close()) }()
	for i, name := range names {
		version, err := observePublicationExecutable(ctx, dir, name)
		if err != nil {
			return versions, fmt.Errorf("verify managed publication executable %s: %w", name, err)
		}
		versions[i] = version
	}
	return versions, nil
}

func observePublicationExecutable(ctx context.Context, dir sourcefs.Directory, name string) (version publicationExecutableVersion, retErr error) {
	file, err := dir.OpenRegular(ctx, name)
	if err != nil {
		return version, err
	}
	defer func() { retErr = errors.Join(retErr, file.Close()) }()
	info, err := file.Stat(ctx)
	if err != nil {
		return version, err
	}
	stamp, ok := fileversion.Observe(info)
	if !ok {
		return version, fmt.Errorf("regular file version is unavailable")
	}
	digest, err := sourcefs.SHA256(ctx, file)
	if err != nil {
		return version, err
	}
	after, err := file.Stat(ctx)
	if err != nil {
		return version, err
	}
	if !stamp.Matches(after) || info.Mode() != after.Mode() {
		return version, fmt.Errorf("file changed while reading")
	}
	return publicationExecutableVersion{stamp: stamp, mode: info.Mode(), digest: digest}, nil
}

func samePublicationToolSelections(left, right []persistence.SourceAnalysisToolSelection) bool {
	if len(left) != len(right) {
		return false
	}
	byExecutable := make(map[string]persistence.SourceAnalysisToolSelection, len(left))
	for _, item := range left {
		if _, exists := byExecutable[item.Executable]; exists {
			return false
		}
		byExecutable[item.Executable] = item
	}
	for _, item := range right {
		selection, exists := byExecutable[item.Executable]
		if !exists || selection != item {
			return false
		}
		delete(byExecutable, item.Executable)
	}
	return len(byExecutable) == 0
}
