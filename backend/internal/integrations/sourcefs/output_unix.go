//go:build linux || darwin

package sourcefs

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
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

func (d *unixOutputDir) ReadDir(ctx context.Context) (_ []Entry, resultErr error) {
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
	items, err := file.ReadDir(-1)
	if err != nil {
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
	if err := validateOutputComponent(name); err != nil {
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
	if err := unix.Mkdirat(parent, name, uint32(perm.Perm())); err != nil {
		d.mu.Unlock()
		if errors.Is(err, unix.EEXIST) {
			return nil, errors.Join(fs.ErrExist, err)
		}
		return nil, err
	}
	fd, err := d.open(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW)
	d.mu.Unlock()
	// Once mkdirat succeeds, cancellation or a later open failure must not
	// remove the created entry: ownership is not established by pathname.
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

func (d *unixOutputDir) Identity(ctx context.Context) (DirectoryIdentity, error) {
	if err := ctx.Err(); err != nil {
		return DirectoryIdentity{}, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return DirectoryIdentity{}, os.ErrClosed
	}
	var stat unix.Stat_t
	if err := unix.Fstat(int(d.file.Fd()), &stat); err != nil {
		return DirectoryIdentity{}, err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFDIR {
		return DirectoryIdentity{}, ErrNotDirectory
	}
	return DirectoryIdentity{Platform: runtime.GOOS, Volume: fmt.Sprintf("%d", stat.Dev), FileID: fmt.Sprintf("%d", stat.Ino)}, nil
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
	fd, err := outputOpenAt(int(d.file.Fd()), name, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0o600)
	d.mu.Unlock()
	if ctxErr := ctx.Err(); ctxErr != nil {
		if fd >= 0 {
			_ = unix.Close(fd)
		}
		return nil, ctxErr
	}
	if err != nil {
		return nil, classifyUnixError(err, false)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		_ = unix.Close(fd)
		return nil, ErrNotRegular
	}
	return &unixOutputFile{file: os.NewFile(uintptr(fd), "sourcefs-output-file")}, nil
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
	if expected == nil || !expected.Mode().IsRegular() {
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
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG || !sameUnixFileInfo(expected, &stat) {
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
	return renameNoReplaceNative(sourceFD, sourceName, targetFD, targetName)
}

// AtomicReplaceExisting uses renameat's same-filesystem atomic replacement.
// The identity checks are snapshots, not a compare-and-swap against hostile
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
	if expectedSource == nil || !expectedSource.Mode().IsRegular() || expectedTarget == nil || !expectedTarget.Mode().IsRegular() {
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
	check := func(parent int, name string, expected fs.FileInfo) error {
		fd, openErr := unix.Openat(parent, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
		if openErr != nil {
			return classifyUnixError(openErr, false)
		}
		defer func() { _ = unix.Close(fd) }()
		var stat unix.Stat_t
		if err := unix.Fstat(fd, &stat); err != nil {
			return err
		}
		if stat.Mode&unix.S_IFMT != unix.S_IFREG {
			return ErrNotRegular
		}
		if !sameUnixFileInfo(expected, &stat) {
			return errors.New("sourcefs: output namespace changed")
		}
		return nil
	}
	if err := check(sourceFD, sourceName, expectedSource); err != nil {
		return err
	}
	if err := check(targetFD, targetName, expectedTarget); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return unix.Renameat(sourceFD, sourceName, targetFD, targetName)
}

// RemoveOwnedRegular checks the named entry without following links and then
// unlinks it relative to this pinned directory. The check and unlink are not
// atomic against hostile concurrent namespace writers.
func (d *unixOutputDir) RemoveOwnedRegular(ctx context.Context, name string, expectedParent DirectoryIdentity, expected fs.FileInfo) error {
	if err := validateUnixMutationComponent(name); err != nil {
		return err
	}
	if expected == nil {
		return ErrInvalidPath
	}
	if !expected.Mode().IsRegular() {
		return ErrNotRegular
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return os.ErrClosed
	}
	var parent unix.Stat_t
	if err := unix.Fstat(int(d.file.Fd()), &parent); err != nil {
		return err
	}
	if outputUnixIdentity(parent) != expectedParent {
		return errors.New("sourcefs: output namespace changed")
	}
	var child unix.Stat_t
	if err := unix.Fstatat(int(d.file.Fd()), name, &child, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if child.Mode&unix.S_IFMT != unix.S_IFREG {
		return ErrNotRegular
	}
	childMTime := time.Unix(int64(child.Mtim.Sec), int64(child.Mtim.Nsec))
	if !sameUnixFileInfo(expected, &child) || !fileversion.Same(expected.Size(), expected.ModTime(), child.Size, childMTime) {
		return errors.New("sourcefs: output namespace changed")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return unix.Unlinkat(int(d.file.Fd()), name, 0)
}

func (d *unixOutputDir) RemoveEmptyChildDir(ctx context.Context, name string, expectedParent, expected DirectoryIdentity) error {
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
	var parent unix.Stat_t
	if err := unix.Fstat(int(d.file.Fd()), &parent); err != nil {
		return err
	}
	if outputUnixIdentity(parent) != expectedParent {
		return errors.New("sourcefs: output namespace changed")
	}
	fd, err := d.open(int(d.file.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW)
	if err != nil {
		return classifyUnixError(err, true)
	}
	var child unix.Stat_t
	err = unix.Fstat(fd, &child)
	_ = unix.Close(fd)
	if err != nil {
		return err
	}
	if child.Mode&unix.S_IFMT != unix.S_IFDIR {
		return ErrNotDirectory
	}
	if outputUnixIdentity(child) != expected {
		return errors.New("sourcefs: output namespace changed")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return unix.Unlinkat(int(d.file.Fd()), name, unix.AT_REMOVEDIR)
}

func outputUnixIdentity(stat unix.Stat_t) DirectoryIdentity {
	return DirectoryIdentity{Platform: runtime.GOOS, Volume: fmt.Sprintf("%d", stat.Dev), FileID: fmt.Sprintf("%d", stat.Ino)}
}

func sameUnixFileInfo(expected fs.FileInfo, actual *unix.Stat_t) bool {
	st, ok := expected.Sys().(*syscall.Stat_t)
	return ok && st.Dev == actual.Dev && st.Ino == actual.Ino && st.Mode&unix.S_IFMT == unix.S_IFREG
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
	current, err := newPlatformOutputOpener().OpenRoot(ctx, d.path)
	if err != nil {
		return err
	}
	defer func() { _ = current.Close() }()
	pinnedInfo, err := d.Stat(ctx)
	if err != nil {
		return err
	}
	currentInfo, err := current.Stat(ctx)
	if err != nil {
		return err
	}
	if !os.SameFile(pinnedInfo, currentInfo) {
		return errors.New("sourcefs: output namespace changed")
	}
	return nil
}

func (d *unixOutputDir) VerifyChild(ctx context.Context, name string, expected DirectoryIdentity) error {
	if err := validateOutputComponent(name); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return os.ErrClosed
	}
	fd, err := d.open(int(d.file.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW)
	d.mu.Unlock()
	if err != nil {
		return classifyUnixError(err, true)
	}
	defer func() { _ = unix.Close(fd) }()
	if err := ctx.Err(); err != nil {
		return err
	}
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFDIR {
		return ErrNotDirectory
	}
	actual := DirectoryIdentity{Platform: runtime.GOOS, Volume: fmt.Sprintf("%d", stat.Dev), FileID: fmt.Sprintf("%d", stat.Ino)}
	if actual != expected {
		return errors.New("sourcefs: output namespace changed")
	}
	return nil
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
