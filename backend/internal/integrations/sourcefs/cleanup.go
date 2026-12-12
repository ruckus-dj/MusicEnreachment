package sourcefs

import (
	"context"
	"errors"
	"os"
	"regexp"
)

// ErrRegisteredArtifactChanged indicates the named registered artifact is no
// longer the object the caller observed while reading the staged input.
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

// RemoveRegisteredMatching removes the registered artifact at
// canonicalRelativePath only while the current named regular file is the same
// object described by expected. Callers take expected from the staged input
// handle before closing its readers. A nil expected can only settle absence.
func (cleaner Cleaner) RemoveRegisteredMatching(ctx context.Context, outputRoot, canonicalRelativePath string, expected os.FileInfo) (CleanupOutcome, error) {
	if expected == nil {
		return cleaner.RemoveRegisteredWitness(ctx, outputRoot, canonicalRelativePath, nil)
	}
	if !validRegisteredArtifactPath(canonicalRelativePath) {
		return 0, ErrInvalidPath
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return removeRegistered(ctx, outputRoot, canonicalRelativePath, expected, nil)
}

// RemoveRegisteredWitness settles an absent artifact but unlinks a present
// file only if it matches the durable witness from exclusive creation.
func (Cleaner) RemoveRegisteredWitness(ctx context.Context, outputRoot, canonicalRelativePath string, expected *StagedFileWitness) (CleanupOutcome, error) {
	if !validRegisteredArtifactPath(canonicalRelativePath) {
		return 0, ErrInvalidPath
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if expected == nil {
		expected = &StagedFileWitness{}
	}
	return removeRegistered(ctx, outputRoot, canonicalRelativePath, nil, expected)
}

func checkStagedFileWitness(fd uintptr, expected *StagedFileWitness) error {
	if expected == nil {
		return nil
	}
	if !expected.Valid() {
		return ErrStagedWitnessUnavailable
	}
	actual, err := stagedFileWitness(fd)
	if err != nil {
		return err
	}
	if actual != *expected {
		return ErrRegisteredArtifactChanged
	}
	return nil
}
