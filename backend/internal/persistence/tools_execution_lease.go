package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
)

type toolsExecutionLeaseKey struct{}

var ErrToolsExecutionLeaseUnavailable = errors.New("tools execution lease unavailable")

func holdsToolsExecutionLease(ctx context.Context, id uuid.UUID) bool {
	held, ok := ctx.Value(toolsExecutionLeaseKey{}).(uuid.UUID)
	return ok && held == id
}

// WithToolsExecutionLease holds an OS lock at the operation's frozen root for
// the whole callback. A DB disconnect must not release native ownership.
func (repository *SetupManagerRepository) WithToolsExecutionLease(ctx context.Context, id uuid.UUID, run func(context.Context) error) (resultErr error) {
	operation, err := repository.GetOperation(ctx, id)
	if err != nil {
		return err
	}
	if operation.Kind != "install" && operation.Kind != "move_tools_root" {
		return fmt.Errorf("%w: not an installation or tools move", ErrToolsExecutionLeaseUnavailable)
	}
	var snapshot struct {
		ToolsRoot string `json:"tools_root"`
		NewRoot   string `json:"new_root"`
	}
	if err := json.Unmarshal(operation.InputSnapshot, &snapshot); err != nil {
		return fmt.Errorf("%w: read frozen root: %w", ErrToolsExecutionLeaseUnavailable, err)
	}
	root := snapshot.ToolsRoot
	if operation.Kind == "move_tools_root" {
		// The confirmed destination already requires write access and
		// holds the move journal. Copy-only moves need not write to the
		// old root. Never follow the mutable configured root.
		root = snapshot.NewRoot
	}
	if !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return fmt.Errorf("%w: invalid frozen root", ErrToolsExecutionLeaseUnavailable)
	}
	dir := filepath.Join(root, ".staging")
	// Database admission already serializes tools changes. One file per
	// frozen staging root is enough, and avoids an inode per operation.
	path := filepath.Join(dir, ".tools-execution")
	if err := tools.HasSymlinkAncestors(root, path); err != nil {
		return fmt.Errorf("%w: validate path: %w", ErrToolsExecutionLeaseUnavailable, err)
	}
	// Setup and move admission create and probe their confirmed directories.
	// Don't recreate a vanished root here: it may be an unmounted volume.
	if err := os.Mkdir(dir, 0o700); err != nil && !os.IsExist(err) {
		return fmt.Errorf("%w: create directory: %w", ErrToolsExecutionLeaseUnavailable, err)
	}
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("%w: path is not a regular file", ErrToolsExecutionLeaseUnavailable)
	} else if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("%w: inspect path: %w", ErrToolsExecutionLeaseUnavailable, err)
	}
	lease, locked, err := tools.TryPublicationStagingLeasePath(path)
	if err != nil {
		return fmt.Errorf("%w: acquire lock: %w", ErrToolsExecutionLeaseUnavailable, err)
	}
	if !locked {
		return ErrToolsExecutionClaimHeld
	}
	defer func() {
		if err := lease.Close(); err != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("release tools execution lease: %w", err))
		}
	}()
	// Never unlink the lease file: other callers must open this same inode.
	opened, statErr := lease.Stat()
	named, pathErr := os.Lstat(path)
	if statErr != nil || pathErr != nil || !named.Mode().IsRegular() || !os.SameFile(opened, named) {
		return fmt.Errorf("%w: path changed or is not a regular file", errors.Join(ErrToolsExecutionLeaseUnavailable, statErr, pathErr))
	}
	return run(context.WithValue(ctx, toolsExecutionLeaseKey{}, id))
}
