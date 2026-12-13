//go:build linux || darwin

package sourcefs

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"golang.org/x/sys/unix"
)

type unixOutputOpener struct {
	open func(int, string, int) (int, error)
}

func newPlatformOutputOpener() OutputOpener { return &unixOutputOpener{open: platformOpenChild} }

func outputOpenAt(parent int, name string, flags, mode int) (int, error) {
	return unix.Openat(parent, name, flags, uint32(mode))
}

func (opener *unixOutputOpener) OpenRoot(ctx context.Context, absolute string) (OutputDirectory, error) {
	if absolute == "" || !filepath.IsAbs(absolute) || strings.ContainsRune(absolute, '\x00') {
		return nil, ErrInvalidPath
	}
	clean := filepath.Clean(absolute)
	fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	for _, part := range strings.Split(strings.TrimPrefix(clean, "/"), "/") {
		if part == "" {
			continue
		}
		if err := ctx.Err(); err != nil {
			_ = unix.Close(fd)
			return nil, err
		}
		next, openErr := opener.open(fd, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW)
		_ = unix.Close(fd)
		if openErr != nil {
			return nil, classifyUnixError(openErr, true)
		}
		fd = next
	}
	if err := ctx.Err(); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	return &unixOutputDir{file: os.NewFile(uintptr(fd), "sourcefs-output"), open: opener.open, path: clean, root: true}, nil
}

type unixOutputDir struct {
	mu     sync.Mutex
	file   *os.File
	open   func(int, string, int) (int, error)
	path   string
	root   bool
	closed bool
}

func (d *unixOutputDir) ReadDir(ctx context.Context) ([]Entry, error) {
	return d.readDir(ctx, -1)
}

func (d *unixOutputDir) ReadDirLimit(ctx context.Context, limit int) ([]Entry, error) {
	if limit <= 0 {
		return nil, ErrInvalidPath
	}
	return d.readDir(ctx, limit)
}

func (d *unixOutputDir) readDir(ctx context.Context, limit int) (_ []Entry, resultErr error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, os.ErrClosed
	}
	fd, err := unix.Openat(int(d.file.Fd()), ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	d.mu.Unlock()
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), "sourcefs-output-enumeration")
	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()
	items, err := file.ReadDir(limit)
	if err != nil && (limit <= 0 || !errors.Is(err, io.EOF)) {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entries := make([]Entry, 0, len(items))
	for _, item := range items {
		kind := KindUnknown
		if item.IsDir() {
			kind = KindDir
		} else if item.Type().IsRegular() {
			kind = KindRegular
		} else if item.Type()&os.ModeSymlink != 0 || item.Type() != 0 {
			kind = KindExcluded
		}
		entries = append(entries, Entry{Name: item.Name(), Kind: kind})
	}
	return entries, nil
}

func (d *unixOutputDir) OpenOrCreateDir(ctx context.Context, name string) (OutputDirectory, error) {
	if err := validateComponent(name); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, os.ErrClosed
	}
	parent := int(d.file.Fd())
	if err := unix.Mkdirat(parent, name, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
		d.mu.Unlock()
		return nil, err
	}
	fd, err := d.open(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW)
	d.mu.Unlock()
	if ctxErr := ctx.Err(); ctxErr != nil {
		if fd >= 0 {
			_ = unix.Close(fd)
		}
		return nil, ctxErr
	}
	if err != nil {
		return nil, classifyUnixError(err, true)
	}
	return &unixOutputDir{file: os.NewFile(uintptr(fd), "sourcefs-output-child"), open: d.open}, nil
}

func (d *unixOutputDir) OpenExistingDir(ctx context.Context, name string) (OutputDirectory, error) {
	if err := validateComponent(name); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, os.ErrClosed
	}
	fd, err := d.open(int(d.file.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW)
	d.mu.Unlock()
	if ctxErr := ctx.Err(); ctxErr != nil {
		if fd >= 0 {
			_ = unix.Close(fd)
		}
		return nil, ctxErr
	}
	if err != nil {
		return nil, classifyUnixError(err, true)
	}
	return &unixOutputDir{file: os.NewFile(uintptr(fd), "sourcefs-output-child"), open: d.open}, nil
}

func (d *unixOutputDir) CreateDirExclusive(ctx context.Context, name string) (OutputDirectory, error) {
	return d.CreateDirExclusiveWithMode(ctx, name, 0o700)
}

func (d *unixOutputDir) CreateDirExclusiveWithMode(ctx context.Context, name string, perm fs.FileMode) (OutputDirectory, error) {
	dir, _, err := d.createExclusiveDir(ctx, name, perm, true)
	return dir, err
}

