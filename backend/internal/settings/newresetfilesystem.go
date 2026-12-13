package settings

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
)

type ResetDirectoryRecord struct {
	Path      string `json:"path"`
	Phase     string `json:"phase"`
	MTime     *int64 `json:"mtime,omitempty"`
	SizeBytes *int64 `json:"size_bytes,omitempty"`
}

// ResetFilesystem creates output directories and checks their recorded metadata
// before removing empty directories during recovery.
type ResetFilesystem struct{}

// PlannedDirectories returns only missing directories that preparation may
// create. It walks upward to the closest existing ancestor without adopting it.
func (f *ResetFilesystem) PlannedDirectories(root string, directories []string) ([]string, error) {
	planned := make(map[string]struct{})
	for _, requested := range directories {
		if filepath.Clean(requested) != requested || !filepath.IsAbs(requested) || (requested != root && !isResetDescendant(root, requested)) {
			return nil, fmt.Errorf("logical output directory must be a normalized descendant of the output directory")
		}
		for path := requested; ; path = filepath.Dir(path) {
			dir, err := sourcefs.NewOutputOpener().OpenRoot(context.Background(), path)
			if err == nil {
				if err := dir.Close(); err != nil {
					return nil, err
				}
				break
			}
			if !errors.Is(err, fs.ErrNotExist) {
				return nil, fmt.Errorf("inspect logical output directory: %w", err)
			}
			if path == filepath.Dir(path) {
				return nil, fmt.Errorf("cannot create output filesystem root")
			}
			planned[path] = struct{}{}
		}
	}
	result := make([]string, 0, len(planned))
	for path := range planned {
		result = append(result, path)
	}
	sort.Strings(result)
	return result, nil
}

func NewResetFilesystem() *ResetFilesystem {
	return &ResetFilesystem{}
}

// PrepareDurable persists each intent before mkdir and the observed metadata
// immediately afterward. Missing root ancestors are created one at a time; an
// existing ancestor is only inspected and is never adopted as owned.
func (f *ResetFilesystem) PrepareDurable(ctx context.Context, root string, directories []string, record func(ResetDirectoryRecord) error) error {
	return f.prepare(ctx, root, directories, record)
}

func (f *ResetFilesystem) prepare(ctx context.Context, root string, directories []string, record func(ResetDirectoryRecord) error) error {
	normalized, err := NormalizePath(root)
	if err != nil || normalized != root || !filepath.IsAbs(root) || record == nil {
		return fmt.Errorf("output directory and journal callback are required")
	}
	if _, err := f.PlannedDirectories(root, directories); err != nil {
		return err
	}
	for _, requested := range directories {
		if err := ctx.Err(); err != nil {
			return err
		}
		if filepath.Clean(requested) != requested || !filepath.IsAbs(requested) || (requested != root && !isResetDescendant(root, requested)) {
			return fmt.Errorf("logical output directory must be a normalized descendant of the output directory")
		}
		if err := f.createMissing(ctx, requested, record); err != nil {
			return err
		}
	}
	return nil
}

