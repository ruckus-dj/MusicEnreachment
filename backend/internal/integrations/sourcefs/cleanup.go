package sourcefs

import (
	"context"
	"errors"
	"io/fs"
	"regexp"
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
)

// ErrRegisteredArtifactChanged indicates the expected regular-file version
// could not be established for the named registered artifact.
var ErrRegisteredArtifactChanged = errors.New("sourcefs: registered artifact changed")

// CleanupOutcome describes whether a registered artifact was removed or was
// already absent beneath its managed staging directory.
type CleanupOutcome uint8

const (
	CleanupDeleted CleanupOutcome = iota + 1
	CleanupMissing
)

var registeredArtifactPath = regexp.MustCompile(`^analysis/staging/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func validRegisteredArtifactPath(relativePath string) bool {
	suffix := stagedArtifactSuffix(relativePath)
	return registeredArtifactPath.MatchString(relativePath[:len(relativePath)-len(suffix)])
}

// Cleaner removes only canonical registered staged artifacts from an existing
// managed output root. It never creates directories or prunes parents.
type Cleaner struct{}

// NewCleaner returns the native registered-artifact cleaner.
func NewCleaner() Cleaner { return Cleaner{} }

// RemoveRegisteredVersion settles absence or removes the regular file at the
// registered path if its version matches. The caller must fence application
// writers and authorize the path. An invalid version can only settle absence.
func (Cleaner) RemoveRegisteredVersion(ctx context.Context, outputRoot, canonicalRelativePath string, expected fileversion.Stamp) (CleanupOutcome, error) {
	if !validRegisteredArtifactPath(canonicalRelativePath) {
		return 0, ErrInvalidPath
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	root, err := NewOutputOpener().OpenRoot(ctx, outputRoot)
	if err != nil {
		return 0, err
	}
	defer func() { _ = root.Close() }()
	parent := root
	parts := strings.Split(canonicalRelativePath, "/")
	for _, name := range parts[:len(parts)-1] {
		traversal, ok := parent.(OutputDirectoryTraversal)
		if !ok {
			return 0, ErrUnsupported
		}
		next, err := traversal.OpenExistingDir(ctx, name)
		if errors.Is(err, fs.ErrNotExist) {
			return CleanupMissing, nil
		}
		if err != nil {
			return 0, err
		}
		defer func() { _ = next.Close() }()
		parent = next
	}
	cleanup, ok := parent.(interface {
		removeRegisteredVersion(context.Context, string, fileversion.Stamp) error
	})
	if !ok {
		return 0, ErrUnsupported
	}
	if err := root.Verify(ctx); err != nil {
		return 0, err
	}
	err = cleanup.removeRegisteredVersion(ctx, parts[len(parts)-1], expected)
	if errors.Is(err, fs.ErrNotExist) {
		return CleanupMissing, nil
	}
	if err != nil {
		return 0, err
	}
	return CleanupDeleted, nil
}
