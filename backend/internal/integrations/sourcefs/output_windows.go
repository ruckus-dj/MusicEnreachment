//go:build windows

package sourcefs

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"unsafe"

	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"golang.org/x/sys/windows"
)

// Directory access mask. FILE_ADD_FILE and FILE_ADD_SUBDIRECTORY are the
// documented directory-access aliases of FILE_WRITE_DATA and FILE_APPEND_DATA;
// x/sys/windows exports only the latter names.
const windowsDirAccess = windows.FILE_LIST_DIRECTORY | windows.FILE_WRITE_DATA |
	windows.FILE_APPEND_DATA | windows.FILE_READ_ATTRIBUTES | windows.FILE_WRITE_ATTRIBUTES | windows.SYNCHRONIZE

type windowsOutputOpener struct{}

func newPlatformOutputOpener() OutputOpener { return windowsOutputOpener{} }

func (windowsOutputOpener) OpenRoot(ctx context.Context, path string) (OutputDirectory, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.HasPrefix(path, `\\?\`) || strings.HasPrefix(path, `\\.\`) {
		return nil, ErrInvalidPath
	}
	if strings.HasPrefix(path, `\\`) {
		return nil, ErrUnsupportedNetworkRoot
	}
	if !filepath.IsAbs(path) || len(path) < 3 || path[1] != ':' || (path[2] != '\\' && path[2] != '/') {
		return nil, ErrInvalidPath
	}
	parts := strings.FieldsFunc(path[3:], func(r rune) bool { return r == '/' || r == '\\' })
	for _, part := range parts {
		if invalidWindowsName(part) {
			return nil, ErrInvalidPath
		}
	}
	h, err := outputWindowsOpen(windows.InvalidHandle, `\??\`+path[:2]+`\`, windowsDirAccess, windows.FILE_OPEN, true)
	if err != nil {
		return nil, err
	}
	cur := &windowsOutputDir{handle: h, path: filepath.Clean(path), root: true}
	for _, part := range parts {
		next, e := cur.openDir(ctx, part)
		_ = cur.Close()
		if e != nil {
			return nil, e
		}
		cur = next
	}
	cur.path = filepath.Clean(path)
	cur.root = true
	return cur, nil
}

func outputWindowsOpen(parent windows.Handle, name string, access, disposition uint32, directory bool) (windows.Handle, error) {
	return outputWindowsOpenWithShare(parent, name, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, disposition, directory)
}

func outputWindowsOpenWithShare(parent windows.Handle, name string, access, share, disposition uint32, directory bool) (windows.Handle, error) {
	h, err := outputWindowsOpenHandle(parent, name, access, share, disposition, directory)
	if err != nil {
		return windows.InvalidHandle, classifyWindowsOutputOpenError(err, true)
	}
	return verifyWindowsOutputHandle(h, directory)
}

func outputWindowsOpenHandle(parent windows.Handle, name string, access, share, disposition uint32, directory bool) (windows.Handle, error) {
	n, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return windows.InvalidHandle, ErrInvalidPath
	}
	root := parent
	if parent == windows.InvalidHandle {
		root = 0
	} else if invalidWindowsName(name) {
		return windows.InvalidHandle, ErrInvalidPath
	}
	a := windows.OBJECT_ATTRIBUTES{Length: uint32(unsafe.Sizeof(windows.OBJECT_ATTRIBUTES{})), RootDirectory: root, ObjectName: n, Attributes: windows.OBJ_CASE_INSENSITIVE | windows.OBJ_DONT_REPARSE}
	var h windows.Handle
	var iosb windows.IO_STATUS_BLOCK
	opts := uint32(windows.FILE_OPEN_REPARSE_POINT | windows.FILE_SYNCHRONOUS_IO_NONALERT | windows.FILE_OPEN_FOR_BACKUP_INTENT)
	if directory {
		opts |= windows.FILE_DIRECTORY_FILE
	} else {
		opts |= windows.FILE_NON_DIRECTORY_FILE
	}
	status := windows.NtCreateFile(&h, access, &a, &iosb, nil, windows.FILE_ATTRIBUTE_NORMAL, share, disposition, opts, 0, 0)
	runtime.KeepAlive(n)
	if status != nil {
		return windows.InvalidHandle, status
	}
	return h, nil
}

func classifyWindowsOutputOpenError(err error, legacy bool) error {
	switch {
	case errors.Is(err, windows.STATUS_REPARSE_POINT_ENCOUNTERED), errors.Is(err, windows.STATUS_IO_REPARSE_TAG_NOT_HANDLED):
		if legacy {
			return ErrLink
		}
		return errors.Join(ErrLink, err)
	case errors.Is(err, windows.STATUS_NOT_A_DIRECTORY):
		return errors.Join(ErrNotDirectory, err)
	case errors.Is(err, windows.STATUS_FILE_IS_A_DIRECTORY):
		return errors.Join(ErrNotRegular, err)
	default:
		return err
	}
}

func verifyWindowsOutputHandle(h windows.Handle, directory bool) (windows.Handle, error) {
	if err := verifyHandle(h, directory); err != nil {
		_ = windows.CloseHandle(h)
		return windows.InvalidHandle, err
	}
	return h, nil
}

type windowsOutputDir struct {
	mu           sync.Mutex
	readMu       sync.Mutex
	handle       windows.Handle
	closed, root bool
	path         string
}

func (d *windowsOutputDir) ReadDir(ctx context.Context) ([]Entry, error) {
	return d.readDir(ctx, -1)
}

func (d *windowsOutputDir) ReadDirLimit(ctx context.Context, limit int) ([]Entry, error) {
	if limit <= 0 {
		return nil, ErrInvalidPath
	}
	return d.readDir(ctx, limit)
}

func (d *windowsOutputDir) readDir(ctx context.Context, limit int) ([]Entry, error) {
	// Duplicated handles share a directory cursor, so serialize enumeration
	// through this capability even though each call restarts the cursor.
	d.readMu.Lock()
	defer d.readMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	handle, err := duplicateOutputDirectoryHandle(d)
	if err != nil {
		return nil, err
	}
	reader := &windowsDirectory{handle: handle, first: true}
	entries, readErr := reader.readDirEntries(ctx, limit, false)
	if limit > 0 && errors.Is(readErr, io.EOF) {
		readErr = nil
	}
	return entries, errors.Join(readErr, reader.Close())
}

func (d *windowsOutputDir) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil
	}
	d.closed = true
	return windows.CloseHandle(d.handle)
}
func (d *windowsOutputDir) openDir(ctx context.Context, name string) (*windowsOutputDir, error) {
	if invalidWindowsName(name) {
		return nil, ErrInvalidPath
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, os.ErrClosed
	}
	h, err := outputWindowsOpen(d.handle, name, windowsDirAccess, windows.FILE_OPEN, true)
	d.mu.Unlock()
	if ctxErr := ctx.Err(); ctxErr != nil {
		if h != windows.InvalidHandle {
			_ = windows.CloseHandle(h)
		}
		return nil, ctxErr
	}
	if err != nil {
		if nt, ok := err.(windows.NTStatus); ok && (nt == windows.STATUS_OBJECT_NAME_NOT_FOUND || nt == windows.STATUS_OBJECT_PATH_NOT_FOUND) {
			return nil, errors.Join(fs.ErrNotExist, err)
		}
		return nil, err
	}
	return &windowsOutputDir{handle: h}, nil
}
func (d *windowsOutputDir) OpenOrCreateDir(ctx context.Context, name string) (OutputDirectory, error) {
	if invalidWindowsName(name) {
		return nil, ErrInvalidPath
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, os.ErrClosed
	}
	h, err := outputWindowsOpen(d.handle, name, windowsDirAccess, windows.FILE_CREATE, true)
	if nt, ok := err.(windows.NTStatus); ok && nt == windows.STATUS_OBJECT_NAME_COLLISION {
		h, err = outputWindowsOpen(d.handle, name, windowsDirAccess, windows.FILE_OPEN, true)
	}
	d.mu.Unlock()
	if ctxErr := ctx.Err(); ctxErr != nil {
		if h != windows.InvalidHandle {
			_ = windows.CloseHandle(h)
		}
		return nil, ctxErr
	}
	if err != nil {
		return nil, err
	}
	return &windowsOutputDir{handle: h}, nil
}

func (d *windowsOutputDir) OpenExistingDir(ctx context.Context, name string) (OutputDirectory, error) {
	if invalidWindowsName(name) {
		return nil, ErrInvalidPath
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, os.ErrClosed
	}
	h, err := outputWindowsOpen(d.handle, name, windowsDirAccess, windows.FILE_OPEN, true)
	d.mu.Unlock()
	if ctxErr := ctx.Err(); ctxErr != nil {
		if h != windows.InvalidHandle {
			_ = windows.CloseHandle(h)
		}
		return nil, ctxErr
	}
	if err != nil {
		if nt, ok := err.(windows.NTStatus); ok && (nt == windows.STATUS_OBJECT_NAME_NOT_FOUND || nt == windows.STATUS_OBJECT_PATH_NOT_FOUND) {
			return nil, errors.Join(fs.ErrNotExist, err)
		}
		return nil, err
	}
	return &windowsOutputDir{handle: h}, nil
}

func (d *windowsOutputDir) CreateDirExclusive(ctx context.Context, name string) (OutputDirectory, error) {
	h, _, err := d.createExclusiveHandle(ctx, name, windowsDirAccess, true, true)
	if h == windows.InvalidHandle {
		return nil, err
	}
	return &windowsOutputDir{handle: h}, err
}

func (d *windowsOutputDir) createOwnedDirectory(ctx context.Context, name string) (OutputDirectory, CreationOutcome, error) {
	h, outcome, err := d.createExclusiveHandle(ctx, name, windowsDirAccess, true, false)
	if h == windows.InvalidHandle {
		return nil, outcome, err
	}
	return &windowsOutputDir{handle: h}, outcome, err
}

func (d *windowsOutputDir) CreateDirExclusiveWithMode(ctx context.Context, name string, _ fs.FileMode) (OutputDirectory, error) {
	return d.CreateDirExclusive(ctx, name)
}

// SyncDirectory is unsupported until Windows provides an implementation with
// the required pinned-handle durability semantics. Never claim a fake flush.
func (d *windowsOutputDir) SyncDirectory(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return os.ErrClosed
	}
	return ErrUnsupported
}

func (d *windowsOutputDir) VerifyChild(ctx context.Context, name string) error {
	child, err := d.openDir(ctx, name)
	if err != nil {
		return err
	}
	return child.Close()
}

func (d *windowsOutputDir) CreateExclusive(ctx context.Context, name string) (OutputFile, error) {
	file, _, err := d.createExclusiveRegular(ctx, name, true)
	return file, err
}

func (d *windowsOutputDir) createOwnedRegular(ctx context.Context, name string) (OutputFile, CreationOutcome, error) {
	return d.createExclusiveRegular(ctx, name, false)
}

func (d *windowsOutputDir) createExclusiveRegular(ctx context.Context, name string, legacy bool) (OutputFile, CreationOutcome, error) {
	h, outcome, err := d.createExclusiveHandle(ctx, name, windows.GENERIC_WRITE|windows.GENERIC_READ|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE, false, legacy)
	if h == windows.InvalidHandle {
		return nil, outcome, err
	}
	f := os.NewFile(uintptr(h), name)
	if f == nil {
		_ = windows.CloseHandle(h)
		return nil, outcome, ErrNotRegular
	}
	return &windowsOutputFile{file: f}, outcome, err
}

func (d *windowsOutputDir) createExclusiveHandle(ctx context.Context, name string, access uint32, directory, legacy bool) (windows.Handle, CreationOutcome, error) {
	if invalidWindowsName(name) {
		return windows.InvalidHandle, CreationNotCreated, ErrInvalidPath
	}
	if err := ctx.Err(); err != nil {
		return windows.InvalidHandle, CreationNotCreated, err
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return windows.InvalidHandle, CreationNotCreated, os.ErrClosed
	}
	h, err := outputWindowsOpenHandle(d.handle, name, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, windows.FILE_CREATE, directory)
	outcome := CreationNotCreated
	if err == nil {
		// FILE_CREATE is exclusive. A later handle check may fail without
		// changing the result of NtCreateFile.
		outcome = CreationCreated
		h, err = verifyWindowsOutputHandle(h, directory)
	} else {
		err = classifyWindowsOutputOpenError(err, legacy)
	}
	d.mu.Unlock()
	ctxErr := ctx.Err()
	if legacy && ctxErr != nil {
		if h != windows.InvalidHandle {
			_ = windows.CloseHandle(h)
		}
		return windows.InvalidHandle, outcome, ctxErr
	}
	if err != nil {
		if errors.Is(err, windows.STATUS_OBJECT_NAME_COLLISION) {
			err = errors.Join(fs.ErrExist, err)
		}
		return windows.InvalidHandle, outcome, err
	}
	return h, outcome, ctxErr
}

func (d *windowsOutputDir) OpenExistingRegular(ctx context.Context, name string) (RegularFile, error) {
	return d.openExistingRegularWithShare(ctx, name, windows.GENERIC_READ|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE)
}

func (d *windowsOutputDir) TryOpenExistingLease(ctx context.Context, name string) (RegularFile, error) {
	// Deny write sharing rather than use LockFileEx: sharing restrictions
	// survive a backend exit if a child still holds the duplicated handle.
	// Shared reads permit the named version check; shared delete permits
	// cleanup while the original lease remains held.
	lease, err := d.openExistingRegularWithShare(ctx, name, windows.GENERIC_READ|windows.FILE_WRITE_DATA|windows.SYNCHRONIZE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_DELETE)
	if errors.Is(err, windows.STATUS_SHARING_VIOLATION) {
		return nil, nil
	}
	return lease, err
}

func (d *windowsOutputDir) openExistingRegularWithShare(ctx context.Context, name string, access, share uint32) (RegularFile, error) {
	if invalidWindowsName(name) {
		return nil, ErrInvalidPath
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, os.ErrClosed
	}
	h, err := outputWindowsOpenWithShare(d.handle, name, access, share, windows.FILE_OPEN, false)
	d.mu.Unlock()
	if err != nil {
		if nt, ok := err.(windows.NTStatus); ok && (nt == windows.STATUS_OBJECT_NAME_NOT_FOUND || nt == windows.STATUS_OBJECT_PATH_NOT_FOUND) {
			return nil, errors.Join(os.ErrNotExist, err)
		}
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		_ = windows.CloseHandle(h)
		return nil, err
	}
	f := os.NewFile(uintptr(h), name)
	if f == nil {
		_ = windows.CloseHandle(h)
		return nil, ErrNotRegular
	}
	return newRegularFile(f), nil
}

func (d *windowsOutputDir) SyncExistingRegular(ctx context.Context, name string, expected fs.FileInfo) (result error) {
	if invalidWindowsName(name) {
		return ErrInvalidPath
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
	h, err := outputWindowsOpen(d.handle, name, windows.GENERIC_READ|windows.GENERIC_WRITE|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE, windows.FILE_OPEN, false)
	d.mu.Unlock()
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(h), name)
	if file == nil {
		_ = windows.CloseHandle(h)
		return ErrNotRegular
	}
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

func (d *windowsOutputDir) RenameNoReplace(ctx context.Context, sourceParent OutputDirectory, sourceName string, targetParent OutputDirectory, targetName string) error {
	if invalidWindowsName(sourceName) || invalidWindowsName(targetName) {
		return ErrInvalidPath
	}
	source, ok := sourceParent.(*windowsOutputDir)
	if !ok {
		return ErrUnsupported
	}
	target, ok := targetParent.(*windowsOutputDir)
	if !ok {
		return ErrUnsupported
	}
	if source == target && strings.EqualFold(sourceName, targetName) {
		return ErrInvalidPath
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	sourceHandle, err := duplicateOutputDirectoryHandle(source)
	if err != nil {
		return err
	}
	defer func() { _ = windows.CloseHandle(sourceHandle) }()
	targetHandle, err := duplicateOutputDirectoryHandle(target)
	if err != nil {
		return err
	}
	defer func() { _ = windows.CloseHandle(targetHandle) }()
	if err := ctx.Err(); err != nil {
		return err
	}
	fileHandle, err := outputWindowsOpen(sourceHandle, sourceName, windows.DELETE|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE, windows.FILE_OPEN, false)
	if err != nil {
		return err
	}
	defer func() { _ = windows.CloseHandle(fileHandle) }()
	if err := ctx.Err(); err != nil {
		return err
	}
	name, err := windows.UTF16FromString(targetName)
	if err != nil {
		return ErrInvalidPath
	}
	name = name[:len(name)-1]
	nameBytes := len(name) * 2
	rootOffset := (1 + int(unsafe.Sizeof(uintptr(0))) - 1) &^ (int(unsafe.Sizeof(uintptr(0))) - 1)
	fileNameOffset := rootOffset + int(unsafe.Sizeof(uintptr(0))) + 4
	buffer := make([]byte, fileNameOffset+nameBytes)
	buffer[0] = 0 // ReplaceIfExists = FALSE.
	if unsafe.Sizeof(uintptr(0)) == 8 {
		binary.LittleEndian.PutUint64(buffer[rootOffset:], uint64(targetHandle))
	} else {
		binary.LittleEndian.PutUint32(buffer[rootOffset:], uint32(targetHandle))
	}
	binary.LittleEndian.PutUint32(buffer[rootOffset+int(unsafe.Sizeof(uintptr(0))):], uint32(nameBytes))
	for i, unit := range name {
		binary.LittleEndian.PutUint16(buffer[fileNameOffset+i*2:], unit)
	}
	var iosb windows.IO_STATUS_BLOCK
	if err := windows.NtSetInformationFile(fileHandle, &iosb, &buffer[0], uint32(len(buffer)), 10); err != nil {
		return classifyWindowsOutputRenameError(err, false)
	}
	runtime.KeepAlive(buffer)
	return nil
}

// AtomicReplaceExisting validates both named regular files against snapshots
// obtained from open handles, then uses the native replace-existing rename
// operation. As on Unix, validation is not hostile-writer compare-and-swap.
func (d *windowsOutputDir) AtomicReplaceExisting(ctx context.Context, sourceParent OutputDirectory, sourceName string, expectedSource fs.FileInfo, targetName string, expectedTarget fs.FileInfo) error {
	if invalidWindowsName(sourceName) || invalidWindowsName(targetName) {
		return ErrInvalidPath
	}
	source, ok := sourceParent.(*windowsOutputDir)
	if !ok {
		return ErrUnsupported
	}
	sourceVersion, sourceOK := fileversion.Observe(expectedSource)
	targetVersion, targetOK := fileversion.Observe(expectedTarget)
	if !sourceOK || !targetOK {
		return ErrNotRegular
	}
	if source == d && strings.EqualFold(sourceName, targetName) {
		return ErrInvalidPath
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	sourceHandle, err := duplicateOutputDirectoryHandle(source)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(sourceHandle)
	targetHandle, err := duplicateOutputDirectoryHandle(d)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(targetHandle)
	check := func(parent windows.Handle, name string, expected fileversion.Stamp, access uint32) (windows.Handle, *os.File, error) {
		h, openErr := outputWindowsOpen(parent, name, access|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE, windows.FILE_OPEN, false)
		if openErr != nil {
			return windows.InvalidHandle, nil, openErr
		}
		file := os.NewFile(uintptr(h), name)
		actual, statErr := file.Stat()
		if statErr != nil || !expected.Matches(actual) {
			_ = file.Close()
			if statErr != nil {
				return windows.InvalidHandle, nil, statErr
			}
			if !actual.Mode().IsRegular() {
				return windows.InvalidHandle, nil, ErrNotRegular
			}
			return windows.InvalidHandle, nil, errors.New("sourcefs: output namespace changed")
		}
		return h, file, nil
	}
	fileHandle, sourceFile, err := check(sourceHandle, sourceName, sourceVersion, windows.DELETE)
	if err != nil {
		return err
	}
	// os.NewFile owns fileHandle; do not close the raw handle separately.
	defer func() { _ = sourceFile.Close() }()
	_, targetOSFile, err := check(targetHandle, targetName, targetVersion, 0)
	if err != nil {
		return err
	}
	_ = targetOSFile.Close()
	if err := ctx.Err(); err != nil {
		return err
	}
	name, err := windows.UTF16FromString(targetName)
	if err != nil {
		return ErrInvalidPath
	}
	name = name[:len(name)-1]
	nameBytes := len(name) * 2
	// FILE_RENAME_INFORMATION_EX begins with DWORD Flags, followed by an
	// aligned HANDLE RootDirectory and the filename length/name.
	rootOffset := (4 + int(unsafe.Sizeof(uintptr(0))) - 1) &^ (int(unsafe.Sizeof(uintptr(0))) - 1)
	fileNameOffset := rootOffset + int(unsafe.Sizeof(uintptr(0))) + 4
	buffer := make([]byte, fileNameOffset+nameBytes)
	flags := uint32(windows.FILE_RENAME_REPLACE_IF_EXISTS | windows.FILE_RENAME_POSIX_SEMANTICS)
	binary.LittleEndian.PutUint32(buffer, flags)
	if unsafe.Sizeof(uintptr(0)) == 8 {
		binary.LittleEndian.PutUint64(buffer[rootOffset:], uint64(targetHandle))
	} else {
		binary.LittleEndian.PutUint32(buffer[rootOffset:], uint32(targetHandle))
	}
	binary.LittleEndian.PutUint32(buffer[rootOffset+int(unsafe.Sizeof(uintptr(0))):], uint32(nameBytes))
	for i, unit := range name {
		binary.LittleEndian.PutUint16(buffer[fileNameOffset+i*2:], unit)
	}
	var iosb windows.IO_STATUS_BLOCK
	// FileRenameInformationEx is FILE_INFO_BY_HANDLE_CLASS 65. Do not fall
	// back to the legacy class: it cannot replace while the target is open.
	if err := windows.NtSetInformationFile(fileHandle, &iosb, &buffer[0], uint32(len(buffer)), 65); err != nil {
		return classifyWindowsOutputRenameError(err, true)
	}
	runtime.KeepAlive(buffer)
	return nil
}

func classifyWindowsOutputRenameError(err error, replace bool) error {
	switch {
	case errors.Is(err, windows.STATUS_NOT_SAME_DEVICE),
		errors.Is(err, windows.STATUS_NOT_SUPPORTED),
		errors.Is(err, windows.STATUS_INVALID_DEVICE_REQUEST):
		return errors.Join(ErrAtomicInstallUnavailable, err)
	case !replace && errors.Is(err, windows.STATUS_OBJECT_NAME_COLLISION):
		return errors.Join(fs.ErrExist, err)
	default:
		return err
	}
}

func duplicateOutputDirectoryHandle(d *windowsOutputDir) (windows.Handle, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return windows.InvalidHandle, os.ErrClosed
	}
	process, err := windows.GetCurrentProcess()
	if err != nil {
		return windows.InvalidHandle, err
	}
	var duplicate windows.Handle
	if err := windows.DuplicateHandle(process, d.handle, process, &duplicate, 0, false, windows.DUPLICATE_SAME_ACCESS); err != nil {
		return windows.InvalidHandle, err
	}
	return duplicate, nil
}

func (d *windowsOutputDir) Stat(ctx context.Context) (fs.FileInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, os.ErrClosed
	}
	var dup windows.Handle
	if err := windows.DuplicateHandle(windows.CurrentProcess(), d.handle, windows.CurrentProcess(), &dup, 0, false, windows.DUPLICATE_SAME_ACCESS); err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(dup), "")
	defer func() { _ = f.Close() }()
	return f.Stat()
}
func (d *windowsOutputDir) Verify(ctx context.Context) error {
	if !d.root {
		return ErrInvalidPath
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return os.ErrClosed
	}
	current, err := newPlatformOutputOpener().OpenRoot(ctx, d.path)
	if err != nil {
		return err
	}
	return current.Close()
}

func (d *windowsOutputDir) RemoveOwnedRegular(ctx context.Context, name string, expected fs.FileInfo) error {
	if invalidWindowsName(name) {
		return ErrInvalidPath
	}
	version, ok := fileversion.Observe(expected)
	if !ok {
		return ErrNotRegular
	}
	// An open publication lease requests write access itself, so removal
	// must share writes as well as reads and deletes.
	return d.removeRegularVersion(ctx, name, version, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE)
}

func (d *windowsOutputDir) removeRegularVersion(ctx context.Context, name string, expected fileversion.Stamp, share uint32) (result error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return os.ErrClosed
	}
	h, err := outputWindowsOpenWithShare(d.handle, name, windows.DELETE|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE, share, windows.FILE_OPEN, false)
	d.mu.Unlock()
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(h), name)
	defer func() { result = errors.Join(result, file.Close()) }()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return ErrNotRegular
	}
	if !expected.Matches(info) {
		return ErrRegisteredArtifactChanged
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return markWindowsDelete(h)
}

func (d *windowsOutputDir) RemoveEmptyChildDir(ctx context.Context, name string) (result error) {
	if invalidWindowsName(name) {
		return ErrInvalidPath
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return os.ErrClosed
	}
	h, err := outputWindowsOpen(d.handle, name, windows.DELETE|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE, windows.FILE_OPEN, true)
	d.mu.Unlock()
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, windows.CloseHandle(h)) }()
	if err := ctx.Err(); err != nil {
		return err
	}
	return markWindowsDelete(h)
}

func markWindowsDelete(handle windows.Handle) error {
	delete := uint8(1)
	return windows.SetFileInformationByHandle(handle, windows.FileDispositionInfo, (*byte)(unsafe.Pointer(&delete)), uint32(unsafe.Sizeof(delete)))
}

type windowsOutputFile struct {
	mu     sync.Mutex
	file   *os.File
	closed bool
}

func (f *windowsOutputFile) with(ctx context.Context, fn func(*os.File) error) error {
	if e := ctx.Err(); e != nil {
		return e
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return os.ErrClosed
	}
	return fn(f.file)
}
func (f *windowsOutputFile) Write(ctx context.Context, b []byte) (int, error) {
	var n int
	e := f.with(ctx, func(file *os.File) error { var x error; n, x = file.Write(b); return x })
	return n, e
}
func (f *windowsOutputFile) Sync(ctx context.Context) error {
	return f.with(ctx, func(file *os.File) error { return file.Sync() })
}
func (f *windowsOutputFile) Stat(ctx context.Context) (fs.FileInfo, error) {
	var i fs.FileInfo
	e := f.with(ctx, func(file *os.File) error { var x error; i, x = file.Stat(); return x })
	return i, e
}
func (f *windowsOutputFile) BorrowRead(ctx context.Context, cb func(*os.File) error) error {
	if cb == nil {
		return ErrInvalidBorrow
	}
	return f.with(ctx, func(file *os.File) error {
		if _, e := file.Seek(0, 0); e != nil {
			return e
		}
		return cb(file)
	})
}
func (f *windowsOutputFile) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil
	}
	f.closed = true
	return f.file.Close()
}