func (f *ResetFilesystem) createMissing(ctx context.Context, path string, record func(ResetDirectoryRecord) error) (resultErr error) {
	opener := sourcefs.NewOutputOpener()
	existing, err := opener.OpenRoot(ctx, path)
	if err == nil {
		return existing.Close()
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("inspect logical output directory: %w", err)
	}
	parent := filepath.Dir(path)
	if parent == path {
		return fmt.Errorf("cannot create output filesystem root")
	}
	if err := f.createMissing(ctx, parent, record); err != nil {
		return err
	}
	parentDir, err := opener.OpenRoot(ctx, parent)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, parentDir.Close()) }()
	creator, ok := parentDir.(sourcefs.OutputDirectoryModeCreator)
	if !ok {
		return errors.New("native output directory creation with permissions is unavailable")
	}
	if err := record(ResetDirectoryRecord{Path: path, Phase: "intent"}); err != nil {
		return fmt.Errorf("record logical output directory intent: %w", err)
	}
	if err := parentDir.Verify(ctx); err != nil {
		return err
	}
	// Published output may be read by another user, such as Navidrome.
	child, err := creator.CreateDirExclusiveWithMode(ctx, filepath.Base(path), 0o755)
	if err != nil {
		return fmt.Errorf("create logical output directory: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, child.Close()) }()
	info, err := child.Stat(ctx)
	if err != nil {
		return fmt.Errorf("verify created logical output directory: %w", err)
	}
	observedMTime := info.ModTime()
	if observedMTime.IsZero() {
		return errors.New("created logical output directory modification time is unavailable")
	}
	mtime, size := fileversion.NormalizeMTime(observedMTime).UnixNano(), info.Size()
	if err := record(ResetDirectoryRecord{Path: path, Phase: "created", MTime: &mtime, SizeBytes: &size}); err != nil {
		return fmt.Errorf("record created output directory metadata: %w", err)
	}
	return nil
}

// RollbackManifest removes only empty directories that match recorded metadata.
// An intent with no created record is ambiguous because the process may have
// crashed between mkdir and recording the result.
func (f *ResetFilesystem) RollbackManifest(ctx context.Context, records []ResetDirectoryRecord) error {
	var result error
	created := make(map[string]struct{}, len(records))
	touchedParents := make(map[string]struct{}, len(records))
	for _, record := range records {
		if record.Phase == "intent" || record.Phase == "created" {
			touchedParents[filepath.Dir(record.Path)] = struct{}{}
		}
		if record.Phase == "created" && record.MTime != nil && record.SizeBytes != nil {
			created[record.Path] = struct{}{}
		}
	}
	for i := len(records) - 1; i >= 0; i-- {
		if err := ctx.Err(); err != nil {
			return err
		}
		r := records[i]
		if r.Phase == "intent" {
			if _, ok := created[r.Path]; ok {
				continue
			}
		}
		_, touched := touchedParents[r.Path]
		if err := removeResetDirectory(ctx, r, touched); err != nil {
			result = errors.Join(result, fmt.Errorf("preserving output directory %q: %w", r.Path, err))
		}
	}
	return result
}

func removeResetDirectory(ctx context.Context, r ResetDirectoryRecord, touched bool) (resultErr error) {
	parentPath := filepath.Dir(r.Path)
	if !filepath.IsAbs(r.Path) || filepath.Clean(r.Path) != r.Path || parentPath == r.Path {
		return errors.New("invalid output reset directory path")
	}
	parent, err := sourcefs.NewOutputOpener().OpenRoot(ctx, parentPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, parent.Close()) }()
	traversal, canOpen := parent.(sourcefs.OutputDirectoryTraversal)
	cleanup, canRemove := parent.(sourcefs.OutputCleanup)
	if !canOpen || !canRemove {
		return errors.New("native output directory cleanup is unavailable")
	}
	name := filepath.Base(r.Path)
	child, err := traversal.OpenExistingDir(ctx, name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, child.Close()) }()
	if r.Phase != "created" || r.MTime == nil || r.SizeBytes == nil || *r.SizeBytes < 0 {
		return errors.New("output reset did not record complete creation metadata")
	}
	if touched {
		// Creating/removing a child can change its parent's mtime or size.
		// Never refresh or infer ownership of that parent during recovery.
		slog.WarnContext(ctx, "preserving output reset directory whose creation metadata may have changed during child creation", "path", r.Path)
		return nil
	}
	parentIdentity, err := parent.Identity(ctx)
	if err != nil {
		return err
	}
	childIdentity, err := child.Identity(ctx)
	if err != nil {
		return err
	}
	if err := parent.Verify(ctx); err != nil {
		return err
	}
	info, err := child.Stat(ctx)
	if err != nil {
		return err
	}
	if !info.IsDir() || !fileversion.Same(info.Size(), info.ModTime(), *r.SizeBytes, time.Unix(0, *r.MTime)) {
		return errors.New("directory metadata changed since creation")
	}
	// The IDs are from the currently pinned handles, not the journal. Removal
	// is handle-relative and empty-directory-only even if unrelated data appears.
	return cleanup.RemoveEmptyChildDir(ctx, name, parentIdentity, childIdentity)
}

// RollbackManifestForRoot rejects records outside the new root and the bounded,
// contiguous chain of missing ancestors between that root and its closest
// pre-existing parent. It does not claim atomic protection from hostile renames.
func (f *ResetFilesystem) RollbackManifestForRoot(ctx context.Context, root string, records []ResetDirectoryRecord) error {
	if filepath.Clean(root) != root || !filepath.IsAbs(root) {
		return fmt.Errorf("output reset root is not normalized")
	}
	ancestorRecords := make(map[string]struct{})
	for _, record := range records {
		path := record.Path
		if filepath.Clean(path) != path || !filepath.IsAbs(path) {
			return fmt.Errorf("output reset directory manifest contains a non-normalized path")
		}
		if path != root && !isResetDescendant(root, path) {
			if !isResetDescendant(path, root) {
				return fmt.Errorf("output reset directory manifest escapes the new output root")
			}
			ancestorRecords[path] = struct{}{}
		}
	}
	if len(ancestorRecords) > 64 {
		return fmt.Errorf("output reset directory manifest has an oversized ancestor chain")
	}
	for path := filepath.Dir(root); ; path = filepath.Dir(path) {
		if _, ok := ancestorRecords[path]; !ok {
			break
		}
		delete(ancestorRecords, path)
		if path == filepath.Dir(path) {
			break
		}
	}
	if len(ancestorRecords) != 0 {
		return fmt.Errorf("output reset directory manifest has an invalid ancestor chain")
	}
	return f.RollbackManifest(ctx, records)
}

func isResetDescendant(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != "." && rel != ".." && !filepath.IsAbs(rel) && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
