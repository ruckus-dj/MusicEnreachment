//go:build linux || darwin

package sourcefs

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
)

func TestSourceRemovalUnlinkMissingAfterSuccessfulLookup(t *testing.T) {
	root, path, info := sourceFixture(t)
	parent, err := NewOpener().OpenRoot(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := parent.Close(); err != nil {
			t.Error(err)
		}
	})
	ctx := &beforeSourceUnlinkContext{Context: t.Context(), beforeUnlink: func() {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}}
	outcome, err := parent.(sourceRemovalDirectory).removeSourceLeaf(ctx, "track.flac", fileversion.Stamp{
		SizeBytes: info.Size(),
		MTime:     info.ModTime(),
	})
	if outcome != SourceRemovalUncertain || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removal after a successful lookup = (%v, %v), want (%v, os.ErrNotExist)", outcome, err, SourceRemovalUncertain)
	}
}

func TestSourceRemovalUnlinkRetainsPermissionError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory mode does not restrict root")
	}
	root, path, info := sourceFixture(t)
	wantBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(root, 0o700); err != nil {
			t.Error(err)
		}
	})
	outcome, err := (SourceRemover{}).RemoveWithOutcome(t.Context(), root, "track.flac", info.Size(), info.ModTime())
	if outcome != SourceRemovalNotRemoved || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("removal in non-writable parent = (%v, %v), want (%v, os.ErrPermission)", outcome, err, SourceRemovalNotRemoved)
	}
	if gotBytes, err := os.ReadFile(path); err != nil || string(gotBytes) != string(wantBytes) {
		t.Fatalf("source changed after denied removal: got %q, err=%v", gotBytes, err)
	}
}

// Use the last pre-unlink cancellation checkpoint to arrange the race without
// changing the production syscall path or depending on scheduling.
type beforeSourceUnlinkContext struct {
	context.Context
	checks       int
	beforeUnlink func()
}

func (ctx *beforeSourceUnlinkContext) Err() error {
	ctx.checks++
	if ctx.checks == 2 {
		ctx.beforeUnlink()
	}
	return ctx.Context.Err()
}