func (d *unixOutputDir) createOwnedDirectory(ctx context.Context, name string) (OutputDirectory, CreationOutcome, error) {
	return d.createExclusiveDir(ctx, name, 0o700, false)
}

func (d *unixOutputDir) createExclusiveDir(ctx context.Context, name string, perm fs.FileMode, legacy bool) (OutputDirectory, CreationOutcome, error) {
	if err := validateOutputComponent(name); err != nil {
		return nil, CreationNotCreated, err
	}
	if err := ctx.Err(); err != nil {
		return nil, CreationNotCreated, err
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, CreationNotCreated, os.ErrClosed
	}
	parent := int(d.file.Fd())
	if err := unix.Mkdirat(parent, name, uint32(perm.Perm())); err != nil {
		d.mu.Unlock()
		if errors.Is(err, unix.EEXIST) {
			return nil, CreationNotCreated, errors.Join(fs.ErrExist, err)
		}
		return nil, CreationNotCreated, err
	}
	// Only mkdirat proves creation. The no-follow open obtains a capability
	// but cannot detect a directory swapped in between the two calls.
	fd, err := d.open(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW)
	d.mu.Unlock()
	ctxErr := ctx.Err()
	if legacy && ctxErr != nil {
		if fd >= 0 {
			_ = unix.Close(fd)
		}
		return nil, CreationCreated, ctxErr
	}
	if err != nil {
		return nil, CreationCreated, classifyUnixError(err, true)
	}
	return &unixOutputDir{file: os.NewFile(uintptr(fd), "sourcefs-output-child"), open: d.open}, CreationCreated, ctxErr
}

// SyncDirectory flushes entry changes through this pinned directory descriptor.
func (d *unixOutputDir) SyncDirectory(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return os.ErrClosed
	}
	if err := unix.Fsync(int(d.file.Fd())); err != nil {
		return err
	}
	return ctx.Err()
}

func (d *unixOutputDir) CreateExclusive(ctx context.Context, name string) (OutputFile, error) {
	file, _, err := d.createExclusiveRegular(ctx, name, true)
	return file, err
}

func (d *unixOutputDir) createOwnedRegular(ctx context.Context, name string) (OutputFile, CreationOutcome, error) {
	return d.createExclusiveRegular(ctx, name, false)
}

func (d *unixOutputDir) createExclusiveRegular(ctx context.Context, name string, legacy bool) (OutputFile, CreationOutcome, error) {
	if err := validateComponent(name); err != nil {
		return nil, CreationNotCreated, err
	}
	if err := ctx.Err(); err != nil {
		return nil, CreationNotCreated, err
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, CreationNotCreated, os.ErrClosed
	}
	fd, err := outputOpenAt(int(d.file.Fd()), name, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0o600)
	d.mu.Unlock()
	outcome := CreationNotCreated
	if err == nil {
		outcome = CreationCreated
	}
	if legacy {
		if ctxErr := ctx.Err(); ctxErr != nil {
			if fd >= 0 {
				_ = unix.Close(fd)
			}
			return nil, outcome, ctxErr
		}
	}
	if err != nil {
		return nil, outcome, classifyUnixError(err, false)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return nil, outcome, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		_ = unix.Close(fd)
		return nil, outcome, ErrNotRegular
	}
	file := &unixOutputFile{file: os.NewFile(uintptr(fd), "sourcefs-output-file")}
	if !legacy {
		return file, outcome, ctx.Err()
	}
	return file, outcome, nil
}

func (d *unixOutputDir) OpenExistingRegular(ctx context.Context, name string) (RegularFile, error) {
	if err := validateUnixMutationComponent(name); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, os.ErrClosed
	}
	fd, err := d.open(int(d.file.Fd()), name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK)
	d.mu.Unlock()
	if err != nil {
		return nil, classifyUnixError(err, false)
	}
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG {
		_ = unix.Close(fd)
		return nil, ErrNotRegular
	}
	if err := ctx.Err(); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	return newRegularFile(os.NewFile(uintptr(fd), "sourcefs-existing-output")), nil
}

