package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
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
func (repository *SetupManagerRepository) WithToolsExecutionLease(ctx context.Context, id uuid.UUID, run func(context.Context) error) error {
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
	return withToolsExecutionLeaseAtRoot(ctx, root, func() error {
		return run(context.WithValue(ctx, toolsExecutionLeaseKey{}, id))
	})
}

func withToolsExecutionLeaseAtRoot(ctx context.Context, root string, run func() error) (resultErr error) {
	// Setup and move admission create and probe their confirmed directories.
	// Don't recreate a vanished root here: it may be an unmounted volume.
	rootDir, err := sourcefs.NewOutputOpener().OpenRoot(ctx, root)
	if err != nil {
		return fmt.Errorf("%w: open frozen root: %w", ErrToolsExecutionLeaseUnavailable, err)
	}
	defer func() { resultErr = errors.Join(resultErr, rootDir.Close()) }()
	dir, err := rootDir.OpenOrCreateDir(ctx, ".staging")
	if err != nil {
		return fmt.Errorf("%w: open staging directory: %w", ErrToolsExecutionLeaseUnavailable, err)
	}
	defer func() { resultErr = errors.Join(resultErr, dir.Close()) }()

	// The fixed lock name is reserved under the frozen staging root. Never
	// truncate or unlink an entry: all workers must use that name's lease.
	const name = ".tools-execution"
	lease, err := tools.TryExistingPublicationStagingLease(ctx, dir, name)
	if errors.Is(err, fs.ErrNotExist) {
		created, createErr := dir.CreateExclusive(ctx, name)
		if createErr == nil {
			createErr = created.Close()
		}
		if createErr != nil && !errors.Is(createErr, fs.ErrExist) {
			return fmt.Errorf("%w: initialize lock: %w", ErrToolsExecutionLeaseUnavailable, createErr)
		}
		lease, err = tools.TryExistingPublicationStagingLease(ctx, dir, name)
	}
	if err != nil {
		return fmt.Errorf("%w: acquire lock: %w", ErrToolsExecutionLeaseUnavailable, err)
	}
	if lease == nil {
		return ErrToolsExecutionClaimHeld
	}
	defer func() {
		if err := lease.Close(); err != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("release tools execution lease: %w", err))
		}
	}()
	opened, err := lease.Stat(ctx)
	if err != nil {
		return fmt.Errorf("%w: stat lock: %w", ErrToolsExecutionLeaseUnavailable, err)
	}
	version, ok := fileversion.Observe(opened)
	if !ok {
		return fmt.Errorf("%w: lock is not a regular file with an observable version", ErrToolsExecutionLeaseUnavailable)
	}
	// Recheck every component of the named staging path. Directory timestamps
	// vary with entries and are not an observation of the lease file.
	current, err := sourcefs.NewOpener().OpenRoot(ctx, filepath.Join(root, ".staging"))
	if err != nil {
		return fmt.Errorf("%w: verify staging path: %w", ErrToolsExecutionLeaseUnavailable, err)
	}
	defer func() { resultErr = errors.Join(resultErr, current.Close()) }()
	named, err := current.OpenRegular(ctx, name)
	if err != nil {
		return fmt.Errorf("%w: open named lock: %w", ErrToolsExecutionLeaseUnavailable, err)
	}
	info, err := named.Stat(ctx)
	if err := errors.Join(err, named.Close()); err != nil {
		return fmt.Errorf("%w: stat named lock: %w", ErrToolsExecutionLeaseUnavailable, err)
	}
	if !version.Matches(info) {
		return fmt.Errorf("%w: lock version changed", ErrToolsExecutionLeaseUnavailable)
	}
	return run()
}
