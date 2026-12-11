package jobs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
)

const moveRestoreLeaseFile = "lease"

var errMissingMoveRestoreLease = errors.New("move recovery directory has no matching lease; inspect and move the entry aside, then retry")

// The journal reserves a random directory beside the source, so its recovery
// copy is on the source volume. The matching marker proves an exclusive mkdir
// completed; directory times and native directory IDs are never consulted.
func reserveMoveRestoreDirectory(root, dir string, lease uuid.UUID) error {
	if err := tools.HasSymlinkAncestors(root, filepath.Dir(dir)); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		if os.IsExist(err) {
			return checkMoveRestoreLease(root, dir, lease)
		}
		return err
	}
	marker, err := os.OpenFile(filepath.Join(dir, moveRestoreLeaseFile), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := marker.WriteString(lease.String())
	return errors.Join(writeErr, marker.Sync(), marker.Close())
}

func checkMoveRestoreLease(root, dir string, lease uuid.UUID) error {
	if err := tools.HasSymlinkAncestors(root, filepath.Dir(dir)); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, moveRestoreLeaseFile)
	if info.IsDir() {
		want := lease.String()
		if marker, err := inspectToolFile(root, path, false); err == nil && marker.Size() == int64(len(want)) {
			if raw, err := os.ReadFile(path); err == nil && string(raw) == want {
				return nil
			}
		}
	}
	return fmt.Errorf("move recovery directory %q: %w", dir, errMissingMoveRestoreLease)
}
