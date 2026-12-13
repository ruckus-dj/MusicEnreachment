package settings

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"golang.org/x/text/unicode/norm"
)

type probeDirectoryLock struct {
	mu   sync.Mutex
	refs int
}

var sourcePathFilesystem = struct {
	stat         func(string) (os.FileInfo, error)
	evalSymlinks func(string) (string, error)
	readDir      func(string) ([]os.DirEntry, error)
}{stat: os.Stat, evalSymlinks: filepath.EvalSymlinks, readDir: os.ReadDir}

var probeDirectoryLocks = struct {
	sync.Mutex
	locks map[string]*probeDirectoryLock
}{locks: make(map[string]*probeDirectoryLock)}

var probeFilesystemSemanticsHook = struct {
	sync.RWMutex
	fn func()
}{}

var probeDirectoryRegistrationHook = struct {
	sync.RWMutex
	fn func(string)
}{}

var filesystemCreateAttemptHook = struct {
	sync.RWMutex
	fn func(string)
}{}

// withProbeDirectory coordinates directory creation separately from the
// per-directory probe lock. The registry lock is held only until a prospective
// directory has been materialized and its namespace path registered;
// the potentially long probe runs under its directory lock alone.
func withProbeDirectory(path string, create bool, fn func(string) error) error {
	normalized, err := NormalizePath(path)
	if err != nil {
		return err
	}
	probeDirectoryLocks.Lock()
	if create {
		if err := os.MkdirAll(normalized, 0o755); err != nil {
			probeDirectoryLocks.Unlock()
			return fmt.Errorf("create directory: %w", err)
		}
	}
	lock := probeDirectoryLocks.locks[normalized]
	if lock == nil {
		for key, candidate := range probeDirectoryLocks.locks {
			equal, err := comparePathComponents(normalized, key, true)
			// Serialize unresolved spelling variants as well. This is a lock
			// policy, not evidence that the two paths alias.
			if equal || err != nil {
				lock = candidate
				break
			}
		}
	}
	if lock == nil {
		lock = &probeDirectoryLock{}
	}
	probeDirectoryLocks.locks[normalized] = lock
	lock.refs++
	probeDirectoryLocks.Unlock()
	probeDirectoryRegistrationHook.RLock()
	hook := probeDirectoryRegistrationHook.fn
	probeDirectoryRegistrationHook.RUnlock()
	if hook != nil {
		hook(normalized)
	}

	lock.mu.Lock()
	defer func() {
		lock.mu.Unlock()
		probeDirectoryLocks.Lock()
		lock.refs--
		if lock.refs == 0 {
			for key, candidate := range probeDirectoryLocks.locks {
				if candidate == lock {
					delete(probeDirectoryLocks.locks, key)
				}
			}
		}
		probeDirectoryLocks.Unlock()
	}()
	return fn(normalized)
}

// NormalizePath canonicalizes an existing or prospective local path before it
// is persisted or compared. Symlinks are resolved only for existing ancestors.
func NormalizePath(value string) (string, error) {
	if !filepath.IsAbs(value) {
		return "", fmt.Errorf("path must be absolute")
	}
	path := filepath.Clean(value)
	for existing := path; ; existing = filepath.Dir(existing) {
		if resolved, err := filepath.EvalSymlinks(existing); err == nil {
			relative, relativeErr := filepath.Rel(existing, path)
			if relativeErr == nil && relative != "." {
				return filepath.Join(resolved, relative), nil
			}
			return resolved, nil
		}
		if existing == filepath.Dir(existing) {
			break
		}
	}
	return path, nil
}

// PathsOverlap compares namespace paths, not filesystem objects. Alternate
// mount paths (such as bind mounts or multiple exports of a share) are unsupported.
// It does not create prospective paths or probe an arbitrary common ancestor;
// two different, not-yet-created spellings cannot be confirmed as aliases.
func PathsOverlap(first, second string) bool {
	first, err1 := NormalizePath(first)
	second, err2 := NormalizePath(second)
	if err1 != nil || err2 != nil {
		return false
	}
	overlap, _ := comparePathComponents(first, second, false)
	return overlap
}

