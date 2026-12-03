package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// ReadyInstallation is the persisted confirmation captured when a managed
// package was installed and verified. Ready installations are confirmed from
// this record instead of executing their binaries.
type ReadyInstallation struct {
	PackageKind     PackageKind
	ReleaseIdentity string
	RelativePath    string
	Version         string
	GOOS            string
	Evidence        map[string]string
}

// ConfirmReadyInstallation checks that a ready managed package is still the
// installation recorded in its persisted confirmation. It never executes a
// managed binary and never resolves one from PATH.
func ConfirmReadyInstallation(root string, installation ReadyInstallation) (VerificationResult, error) {
	if !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return VerificationResult{}, fmt.Errorf("tools root is not a normalized absolute path")
	}
	expectedRelative, err := ManagedRelativePath(installation.PackageKind, installation.ReleaseIdentity)
	if err != nil {
		return VerificationResult{}, err
	}
	relative := filepath.Clean(filepath.FromSlash(installation.RelativePath))
	if installation.RelativePath == "" || filepath.IsAbs(installation.RelativePath) || relative != expectedRelative {
		return VerificationResult{}, fmt.Errorf("managed installation path does not match its identity")
	}
	if installation.Version == "" {
		return VerificationResult{}, fmt.Errorf("managed installation has no canonical version")
	}
	canonical, err := CanonicalPackageVersion(installation.Evidence, installation.PackageKind, installation.GOOS)
	if err != nil || canonical != installation.Version {
		return VerificationResult{}, fmt.Errorf("persisted installation confirmation does not match its canonical version")
	}
	for _, name := range ExpectedExecutables(installation.PackageKind, installation.GOOS) {
		banner, ok := VerifiedExecutableVersion(installation.Evidence, installation.PackageKind, strings.TrimSuffix(name, ".exe"), installation.GOOS)
		if !ok || !matchesReleaseVersion(banner, installation.ReleaseIdentity) {
			return VerificationResult{}, fmt.Errorf("persisted installation confirmation does not match its release identity")
		}
	}
	directory := filepath.Join(root, relative)
	if err := rejectSymlinkAncestors(root, directory); err != nil {
		return VerificationResult{}, err
	}
	info, err := os.Lstat(directory)
	if err != nil {
		return VerificationResult{}, fmt.Errorf("inspect managed installation directory: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return VerificationResult{}, fmt.Errorf("managed installation directory is not a real directory")
	}
	for _, name := range ExpectedExecutables(installation.PackageKind, installation.GOOS) {
		path := filepath.Join(directory, name)
		info, err := os.Lstat(path)
		if err != nil {
			return VerificationResult{}, fmt.Errorf("inspect managed executable %s: %w", name, err)
		}
		if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			return VerificationResult{}, fmt.Errorf("managed executable %s is not a regular file", name)
		}
		// Non-executable regular files cannot run on Unix. Windows mode bits do
		// not carry that meaning, so the check follows the host platform.
		if runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
			return VerificationResult{}, fmt.Errorf("managed executable %s is not executable", name)
		}
	}
	return VerificationResult{Version: canonical, Evidence: installation.Evidence}, nil
}

// ConfirmReadyInstallation confirms a managed package using the same persisted
// evidence that installation stored. The context is retained for callers that
// share a lifecycle value between installing and ready operations.
func (l *Lifecycle) ConfirmReadyInstallation(ctx context.Context, root string, installation ReadyInstallation) (VerificationResult, error) {
	if err := ctx.Err(); err != nil {
		return VerificationResult{}, err
	}
	return ConfirmReadyInstallation(root, installation)
}