func (d *unixOutputDir) SyncExistingRegular(ctx context.Context, name string, expected fs.FileInfo) (result error) {
	if err := validateUnixMutationComponent(name); err != nil {
		return err
	}
	version, ok := fileversion.Observe(expected)
	if !ok {
		return ErrNotRegular
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return os.ErrClosed
	}
	fd, err := d.open(int(d.file.Fd()), name, unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK)
	d.mu.Unlock()
	if err != nil {
		return classifyUnixError(err, false)
	}
	file := os.NewFile(uintptr(fd), "sourcefs-sync-existing-output")
	defer func() { result = errors.Join(result, file.Close()) }()
	actual, err := file.Stat()
	if err != nil {
		return err
	}
	if !version.Matches(actual) {
		return errors.New("sourcefs: output namespace changed")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return file.Sync()
}

func (d *unixOutputDir) RenameNoReplace(ctx context.Context, sourceParent OutputDirectory, sourceName string, targetParent OutputDirectory, targetName string) error {
	if err := validateUnixMutationComponent(sourceName); err != nil {
		return err
	}
	if err := validateUnixMutationComponent(targetName); err != nil {
		return err
	}
	source, ok := sourceParent.(*unixOutputDir)
	if !ok {
		return ErrUnsupported
	}
	target, ok := targetParent.(*unixOutputDir)
	if !ok {
		return ErrUnsupported
	}
	if source == target && sourceName == targetName {
		return ErrInvalidPath
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	sourceFD, err := duplicateOutputDirFD(source)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(sourceFD) }()
	targetFD, err := duplicateOutputDirFD(target)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(targetFD) }()
	// Pin and inspect the source before renaming. O_NONBLOCK prevents a FIFO
	// source from hanging this check; O_NOFOLLOW rejects symlinks, including
	// dangling ones. The pathname can still be swapped after this check, so it
	// does not eliminate races with hostile concurrent directory writers.
	sourceFileFD, err := unix.Openat(sourceFD, sourceName, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return classifyUnixError(err, false)
	}
	var sourceStat unix.Stat_t
	statErr := unix.Fstat(sourceFileFD, &sourceStat)
	if statErr != nil {
		_ = unix.Close(sourceFileFD)
		return statErr
	}
	if sourceStat.Mode&unix.S_IFMT != unix.S_IFREG {
		_ = unix.Close(sourceFileFD)
		return ErrNotRegular
	}
	if err := ctx.Err(); err != nil {
		_ = unix.Close(sourceFileFD)
		return err
	}
	if err := unix.Close(sourceFileFD); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return classifyUnixOutputRenameError(renameNoReplaceNative(sourceFD, sourceName, targetFD, targetName))
}

// AtomicReplaceExisting uses renameat's same-filesystem atomic replacement.
// The version checks are snapshots, not a compare-and-swap against hostile
// concurrent directory writers; managed output directories exclude that actor.
func (d *unixOutputDir) AtomicReplaceExisting(ctx context.Context, sourceParent OutputDirectory, sourceName string, expectedSource fs.FileInfo, targetName string, expectedTarget fs.FileInfo) error {
	if err := validateUnixMutationComponent(sourceName); err != nil {
		return err
	}
	if err := validateUnixMutationComponent(targetName); err != nil {
		return err
	}
	source, ok := sourceParent.(*unixOutputDir)
	if !ok {
		return ErrUnsupported
	}
	sourceVersion, sourceOK := fileversion.Observe(expectedSource)
	targetVersion, targetOK := fileversion.Observe(expectedTarget)
	if !sourceOK || !targetOK {
		return ErrNotRegular
	}
	if source == d && sourceName == targetName {
		return ErrInvalidPath
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	sourceFD, err := duplicateOutputDirFD(source)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(sourceFD) }()
	targetFD, err := duplicateOutputDirFD(d)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(targetFD) }()
	check := func(parent int, name string, expected fileversion.Stamp) error {
		fd, openErr := unix.Openat(parent, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
		if openErr != nil {
			return classifyUnixError(openErr, false)
		}
		file := os.NewFile(uintptr(fd), name)
		defer func() { _ = file.Close() }()
		actual, err := file.Stat()
		if err != nil {
			return err
		}
		if !actual.Mode().IsRegular() {
			return ErrNotRegular
		}
		if !expected.Matches(actual) {
			return errors.New("sourcefs: output namespace changed")
		}
		return nil
	}
	if err := check(sourceFD, sourceName, sourceVersion); err != nil {
		return err
	}
	if err := check(targetFD, targetName, targetVersion); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return classifyUnixOutputRenameError(unix.Renameat(sourceFD, sourceName, targetFD, targetName))
}

func classifyUnixOutputRenameError(err error) error {
	switch {
	case errors.Is(err, unix.EXDEV), errors.Is(err, unix.ENOSYS), errors.Is(err, unix.ENOTSUP):
		return errors.Join(ErrAtomicInstallUnavailable, err)
	default:
		return err
	}
}

