package jobs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/filedecision"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
)

var errAmbiguousToolTarget = errors.New("tool recovery cannot establish file ownership; inspect and move the file aside, then retry")

// toolFileStamp describes an observation at an expected path, not a file ID.
// The path is bound by the journal's operation and per-file record. Only file
// entries are stamped; changes to their parent directories are not freshness.
type toolFileStamp struct {
	Size  int64       `json:"size"`
	MTime int64       `json:"mtime_ns"`
	Type  os.FileMode `json:"type"`
}

func observeToolFile(info os.FileInfo) toolFileStamp {
	return toolFileStamp{
		Size:  info.Size(),
		MTime: fileversion.NormalizeMTime(info.ModTime()).UnixNano(),
		Type:  info.Mode().Type(),
	}
}

func (stamp *toolFileStamp) matches(info os.FileInfo) bool {
	return stamp != nil && info != nil && stamp.Type == info.Mode().Type() &&
		fileversion.Same(stamp.Size, time.Unix(0, stamp.MTime), info.Size(), info.ModTime())
}

func (stamp *toolFileStamp) sameVersion(other *toolFileStamp) bool {
	return stamp != nil && other != nil && stamp.Type == other.Type &&
		fileversion.Same(stamp.Size, time.Unix(0, stamp.MTime), other.Size, time.Unix(0, other.MTime))
}

func ambiguousToolTarget(path string) error {
	return filedecision.WithKind(
		fmt.Errorf("recovery target %q: %w", path, errAmbiguousToolTarget),
		filedecision.RecoveryRequired,
	)
}

func inspectToolFile(root, path string, allowSymlink bool) (os.FileInfo, error) {
	if err := tools.HasSymlinkAncestors(root, filepath.Dir(path)); err != nil {
		return nil, err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() && (!allowSymlink || info.Mode()&os.ModeSymlink == 0) {
		return nil, fmt.Errorf("unsupported tool file type at %s", path)
	}
	if info.ModTime().IsZero() {
		return nil, fmt.Errorf("tool file modification time is unavailable at %s", path)
	}
	return info, nil
}

func stageToolConflict(staging, target, backup string, targetInfo os.FileInfo, original *toolFileStamp, alreadyStaged bool) error {
	backupInfo, err := inspectToolFile(staging, backup, true)
	if err == nil {
		if !original.matches(backupInfo) || targetInfo != nil {
			return fmt.Errorf("confirmed tool conflict or its backup changed")
		}
		return nil
	}
	if !os.IsNotExist(err) {
		return err
	}
	if alreadyStaged {
		return fmt.Errorf("confirmed tool backup %q is missing; recover the backup before retrying", backup)
	}
	if !original.matches(targetInfo) {
		return fmt.Errorf("confirmed tool conflict changed")
	}
	if err := os.MkdirAll(filepath.Dir(backup), 0o700); err != nil {
		return err
	}
	return os.Rename(target, backup)
}