// SourcePathsOverlap checks whether a source directory intersects a managed
// path without probing or creating anything on the filesystem. It reports
// ambiguous spelling comparisons as errors and does not detect mount aliases.
func SourcePathsOverlap(source, managed string) (bool, error) {
	source, err := normalizeReadOnlyPath(source)
	if err != nil {
		return false, fmt.Errorf("normalize source path: %w", err)
	}
	managed, err = normalizeReadOnlyPath(managed)
	if err != nil {
		return false, fmt.Errorf("normalize managed path: %w", err)
	}
	return sourcePathsOverlapNormalized(source, managed)
}

// ProspectivePathsOverlap compares paths that may currently be absent. It
// never creates either path and reports an error if alternate spellings
// cannot be resolved through existing components.
func ProspectivePathsOverlap(first, second string) (bool, error) {
	first, err := normalizeReadOnlyPath(first)
	if err != nil {
		return false, err
	}
	second, err = normalizeReadOnlyPath(second)
	if err != nil {
		return false, err
	}
	return comparePathComponents(first, second, false)
}

func sourcePathsOverlapNormalized(source, managed string) (bool, error) {
	if pathContains(source, managed) || pathContains(managed, source) {
		return true, nil
	}

	if _, err := sourcePathFilesystem.stat(source); err != nil {
		return false, fmt.Errorf("inspect source path: %w", err)
	}
	if _, err := sourcePathFilesystem.stat(managed); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("inspect managed path: %w", err)
	}
	return comparePathComponents(source, managed, false)
}