// RemoveOwnedRegular checks the named entry without following links and then
// unlinks it relative to this pinned directory. The check and unlink are not
// atomic against hostile concurrent namespace writers.
func (d *unixOutputDir) RemoveOwnedRegular(ctx context.Context, name string, expected fs.FileInfo) error {
	if err := validateUnixMutationComponent(name); err != nil {
		return err
	}
	if expected == nil {
		return ErrInvalidPath
	}
	version, ok := fileversion.Observe(expected)
	if !ok {
		return ErrNotRegular
	}
	return d.removeRegisteredVersion(ctx, name, version)
}

func (d *unixOutputDir) removeRegisteredVersion(ctx context.Context, name string, expected fileversion.Stamp) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return os.ErrClosed
	}
	var child unix.Stat_t
	if err := unix.Fstatat(int(d.file.Fd()), name, &child, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	switch child.Mode & unix.S_IFMT {
	case unix.S_IFLNK:
		return ErrLink
	case unix.S_IFREG:
	default:
		return ErrNotRegular
	}
	childMTime := time.Unix(int64(child.Mtim.Sec), int64(child.Mtim.Nsec))
	if !fileversion.Same(expected.SizeBytes, expected.MTime, child.Size, childMTime) {
		return ErrRegisteredArtifactChanged
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return unix.Unlinkat(int(d.file.Fd()), name, 0)
}

func (d *unixOutputDir) RemoveEmptyChildDir(ctx context.Context, name string) error {
	if err := validateUnixMutationComponent(name); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return os.ErrClosed
	}
	fd, err := d.open(int(d.file.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW)
	if err != nil {
		return classifyUnixError(err, true)
	}
	if err := unix.Close(fd); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return unix.Unlinkat(int(d.file.Fd()), name, unix.AT_REMOVEDIR)
}

func validateUnixMutationComponent(name string) error {
	if err := validateOutputComponent(name); err != nil {
		return err
	}
	if strings.ContainsRune(name, ':') {
		return ErrInvalidPath
	}
	return nil
}

func duplicateOutputDirFD(d *unixOutputDir) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return -1, os.ErrClosed
	}
	fd, err := unix.Dup(int(d.file.Fd()))
	if err != nil {
		return -1, err
	}
	unix.CloseOnExec(fd)
	return fd, nil
}

func (d *unixOutputDir) Stat(ctx context.Context) (fs.FileInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, os.ErrClosed
	}
	return d.file.Stat()
}

func (d *unixOutputDir) Verify(ctx context.Context) error {
	if !d.root {
		return ErrInvalidPath
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return os.ErrClosed
	}
	current, err := (&unixOutputOpener{open: d.open}).OpenRoot(ctx, d.path)
	if err != nil {
		return err
	}
	return current.Close()
}

func (d *unixOutputDir) VerifyChild(ctx context.Context, name string) error {
	if err := validateOutputComponent(name); err != nil {
		return err
	}
	child, err := d.OpenExistingDir(ctx, name)
	if err != nil {
		return err
	}
	return child.Close()
}

func (d *unixOutputDir) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil
	}
	d.closed = true
	return d.file.Close()
}

type unixOutputFile struct {
	mu     sync.Mutex
	file   *os.File
	closed bool
}

func (f *unixOutputFile) with(ctx context.Context, fn func(*os.File) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return os.ErrClosed
	}
	return fn(f.file)
}
func (f *unixOutputFile) Write(ctx context.Context, data []byte) (int, error) {
	var n int
	err := f.with(ctx, func(file *os.File) error { var e error; n, e = file.Write(data); return e })
	return n, err
}
func (f *unixOutputFile) Sync(ctx context.Context) error {
	return f.with(ctx, func(file *os.File) error { return file.Sync() })
}
func (f *unixOutputFile) Stat(ctx context.Context) (fs.FileInfo, error) {
	var info fs.FileInfo
	err := f.with(ctx, func(file *os.File) error { var e error; info, e = file.Stat(); return e })
	return info, err
}
func (f *unixOutputFile) BorrowRead(ctx context.Context, callback func(*os.File) error) error {
	if callback == nil {
		return ErrInvalidBorrow
	}
	return f.with(ctx, func(file *os.File) error {
		if _, err := file.Seek(0, 0); err != nil {
			return err
		}
		return callback(file)
	})
}
func (f *unixOutputFile) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil
	}
	f.closed = true
	return f.file.Close()
}
