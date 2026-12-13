package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/filedecision"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

type obsoleteCleanupSettingsFake struct {
	path string
	err  error
}

func (s obsoleteCleanupSettingsFake) ReadRuntimeSettings(context.Context) (settings.RuntimeSettings, error) {
	return settings.RuntimeSettings{OutputDirectory: s.path}, s.err
}

type obsoleteCleanupRepoFake struct {
	operation     *persistence.Operation
	authority     *persistence.ObsoletePublicationOutputCleanup
	getErr        error
	executeErr    error
	callbackErr   error
	callbackCalls int
	state         string
	canonicalKey  string
}

func (r *obsoleteCleanupRepoFake) GetOperation(context.Context, uuid.UUID) (*persistence.Operation, error) {
	if r.getErr != nil {
		return nil, r.getErr
	}
	op := *r.operation
	if r.state != "" {
		op.State = r.state
	}
	return &op, nil
}

func (r *obsoleteCleanupRepoFake) ReadObsoletePublicationOutputCleanup(context.Context, uuid.UUID) (*persistence.ObsoletePublicationOutputCleanup, error) {
	return r.authority, nil
}

func (r *obsoleteCleanupRepoFake) ReadPublicationFileCanonicalKey(_ context.Context, _, _, _ uuid.UUID, relative string) (string, error) {
	if r.canonicalKey != "" {
		return r.canonicalKey, nil
	}
	return relative, nil
}
func (r *obsoleteCleanupRepoFake) ExecuteObsoletePublicationOutputCleanup(ctx context.Context, _ uuid.UUID, _ int, _ int64, fn func(context.Context, persistence.ObsoletePublicationOutputCleanup) error) (bool, error) {
	if r.executeErr != nil {
		return false, r.executeErr
	}
	r.callbackCalls++
	err := fn(ctx, *r.authority)
	if r.callbackErr != nil {
		return false, r.callbackErr
	}
	return err == nil, err
}

func obsoleteCleanupFixture(t *testing.T, relative string, contents []byte) (string, persistence.ObsoletePublicationOutputCleanup) {
	t.Helper()
	root := t.TempDir()
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, filepath.FromSlash(relative))
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, contents, 0600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return root, persistence.ObsoletePublicationOutputCleanup{RelativePath: relative, NativePath: path, FileSize: info.Size(), ModifiedAt: info.ModTime()}
}

func TestObsoletePublicationOutputCleanupRemovesOnlyExactOwnedOutput(t *testing.T) {
	root, authority := obsoleteCleanupFixture(t, "Artist/Album/track.mp3", []byte("exact output"))
	id := uuid.New()
	repo := &obsoleteCleanupRepoFake{operation: &persistence.Operation{ID: id, Kind: persistence.ObsoletePublicationOutputCleanupOperationKind, State: "queued", Attempt: 1}, authority: &authority}
	runner := NewObsoletePublicationOutputCleanupRunner(repo, obsoleteCleanupSettingsFake{path: root}, publication.NewCoordinator(), sourcefs.NewOutputOpener())
	if err := runner.Execute(context.Background(), id, 7); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(authority.NativePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("owned output remains: %v", err)
	}
	if _, err := os.Stat(root); err != nil {
		t.Fatalf("root removed: %v", err)
	}
}

func TestObsoletePublicationOutputCleanupChecksFileVersion(t *testing.T) {
	t.Run("missing", func(t *testing.T) {
		root, a := obsoleteCleanupFixture(t, "album/track.mp3", []byte("before"))
		if err := os.Remove(a.NativePath); err != nil {
			t.Fatal(err)
		}
		r := newCleanupExecuteRunner(t, root, a)
		if err := r.Execute(context.Background(), uuid.MustParse("00000000-0000-4000-8000-000000000001"), 1); err != nil {
			t.Fatal(err)
		}
	})
	for _, tt := range []struct {
		name, contents string
		mtimeDelta     time.Duration
		remove         bool
	}{
		{name: "changed mtime", contents: "before", mtimeDelta: time.Second},
		{name: "changed size", contents: "longer than before"},
		{name: "same version under new directories", contents: "change", remove: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root, a := obsoleteCleanupFixture(t, "album/track.mp3", []byte("before"))
			if tt.remove {
				moved := filepath.Join(t.TempDir(), "old-root")
				if err := os.Rename(root, moved); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Dir(a.NativePath), 0700); err != nil {
					t.Fatal(err)
				}
				defer func() {
					if _, err := os.Stat(filepath.Join(moved, "album", "track.mp3")); err != nil {
						t.Errorf("file outside configured root was removed: %v", err)
					}
				}()
			}
			if err := os.WriteFile(a.NativePath, []byte(tt.contents), 0600); err != nil {
				t.Fatal(err)
			}
			mtime := a.ModifiedAt.Add(tt.mtimeDelta)
			if err := os.Chtimes(a.NativePath, mtime, mtime); err != nil {
				t.Fatal(err)
			}
			r := newCleanupExecuteRunner(t, root, a)
			err := r.Execute(t.Context(), uuid.MustParse("00000000-0000-4000-8000-000000000001"), 1)
			if (err == nil) != tt.remove {
				t.Fatalf("cleanup: %v, want removal %t", err, tt.remove)
			}
			if !tt.remove && filedecision.KindOf(err) != filedecision.RefusedBeforeMutation {
				t.Fatalf("changed file decision = %v, want refusal (%v)", filedecision.KindOf(err), err)
			}
			_, err = os.Stat(a.NativePath)
			if tt.remove && !errors.Is(err, os.ErrNotExist) || !tt.remove && err != nil {
				t.Fatalf("stat after cleanup: %v, want removal %t", err, tt.remove)
			}
		})
	}
}

