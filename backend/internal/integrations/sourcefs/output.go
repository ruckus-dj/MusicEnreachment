package sourcefs

import (
	"context"
	"errors"
	"io/fs"
	"os"
)

// ErrAtomicInstallUnavailable indicates that the native rename reported a
// cross-volume operation or explicitly reported that the atomic API is unsupported.
var ErrAtomicInstallUnavailable = errors.New("sourcefs: atomic install unavailable")

// OutputOpener safely opens an existing managed output directory by absolute path.
type OutputOpener interface {
	OpenRoot(context.Context, string) (OutputDirectory, error)
}

// OutputDirectory is a pinned, writable directory capability. Unlike Directory,
// it grants creation and mutation rights and is only for managed output trees.
type OutputDirectory interface {
	OpenOrCreateDir(context.Context, string) (OutputDirectory, error)
	CreateDirExclusive(context.Context, string) (OutputDirectory, error)
	CreateExclusive(context.Context, string) (OutputFile, error)
	Stat(context.Context) (fs.FileInfo, error)
	// Verify reopens the configured root without following links.
	Verify(context.Context) error
	// VerifyChild reopens an existing child directory without following links.
	VerifyChild(context.Context, string) error
	Close() error
}

// OutputDirectoryModeCreator creates a child directory exclusively, relative
// to the pinned parent and without following links. Unix applies the umask to
// perm; Windows uses its normal inherited directory permissions.
type OutputDirectoryModeCreator interface {
	CreateDirExclusiveWithMode(ctx context.Context, name string, perm fs.FileMode) (OutputDirectory, error)
}

// OutputDirectoryTraversal is an optional read-only capability for opening an
// existing child directory relative to a pinned output directory.
type OutputDirectoryTraversal interface {
	OpenExistingDir(context.Context, string) (OutputDirectory, error)
}

// OutputDirectoryReader is an optional read-only capability for enumerating
// entries beneath a pinned output directory.
type OutputDirectoryReader interface {
	ReadDir(context.Context) ([]Entry, error)
}

// OutputMutation is an optional capability implemented only by native output
// directories that support handle-relative, no-replace publication operations.
// Keeping it separate avoids requiring test doubles and wrapped capabilities to
// expose mutation primitives they cannot safely implement.
type OutputMutation interface {
	// RenameNoReplace returns an error matching fs.ErrExist when native rename
	// reports a name collision. It may return ErrAtomicInstallUnavailable.
	RenameNoReplace(context.Context, OutputDirectory, string, OutputDirectory, string) error
	OpenExistingRegular(context.Context, string) (RegularFile, error)
}

// OutputExistingLeaseOpener is an optional capability on platforms that
// establish an inheritable exclusive lease at open instead of locking an
// already-open file. It opens only an existing regular entry relative to the
// pinned directory without following links and returns (nil, nil) if busy.
type OutputExistingLeaseOpener interface {
	TryOpenExistingLease(context.Context, string) (RegularFile, error)
}

// OutputRegularFileSync flushes a version-matched file through a writable
// handle opened relative to the pinned output directory. The expected snapshot
// must come from the already-open native file, never from a pathname lookup.
type OutputRegularFileSync interface {
	SyncExistingRegular(context.Context, string, fs.FileInfo) error
}

// OutputAtomicReplace is a separate optional capability for replacing an
// existing regular output with an expected regular candidate. expectedSource
// and expectedTarget must be snapshots taken from open native file handles.
// The caller must have created and verified any required private backup first:
// this operation is not by itself authority to discard the old contents.
// Implementations provide atomic namespace replacement, not hostile-writer CAS.
// Native rename may return an error matching ErrAtomicInstallUnavailable.
type OutputAtomicReplace interface {
	AtomicReplaceExisting(context.Context, OutputDirectory, string, fs.FileInfo, string, fs.FileInfo) error
}

// OutputDirectorySync is an optional capability for flushing directory-entry
// changes through a pinned directory handle. This improves crash durability but
// does not guarantee survival of every filesystem/device power-loss scenario.
type OutputDirectorySync interface {
	SyncDirectory(context.Context) error
}

// OutputCleanup performs nonrecursive removal relative to a pinned directory.
// The caller must fence other application writers and authorize the path.
type OutputCleanup interface {
	// RemoveOwnedRegular requires a snapshot taken from the authorized open
	// regular file; the current entry must be regular and match its version.
	RemoveOwnedRegular(ctx context.Context, name string, expected fs.FileInfo) error
	// RemoveEmptyChildDir is only for a known, application-created directory.
	// It does not establish that authority and will not remove any children.
	RemoveEmptyChildDir(ctx context.Context, name string) error
}

// OutputFile is a newly created regular output file. BorrowRead loans the
// descriptor synchronously from offset zero; the callback must not retain it.
type OutputFile interface {
	Write(context.Context, []byte) (int, error)
	Sync(context.Context) error
	Stat(context.Context) (fs.FileInfo, error)
	BorrowRead(context.Context, func(*os.File) error) error
	Close() error
}

// NewOutputOpener returns the platform's handle-relative managed-output opener.
func NewOutputOpener() OutputOpener { return newPlatformOutputOpener() }