func normalizeReadOnlyPath(value string) (string, error) {
	if !filepath.IsAbs(value) {
		return "", fmt.Errorf("path must be absolute")
	}
	path := filepath.Clean(value)
	for existing := path; ; existing = filepath.Dir(existing) {
		resolved, err := sourcePathFilesystem.evalSymlinks(existing)
		if err == nil {
			relative, relErr := filepath.Rel(existing, path)
			if relErr != nil {
				return "", relErr
			}
			return filepath.Join(resolved, relative), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		if existing == filepath.Dir(existing) {
			return "", err
		}
	}
}

func pathContains(parent, child string) bool {
	parentRoot, parentParts := splitNamespacePath(parent)
	childRoot, childParts := splitNamespacePath(child)
	if !sameNamespaceRoot(parentRoot, childRoot) || len(parentParts) > len(childParts) {
		return false
	}
	for i, part := range parentParts {
		if part != childParts[i] {
			return false
		}
	}
	return true
}

func splitNamespacePath(path string) (string, []string) {
	volume := filepath.VolumeName(path)
	rest := strings.TrimLeft(path[len(volume):], string(filepath.Separator))
	root := volume + string(filepath.Separator)
	if rest == "" {
		return root, nil
	}
	return root, strings.Split(rest, string(filepath.Separator))
}

func sameNamespaceRoot(first, second string) bool {
	// Drive letters and UNC roots are Windows namespace syntax, not child
	// names subject to a directory's case-sensitivity rules.
	return first == second || (filepath.Separator == '\\' && strings.EqualFold(first, second))
}

func spellingVariants(first, second string) bool {
	return strings.EqualFold(norm.NFC.String(first), norm.NFC.String(second))
}

func comparePathComponents(first, second string, requireEqualLength bool) (bool, error) {
	parent, a := splitNamespacePath(first)
	root, b := splitNamespacePath(second)
	if !sameNamespaceRoot(parent, root) || (requireEqualLength && len(a) != len(b)) {
		return false, nil
	}
	if len(a) > len(b) {
		a, b = b, a
	}
	// A spelling match is only a reason to do a real lookup, not equality.
	for i, name := range a {
		if !spellingVariants(name, b[i]) {
			return false, nil
		}
	}
	for i, name := range a {
		if name == b[i] {
			parent = filepath.Join(parent, name)
			continue
		}
		stored, err := resolveComponentSpellings(parent, name, b[i])
		if err != nil {
			return false, fmt.Errorf("compare path components of %q and %q: %w", first, second, err)
		}
		if stored == "" {
			return false, nil
		}
		parent = filepath.Join(parent, stored)
	}
	return true, nil
}

func resolveComponentSpellings(parent, a, b string) (string, error) {
	_, aErr := sourcePathFilesystem.stat(filepath.Join(parent, a))
	_, bErr := sourcePathFilesystem.stat(filepath.Join(parent, b))
	for _, err := range []error{aErr, bErr} {
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
	if aErr != nil || bErr != nil {
		if (aErr == nil || bErr == nil) && strings.EqualFold(a, b) {
			// Exactly one case spelling resolves. Do not treat the
			// prospective spelling as an alias on a case-sensitive parent.
			return "", nil
		}
		return "", errors.New("prospective component resolution is ambiguous")
	}

	// Both lookups succeeded in the same parent. The listing distinguishes
	// two stored names from one entry addressable through both spellings.
	entries, err := sourcePathFilesystem.readDir(parent)
	if err != nil {
		return "", err
	}
	var stored string
	var exactA, exactB, ambiguous bool
	for _, entry := range entries {
		name := entry.Name()
		exactA = exactA || name == a
		exactB = exactB || name == b
		if spellingVariants(name, a) {
			ambiguous = ambiguous || stored != ""
			stored = name
		}
	}
	if exactA && exactB {
		return "", nil
	}
	if ambiguous || stored == "" {
		return "", errors.New("existing component resolution is ambiguous")
	}
	return stored, nil
}

type FilesystemSemantics struct {
	CaseSensitive        bool
	UnicodeNormalization string // "none", "nfc", "nfd", or "unknown"
}

func probeWritableEmpty(normalized string) error {
	entries, err := os.ReadDir(normalized)
	if err != nil {
		return fmt.Errorf("read directory: %w", err)
	}
	if len(entries) != 0 {
		return fmt.Errorf("directory must be empty")
	}
	return probeWritable(normalized)
}

func ProbeWritable(path string) error {
	return withProbeDirectory(path, true, probeWritable)
}

func probeWritable(normalized string) error {
	probe, err := os.CreateTemp(normalized, ".melotrove-write-probe-")
	if err != nil {
		return fmt.Errorf("directory is not writable: %w", err)
	}
	name := probe.Name()
	if err := probe.Close(); err != nil {
		return errors.Join(err, os.Remove(name))
	}
	if err := os.Remove(name); err != nil {
		return fmt.Errorf("remove write probe: %w", err)
	}
	return nil
}

// ProbeFilesystemSemantics determines case sensitivity and Unicode normalization
// behavior by exclusive creation in private scratch beneath a managed path.
// Cleanup only attempts to remove the entries created by this probe.
// ProbeOutputDirectory holds the directory guard across both the writable/empty
// check and semantics probes, including all temporary-file cleanup.
func ProbeOutputDirectory(path string, requireEmpty bool) (FilesystemSemantics, error) {
	var semantics FilesystemSemantics
	err := withProbeDirectory(path, true, func(normalized string) error {
		var err error
		if requireEmpty {
			err = probeWritableEmpty(normalized)
		} else {
			err = probeWritable(normalized)
		}
		if err != nil {
			return err
		}
		semantics, err = probeFilesystemSemantics(normalized)
		return err
	})
	return semantics, err
}

func probeFilesystemSemantics(normalized string) (_ FilesystemSemantics, resultErr error) {
	filesystemCreateAttemptHook.RLock()
	createHook := filesystemCreateAttemptHook.fn
	filesystemCreateAttemptHook.RUnlock()
	if createHook != nil {
		createHook(normalized)
	}
	parent, err := os.OpenRoot(normalized)
	if err != nil {
		return FilesystemSemantics{}, fmt.Errorf("open semantics probe parent: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, parent.Close()) }()
	scratchName := ".melotrove-semantics-" + uuid.NewString()
	if err := parent.Mkdir(scratchName, 0o700); err != nil {
		return FilesystemSemantics{}, fmt.Errorf("create semantics probe: %w", err)
	}
	defer func() {
		if err := removeSemanticsProbeDir(parent, scratchName); err != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("remove semantics probe scratch: %w", err))
		}
	}()
	scratch, err := parent.OpenRoot(scratchName)
	if err != nil {
		return FilesystemSemantics{}, fmt.Errorf("open semantics probe scratch: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, scratch.Close()) }()
	probeFiles := make(map[string]fs.FileInfo, 4)
	create := func(name string) (bool, error) {
		file, err := scratch.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if errors.Is(err, fs.ErrExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		info, statErr := file.Stat()
		closeErr := file.Close()
		if statErr == nil {
			probeFiles[name] = info
		}
		return true, errors.Join(statErr, closeErr)
	}
	defer func() {
		for name, info := range probeFiles {
			if err := removeSemanticsProbeFile(scratch, name, info); err != nil {
				resultErr = errors.Join(resultErr, fmt.Errorf("remove semantics probe file: %w", err))
			}
		}
	}()
	for _, name := range []string{"case-lower", "unicode-\u00e9"} {
		created, err := create(name)
		if err != nil {
			return FilesystemSemantics{}, fmt.Errorf("create baseline semantics probe: %w", err)
		}
		if !created {
			return FilesystemSemantics{}, fmt.Errorf("unexpected entry in semantics probe: %q", name)
		}
	}
	caseSensitive, err := create("case-LOWER")
	if err != nil {
		return FilesystemSemantics{}, fmt.Errorf("compare case probe spellings: %w", err)
	}
	unicodeDistinct, err := create("unicode-e\u0301")
	if err != nil {
		return FilesystemSemantics{}, fmt.Errorf("compare Unicode probe spellings: %w", err)
	}
	storedName := ""
	if !unicodeDistinct {
		entries, err := fs.ReadDir(scratch.FS(), ".")
		if err != nil {
			return FilesystemSemantics{}, fmt.Errorf("read Unicode semantics probe: %w", err)
		}
		for _, entry := range entries {
			switch entry.Name() {
			case "unicode-\u00e9", "unicode-e\u0301":
				storedName = strings.TrimPrefix(entry.Name(), "unicode-")
			}
		}
	}
	probeFilesystemSemanticsHook.RLock()
	hook := probeFilesystemSemanticsHook.fn
	probeFilesystemSemanticsHook.RUnlock()
	if hook != nil {
		hook()
	}
	return FilesystemSemantics{CaseSensitive: caseSensitive, UnicodeNormalization: classifyUnicodeNormalization(!unicodeDistinct, storedName)}, nil
}

func removeSemanticsProbeDir(parent *os.Root, name string) error {
	info, err := parent.Lstat(name)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("expected a scratch directory at %q", name)
	}
	return parent.Remove(name)
}

func removeSemanticsProbeFile(scratch *os.Root, name string, expected fs.FileInfo) error {
	info, err := scratch.Lstat(name)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || !fileversion.Same(info.Size(), info.ModTime(), expected.Size(), expected.ModTime()) {
		return fmt.Errorf("scratch file at %q changed since creation", name)
	}
	return scratch.Remove(name)
}

func classifyUnicodeNormalization(aliases bool, storedName string) string {
	if !aliases {
		return "none"
	}
	switch storedName {
	case "\u00e9":
		return "nfc"
	case "e\u0301":
		return "nfd"
	default:
		return "unknown"
	}
}