func TestObsoletePublicationOutputCleanupLostSettlementRequiresRecovery(t *testing.T) {
	root, authority := obsoleteCleanupFixture(t, "album/track.mp3", []byte("before"))
	id := uuid.New()
	cause := errors.New("database unavailable")
	repo := &obsoleteCleanupRepoFake{
		operation: &persistence.Operation{ID: id, Kind: persistence.ObsoletePublicationOutputCleanupOperationKind, State: "queued", Attempt: 1},
		authority: &authority, callbackErr: cause,
	}
	runner := NewObsoletePublicationOutputCleanupRunner(repo, obsoleteCleanupSettingsFake{path: root}, publication.NewCoordinator(), sourcefs.NewOutputOpener())
	err := runner.Execute(t.Context(), id, 1)
	if !errors.Is(err, cause) || filedecision.KindOf(err) != filedecision.RecoveryRequired || repo.callbackCalls != 1 {
		t.Fatalf("cleanup settlement error = %v (decision %v, calls %d)", err, filedecision.KindOf(err), repo.callbackCalls)
	}
	if _, err := os.Stat(authority.NativePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("owned output remains: %v", err)
	}
}

func TestObsoletePublicationOutputCleanupRejectsSymlinkParent(t *testing.T) {
	root, a := obsoleteCleanupFixture(t, "Artist/Album/track.mp3", []byte("same output"))
	target := filepath.Join(t.TempDir(), "outside")
	parent := filepath.Dir(a.NativePath)
	if err := os.Rename(parent, target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, parent); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	runner := newCleanupExecuteRunner(t, root, a)
	err := runner.Execute(context.Background(), uuid.MustParse("00000000-0000-4000-8000-000000000001"), 1)
	if err == nil {
		t.Fatal("expected symlink parent rejection")
	}
	if _, err := os.Stat(filepath.Join(target, "track.mp3")); err != nil {
		t.Fatalf("output was removed: %v", err)
	}
}

func newCleanupExecuteRunner(t *testing.T, root string, authority persistence.ObsoletePublicationOutputCleanup) *ObsoletePublicationOutputCleanupRunner {
	t.Helper()
	id := uuid.MustParse("00000000-0000-4000-8000-000000000001")
	repo := &obsoleteCleanupRepoFake{operation: &persistence.Operation{ID: id, Kind: persistence.ObsoletePublicationOutputCleanupOperationKind, State: "queued", Attempt: 1}, authority: &authority}
	runner := NewObsoletePublicationOutputCleanupRunner(repo, obsoleteCleanupSettingsFake{path: root}, publication.NewCoordinator(), sourcefs.NewOutputOpener())
	return runner
}

func TestObsoletePublicationOutputCleanupExecuteSkipsCompletedAndPropagatesDatabaseError(t *testing.T) {
	id := uuid.New()
	repo := &obsoleteCleanupRepoFake{operation: &persistence.Operation{ID: id, Kind: persistence.ObsoletePublicationOutputCleanupOperationKind, State: "succeeded"}}
	runner := NewObsoletePublicationOutputCleanupRunner(repo, obsoleteCleanupSettingsFake{}, publication.NewCoordinator(), sourcefs.NewOutputOpener())
	if err := runner.Execute(context.Background(), id, 1); err != nil {
		t.Fatal(err)
	}
	if repo.callbackCalls != 0 {
		t.Fatalf("completed operation invoked cleanup %d times", repo.callbackCalls)
	}
	want := errors.New("database unavailable")
	repo.getErr = want
	if err := runner.Execute(context.Background(), id, 1); !errors.Is(err, want) {
		t.Fatalf("Execute error = %v", err)
	}
}

func TestObsoletePublicationOutputCleanupSettingsFailureDoesNotClaimOrFailOperation(t *testing.T) {
	want := errors.New("settings database unavailable")
	id := uuid.New()
	repo := &obsoleteCleanupRepoFake{operation: &persistence.Operation{ID: id, Kind: persistence.ObsoletePublicationOutputCleanupOperationKind, State: "queued", Attempt: 1}}
	runner := NewObsoletePublicationOutputCleanupRunner(repo, obsoleteCleanupSettingsFake{err: want}, publication.NewCoordinator(), sourcefs.NewOutputOpener())
	if err := runner.Execute(context.Background(), id, 3); !errors.Is(err, want) {
		t.Fatalf("Execute error = %v", err)
	}
	if repo.callbackCalls != 0 {
		t.Fatalf("cleanup callback called %d times", repo.callbackCalls)
	}
	if repo.operation.State != "queued" {
		t.Fatalf("operation state changed to %q", repo.operation.State)
	}
}
