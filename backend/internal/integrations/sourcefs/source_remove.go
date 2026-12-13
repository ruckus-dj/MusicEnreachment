package sourcefs

import (
	"context"
	"errors"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
)

var ErrSourceChanged = errors.New("sourcefs: source file changed")

// ErrSourcePathUnavailable identifies a failure to resolve the root or parent
// safely, rather than a missing terminal leaf.
var ErrSourcePathUnavailable = errors.New("sourcefs: source root or parent unavailable")

// SourceRemovalOutcome classifies a native removal attempt. It does not
// authorize removal or treat absence as completion.
type SourceRemovalOutcome uint8

const (
	// SourceRemovalUncertain means the removal attempt did not establish its result.
	SourceRemovalUncertain SourceRemovalOutcome = iota
	// SourceRemovalRemoved means native removal succeeded.
	SourceRemovalRemoved
	// SourceRemovalMissingLeaf means the first no-follow terminal lookup found
	// no leaf under the freshly opened root and parent.
	SourceRemovalMissingLeaf
	// SourceRemovalNotRemoved means the attempt stopped before requesting deletion.
	SourceRemovalNotRemoved
)

// SourceRemover removes one regular source file only when its current size and
// microsecond-resolution mtime still match the recorded source version. This
// helper does not authorize deletion: callers must complete permission,
// borrower, and durable-claim checks first.
//
// The registered path is resolved again before checking and removing the leaf.
// That final walk and removal are not atomic: an ancestor moved after it was
// reopened cannot redirect removal through a link, but may move the held parent
// away from the registered path. On Unix the named leaf can also be replaced
// between its metadata check and unlink.
type SourceRemover struct{}

// Remove checks the root and parent path without following links, validates the
// current terminal object, then removes the named file. The returned error
// retains the native cause, but does not by itself establish leaf absence.
func (remover SourceRemover) Remove(ctx context.Context, rootPath, relativePath string, expectedSize int64, expectedMTime time.Time) error {
	_, err := remover.RemoveWithOutcome(ctx, rootPath, relativePath, expectedSize, expectedMTime)
	return err
}

// RemoveWithOutcome distinguishes successful removal, initial leaf absence,
// failure before deletion, and an uncertain result from a deletion attempt.
func (SourceRemover) RemoveWithOutcome(ctx context.Context, rootPath, relativePath string, expectedSize int64, expectedMTime time.Time) (SourceRemovalOutcome, error) {
	return removeSourceWithOutcome(ctx, NewOpener(), rootPath, relativePath, fileversion.Stamp{
		SizeBytes: expectedSize,
		MTime:     expectedMTime,
	})
}

// Keep removal off the public read-only Directory interface.
type sourceRemovalDirectory interface {
	removeSourceLeaf(context.Context, string, fileversion.Stamp) (SourceRemovalOutcome, error)
}

func removeSourceWithOutcome(ctx context.Context, opener Opener, rootPath, relativePath string, expected fileversion.Stamp) (SourceRemovalOutcome, error) {
	if err := ctx.Err(); err != nil {
		return SourceRemovalNotRemoved, err
	}
	if expected.SizeBytes < 0 {
		return SourceRemovalNotRemoved, ErrInvalidPath
	}
	components, err := validateRelativePath(relativePath, true)
	if err != nil {
		return SourceRemovalNotRemoved, err
	}
	parentPath := components[:len(components)-1]
	initial, err := openSourceRemovalParent(ctx, opener, rootPath, parentPath)
	if err != nil {
		return SourceRemovalNotRemoved, err
	}
	if err := initial.Close(); err != nil {
		return SourceRemovalNotRemoved, err
	}

	// Use a fresh capability, not the result of the initial walk: an earlier
	// handle still works after a rename, but it no longer proves path authority.
	current, err := openSourceRemovalParent(ctx, opener, rootPath, parentPath)
	if err != nil {
		return SourceRemovalNotRemoved, err
	}
	defer func() { _ = current.Close() }()
	parent, ok := current.(sourceRemovalDirectory)
	if !ok {
		return SourceRemovalNotRemoved, ErrUnsupported
	}
	return parent.removeSourceLeaf(ctx, components[len(components)-1], expected)
}

func openSourceRemovalParent(ctx context.Context, opener Opener, rootPath string, parentPath []string) (Directory, error) {
	current, err := opener.OpenRoot(ctx, rootPath)
	if err != nil {
		return nil, sourceRemovalPathError(err)
	}
	for _, component := range parentPath {
		next, openErr := current.OpenDir(ctx, component)
		closeErr := current.Close()
		if openErr != nil {
			return nil, sourceRemovalPathError(openErr)
		}
		if closeErr != nil {
			return nil, errors.Join(closeErr, next.Close())
		}
		current = next
	}
	return current, nil
}

func sourceRemovalPathError(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return errors.Join(ErrSourcePathUnavailable, err)
}
