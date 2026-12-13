package sourcefs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
)

func TestSourceRemoverRemoveWithOutcome(t *testing.T) {
	t.Run("removed", func(t *testing.T) {
		root, path, info := sourceFixture(t)
		outcome, err := (SourceRemover{}).RemoveWithOutcome(context.Background(), root, "track.flac", info.Size(), info.ModTime())
		if err != nil || outcome != SourceRemovalRemoved {
			t.Fatalf("RemoveWithOutcome() = (%v, %v), want (%v, nil)", outcome, err, SourceRemovalRemoved)
		}
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("removed file remains or unexpected error: %v", err)
		}
	})

	t.Run("missing leaf", func(t *testing.T) {
		root := canonicalTempDir(t)
		outcome, err := (SourceRemover{}).RemoveWithOutcome(context.Background(), root, "missing.flac", 0, time.Time{})
		if outcome != SourceRemovalMissingLeaf || !errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrSourcePathUnavailable) {
			t.Fatalf("RemoveWithOutcome() = (%v, %v), want (%v, os.ErrNotExist)", outcome, err, SourceRemovalMissingLeaf)
		}
		if ordinaryErr := (SourceRemover{}).Remove(context.Background(), root, "ordinary-missing.flac", 0, time.Time{}); !errors.Is(ordinaryErr, os.ErrNotExist) {
			t.Fatalf("Remove() error = %v, want os.ErrNotExist", ordinaryErr)
		}
	})

	t.Run("missing root", func(t *testing.T) {
		parent := canonicalTempDir(t)
		root := filepath.Join(parent, "missing-root")
		outcome, err := (SourceRemover{}).RemoveWithOutcome(context.Background(), root, "track.flac", 0, time.Time{})
		if outcome != SourceRemovalNotRemoved || !errors.Is(err, ErrSourcePathUnavailable) || !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("RemoveWithOutcome() = (%v, %v), want (%v, ErrSourcePathUnavailable containing os.ErrNotExist)", outcome, err, SourceRemovalNotRemoved)
		}
	})

	t.Run("missing parent", func(t *testing.T) {
		root := canonicalTempDir(t)
		outcome, err := (SourceRemover{}).RemoveWithOutcome(context.Background(), root, "missing-parent/track.flac", 0, time.Time{})
		if outcome != SourceRemovalNotRemoved || !errors.Is(err, ErrSourcePathUnavailable) || !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("RemoveWithOutcome() = (%v, %v), want (%v, ErrSourcePathUnavailable containing os.ErrNotExist)", outcome, err, SourceRemovalNotRemoved)
		}
	})

	for _, change := range []string{"size", "mtime"} {
		t.Run("changed "+change, func(t *testing.T) {
			root, path, info := sourceFixture(t)
			size, mtime := info.Size(), info.ModTime()
			if change == "size" {
				size++
			} else {
				mtime = mtime.Add(time.Second)
			}
			outcome, err := (SourceRemover{}).RemoveWithOutcome(context.Background(), root, "track.flac", size, mtime)
			if outcome != SourceRemovalNotRemoved || !errors.Is(err, ErrSourceChanged) {
				t.Fatalf("RemoveWithOutcome() = (%v, %v), want (%v, ErrSourceChanged)", outcome, err, SourceRemovalNotRemoved)
			}
			if _, statErr := os.Lstat(path); statErr != nil {
				t.Fatalf("changed file was removed: %v", statErr)
			}
		})
	}

	t.Run("terminal symlink", func(t *testing.T) {
		root, path, info := sourceFixture(t)
		link := filepath.Join(root, "link.flac")
		if err := os.Symlink(path, link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		outcome, err := (SourceRemover{}).RemoveWithOutcome(context.Background(), root, "link.flac", info.Size(), info.ModTime())
		if outcome != SourceRemovalNotRemoved || !errors.Is(err, ErrLink) {
			t.Fatalf("RemoveWithOutcome() = (%v, %v), want (%v, ErrLink)", outcome, err, SourceRemovalNotRemoved)
		}
	})

	t.Run("terminal directory", func(t *testing.T) {
		root := canonicalTempDir(t)
		if err := os.Mkdir(filepath.Join(root, "album"), 0o700); err != nil {
			t.Fatal(err)
		}
		outcome, err := (SourceRemover{}).RemoveWithOutcome(context.Background(), root, "album", 0, time.Time{})
		if outcome != SourceRemovalNotRemoved || !errors.Is(err, ErrNotRegular) {
			t.Fatalf("RemoveWithOutcome() = (%v, %v), want (%v, ErrNotRegular)", outcome, err, SourceRemovalNotRemoved)
		}
	})

	t.Run("cancelled context", func(t *testing.T) {
		root := canonicalTempDir(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		outcome, err := (SourceRemover{}).RemoveWithOutcome(ctx, root, "missing.flac", 0, time.Time{})
		if outcome != SourceRemovalNotRemoved || !errors.Is(err, context.Canceled) || errors.Is(err, ErrSourcePathUnavailable) {
			t.Fatalf("RemoveWithOutcome() = (%v, %v), want (%v, context.Canceled)", outcome, err, SourceRemovalNotRemoved)
		}
	})
}

func TestSourceRemoverRejectsObservableAncestorSwap(t *testing.T) {
	root, source, info := sourceFixture(t)
	parent := filepath.Join(root, "album")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	const leaf = "track.flac"
	if err := os.Rename(source, filepath.Join(parent, leaf)); err != nil {
		t.Fatal(err)
	}
	otherDir := canonicalTempDir(t)
	otherFile := filepath.Join(otherDir, leaf)
	const otherContent = "other" // Same size as the source fixture.
	if err := os.WriteFile(otherFile, []byte(otherContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(otherFile, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	otherInfo, err := os.Stat(otherFile)
	if err != nil {
		t.Fatal(err)
	}
	expected := fileversion.Stamp{SizeBytes: info.Size(), MTime: info.ModTime()}
	if !expected.Matches(otherInfo) {
		t.Fatal("replacement fixture must match the source version")
	}

	replacement := filepath.Join(root, "replacement")
	if err := os.Symlink(otherDir, replacement); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	movedParent := filepath.Join(root, "album-moved")
	opener := &sourceAncestorSwapOpener{Opener: NewOpener(), swap: func() error {
		if err := os.Rename(parent, movedParent); err != nil {
			return err
		}
		return os.Rename(replacement, parent)
	}}
	outcome, err := removeSourceWithOutcome(context.Background(), opener, root, "album/"+leaf, expected)
	if outcome != SourceRemovalNotRemoved || !errors.Is(err, ErrSourcePathUnavailable) || (!errors.Is(err, ErrLink) && !errors.Is(err, ErrNotDirectory)) {
		t.Fatalf("removal after ancestor swap = (%v, %v), want (%v, unavailable path with link or not-directory error)", outcome, err, SourceRemovalNotRemoved)
	}
	if data, err := os.ReadFile(filepath.Join(movedParent, leaf)); err != nil || string(data) != "audio" {
		t.Errorf("file in moved parent changed: contents %q, error %v", data, err)
	}
	if data, err := os.ReadFile(otherFile); err != nil || string(data) != otherContent {
		t.Errorf("unrelated file changed: contents %q, error %v", data, err)
	}
}

func TestSourceRemoverUsesCurrentParentNamespace(t *testing.T) {
	for _, test := range []struct {
		name        string
		replacement bool
		want        SourceRemovalOutcome
	}{
		{name: "missing parent", want: SourceRemovalNotRemoved},
		{name: "replacement parent missing leaf", replacement: true, want: SourceRemovalMissingLeaf},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, source, info := sourceFixture(t)
			parent := filepath.Join(root, "album")
			if err := os.Mkdir(parent, 0o700); err != nil {
				t.Fatal(err)
			}
			const leaf = "track.flac"
			if err := os.Rename(source, filepath.Join(parent, leaf)); err != nil {
				t.Fatal(err)
			}
			movedParent := filepath.Join(root, "album-moved")
			opener := &sourceAncestorSwapOpener{Opener: NewOpener(), swap: func() error {
				if err := os.Rename(parent, movedParent); err != nil {
					return err
				}
				if test.replacement {
					return os.Mkdir(parent, 0o700)
				}
				return nil
			}}
			expected := fileversion.Stamp{SizeBytes: info.Size(), MTime: info.ModTime()}
			outcome, err := removeSourceWithOutcome(context.Background(), opener, root, "album/"+leaf, expected)
			if outcome != test.want || !errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrSourcePathUnavailable) != !test.replacement {
				t.Fatalf("removal after parent rename = (%v, %v), want (%v, os.ErrNotExist)", outcome, err, test.want)
			}
			if data, err := os.ReadFile(filepath.Join(movedParent, leaf)); err != nil || string(data) != "audio" {
				t.Errorf("file in moved parent changed: contents %q, error %v", data, err)
			}
		})
	}
}

type sourceAncestorSwapOpener struct {
	Opener
	swap func() error
}

func (o *sourceAncestorSwapOpener) OpenRoot(ctx context.Context, path string) (Directory, error) {
	root, err := o.Opener.OpenRoot(ctx, path)
	if err != nil || o.swap == nil {
		return root, err
	}
	swap := o.swap
	o.swap = nil
	return sourceAncestorSwapDirectory{Directory: root, swap: swap}, nil
}

type sourceAncestorSwapDirectory struct {
	Directory
	swap func() error
}

func (d sourceAncestorSwapDirectory) OpenDir(ctx context.Context, name string) (Directory, error) {
	child, err := d.Directory.OpenDir(ctx, name)
	if err != nil {
		return nil, err
	}
	if err := d.swap(); err != nil {
		return nil, errors.Join(err, child.Close())
	}
	return child, nil
}
