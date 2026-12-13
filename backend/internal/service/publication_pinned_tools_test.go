package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type pinnedToolRepo struct {
	selections   []persistence.SourceAnalysisToolSelection
	installation *persistence.ToolInstallation
	root         string
	valid        bool
	guard        persistence.PublicationDeliveryGuard
}

func (r *pinnedToolRepo) PublicationToolsForDelivery(_ context.Context, guard persistence.PublicationDeliveryGuard) ([]persistence.SourceAnalysisToolSelection, *persistence.ToolInstallation, string, bool, error) {
	r.guard = guard
	return r.selections, r.installation, r.root, r.valid, nil
}
func (r *pinnedToolRepo) CheckPublicationDelivery(_ context.Context, guard persistence.PublicationDeliveryGuard) (bool, error) {
	r.guard = guard
	return r.valid, nil
}

type pinnedToolRunner func(context.Context, string, ...string) ([]byte, error)

func (r pinnedToolRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	return r(ctx, name, args...)
}

func TestPublicationPinnedToolsConfirmFrozenPairFromPersistedEvidence(t *testing.T) {
	for _, test := range []struct {
		name    string
		mutate  func(*pinnedToolRepo)
		reverse bool
		wantOK  bool
	}{
		{name: "exact frozen banners", wantOK: true},
		{name: "wrong persisted executable banner", mutate: func(repo *pinnedToolRepo) {
			repo.installation.ExecutableVerificationOutput = mustToolEvidence(map[string]string{"ffmpeg": "not-ffmpeg version 7.0 build", "ffprobe": "ffprobe version 7.0 build"})
		}},
		{name: "changed frozen selection banner", mutate: func(repo *pinnedToolRepo) {
			repo.selections[0].VersionBanner = "ffmpeg version 8.0 build"
		}},
		{name: "selection order is irrelevant", reverse: true, wantOK: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, selections, repo := pinnedToolFixture(t, true)
			if test.mutate != nil {
				test.mutate(repo)
			}
			calls := 0
			runner := pinnedToolRunner(func(context.Context, string, ...string) ([]byte, error) {
				calls++
				return nil, errors.New("ready installation binary must not execute")
			})
			if test.reverse {
				selections[0], selections[1] = selections[1], selections[0]
			}
			resolver := NewPublicationPinnedToolsResolver(repo, runner, tools.Platform{GOOS: "linux", GOARCH: "amd64"})
			pair, ok, err := resolver.Resolve(context.Background(), persistence.PublicationDeliveryGuard{}, selections)
			if (err == nil && ok) != test.wantOK {
				t.Fatalf("Resolve() ok=%v err=%v, want ok=%v", ok, err, test.wantOK)
			}
			if calls != 0 {
				t.Fatalf("Resolve() executed %d ready installation binaries", calls)
			}
			if ok && (pair.FFmpeg == "" || pair.FFprobe == "") {
				t.Fatalf("Resolve() returned an incomplete confirmed pair: %+v", pair)
			}
		})
	}
}

func TestPublicationPinnedToolsResolveRepeatedlyWithoutExecutingTools(t *testing.T) {
	_, selections, repo := pinnedToolFixture(t, true)
	calls := 0
	runner := pinnedToolRunner(func(context.Context, string, ...string) ([]byte, error) {
		calls++
		return nil, errors.New("ready installation binary must not execute")
	})
	resolver := NewPublicationPinnedToolsResolver(repo, runner, tools.Platform{GOOS: "linux", GOARCH: "amd64"})
	// Publication preparation, candidate validation, and recovery can resolve
	// the same frozen pair more than once. None of them may execute -version.
	for range 3 {
		if _, ok, err := resolver.Resolve(context.Background(), persistence.PublicationDeliveryGuard{}, selections); err != nil || !ok {
			t.Fatalf("Resolve() = ok=%v err=%v", ok, err)
		}
	}
	adapter := NewGuardedPublicationPinnedTools(resolver, persistence.PublicationDeliveryGuard{})
	if _, err := adapter.Executable(context.Background(), selections, "ffprobe"); err != nil {
		t.Fatalf("Executable(ffprobe): %v", err)
	}
	if calls != 0 {
		t.Fatalf("publication executed %d ready installation binaries", calls)
	}
}

func TestGuardedPublicationPinnedToolsResolvesOnlyKnownPairMembers(t *testing.T) {
	_, selections, repo := pinnedToolFixture(t, true)
	guard := persistence.PublicationDeliveryGuard{ApplicationAttempt: 9}
	resolver := NewPublicationPinnedToolsResolver(repo, pinnedToolRunner(func(_ context.Context, name string, _ ...string) ([]byte, error) {
		if filepath.Base(name) == "ffprobe" {
			return []byte("ffprobe version 7.0 build\n"), nil
		}
		return []byte("ffmpeg version 7.0 build\n"), nil
	}), tools.Platform{GOOS: "linux", GOARCH: "amd64"})
	adapter := NewGuardedPublicationPinnedTools(resolver, guard)
	path, err := adapter.Executable(context.Background(), selections, "ffprobe")
	if err != nil || filepath.Base(path) != "ffprobe" || repo.guard != guard {
		t.Fatalf("Executable(ffprobe) = %q, %v; guard = %+v", path, err, repo.guard)
	}
	if _, err := adapter.Executable(context.Background(), selections, "ffmpeg-extra"); err == nil {
		t.Fatal("unsupported executable name was accepted")
	}
}

func TestPublicationPinnedToolsRejectsDuplicateCallerSelectionsBeforeCommands(t *testing.T) {
	_, _, repo := pinnedToolFixture(t, true)
	selection := repo.selections[0]
	duplicates := []persistence.SourceAnalysisToolSelection{selection, selection}
	calls := 0
	resolver := NewPublicationPinnedToolsResolver(repo, pinnedToolRunner(func(context.Context, string, ...string) ([]byte, error) {
		calls++
		return nil, nil
	}), tools.Platform{GOOS: "linux", GOARCH: "amd64"})
	if _, ok, err := resolver.Resolve(context.Background(), persistence.PublicationDeliveryGuard{}, duplicates); err == nil || ok {
		t.Fatal("duplicate caller selections unexpectedly resolved")
	}
	if calls != 0 {
		t.Fatalf("runner called %d times for duplicate selections", calls)
	}
}

func TestPublicationPinnedToolsRejectMissingPairSymlinkAndCallerOverride(t *testing.T) {
	t.Run("missing ffprobe", func(t *testing.T) {
		_, _, repo := pinnedToolFixture(t, false)
		resolver := NewPublicationPinnedToolsResolver(repo, pinnedToolRunner(func(context.Context, string, ...string) ([]byte, error) {
			return []byte("ffmpeg version 7.0 build"), nil
		}), tools.Platform{GOOS: "linux", GOARCH: "amd64"})
		if _, ok, err := resolver.Resolve(context.Background(), persistence.PublicationDeliveryGuard{}, repo.selections); err == nil || ok {
			t.Fatal("missing pair unexpectedly resolved")
		}
	})
	t.Run("symlink leaf", func(t *testing.T) {
		root, _, repo := pinnedToolFixture(t, true)
		probe := filepath.Join(root, "ffmpeg", "7.0", "ffprobe")
		_ = os.Remove(probe)
		if err := os.Symlink("ffmpeg", probe); err != nil {
			t.Skip(err)
		}
		resolver := NewPublicationPinnedToolsResolver(repo, pinnedToolRunner(func(context.Context, string, ...string) ([]byte, error) {
			return []byte("ffmpeg version 7.0 build"), nil
		}), tools.Platform{GOOS: "linux", GOARCH: "amd64"})
		if _, ok, err := resolver.Resolve(context.Background(), persistence.PublicationDeliveryGuard{}, repo.selections); err == nil || ok {
			t.Fatal("symlink unexpectedly resolved")
		}
	})
	t.Run("symlink parent", func(t *testing.T) {
		root := pinnedToolsTestRoot(t)
		real := filepath.Join(root, "real")
		if err := os.MkdirAll(filepath.Join(real, "7.0"), 0o755); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(root, "ffmpeg")
		if err := os.Symlink(real, link); err != nil {
			t.Skip(err)
		}
		for _, name := range []string{"ffmpeg", "ffprobe"} {
			_ = os.WriteFile(filepath.Join(real, "7.0", name), []byte("tool"), 0o755)
		}
		repo := pinnedRepoFor(root, filepath.Join(link, "7.0"))
		resolver := NewPublicationPinnedToolsResolver(repo, pinnedToolRunner(func(context.Context, string, ...string) ([]byte, error) {
			return []byte("ffmpeg version 7.0 build"), nil
		}), tools.Platform{GOOS: "linux", GOARCH: "amd64"})
		if _, ok, err := resolver.Resolve(context.Background(), persistence.PublicationDeliveryGuard{}, repo.selections); err == nil || ok {
			t.Fatal("symlink parent unexpectedly resolved")
		}
	})
	t.Run("caller override", func(t *testing.T) {
		_, _, repo := pinnedToolFixture(t, true)
		changed := append([]persistence.SourceAnalysisToolSelection(nil), repo.selections...)
		changed[0].RelativePath = "elsewhere"
		resolver := NewPublicationPinnedToolsResolver(repo, pinnedToolRunner(func(context.Context, string, ...string) ([]byte, error) { return nil, nil }), tools.Platform{GOOS: "linux", GOARCH: "amd64"})
		if _, ok, err := resolver.Resolve(context.Background(), persistence.PublicationDeliveryGuard{}, changed); err == nil || ok {
			t.Fatal("caller path override unexpectedly resolved")
		}
	})
}

func TestPublicationPinnedToolsRechecksExactPathAndBytesNotDirectoryTimestamps(t *testing.T) {
	for _, test := range []struct {
		name        string
		replacement string
		wantOK      bool
	}{
		{name: "same bytes at registered name", replacement: "fake executable", wantOK: true},
		{name: "different bytes at same version", replacement: "fake executablE"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, _, repo := pinnedToolFixture(t, true)
			dir := filepath.Join(root, "ffmpeg", "7.0")
			path := filepath.Join(dir, "ffprobe")
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if int64(len(test.replacement)) != info.Size() {
				t.Fatal("replacement must test the same size")
			}
			resolver := &PublicationPinnedToolsResolver{platform: tools.Platform{GOOS: "linux", GOARCH: "amd64"}}
			_, ok, err := resolver.resolveHeldSnapshot(t.Context(), repo.selections, repo.installation, root, func(context.Context) (bool, error) {
				if err := os.Rename(path, path+".old"); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(test.replacement), info.Mode().Perm()); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
					t.Fatal(err)
				}
				mtime := info.ModTime().Add(-time.Hour)
				if err := os.Chtimes(dir, mtime, mtime); err != nil {
					t.Fatal(err)
				}
				return true, nil
			})
			if ok != test.wantOK || (err == nil) != test.wantOK {
				t.Fatalf("resolveHeldSnapshot() ok=%v err=%v, want ok=%v", ok, err, test.wantOK)
			}
		})
	}
}

func pinnedToolsTestRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func pinnedToolFixture(t *testing.T, both bool) (string, []persistence.SourceAnalysisToolSelection, *pinnedToolRepo) {
	t.Helper()
	root := pinnedToolsTestRoot(t)
	dir := filepath.Join(root, "ffmpeg", "7.0")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, "ffmpeg"), []byte("fake executable"), 0o755)
	if both {
		_ = os.WriteFile(filepath.Join(dir, "ffprobe"), []byte("fake executable"), 0o755)
	}
	repo := pinnedRepoFor(root, dir)
	return root, repo.selections, repo
}

func mustToolEvidence(evidence map[string]string) json.RawMessage {
	raw, err := json.Marshal(evidence)
	if err != nil {
		panic(err)
	}
	return raw
}

func pinnedRepoFor(root, dir string) *pinnedToolRepo {
	id := uuid.New()
	versions := mustToolEvidence(map[string]string{"ffmpeg": "ffmpeg version 7.0 build", "ffprobe": "ffprobe version 7.0 build"})
	now := time.Now()
	return &pinnedToolRepo{
		root: root, valid: true,
		installation: &persistence.ToolInstallation{ID: id, PackageKind: "ffmpeg", PlatformGOOS: "linux", PlatformGOARCH: "amd64", ReleaseIdentity: "7.0", RelativePath: "ffmpeg/7.0", Version: "ffmpeg 7.0 + ffprobe 7.0", State: "ready", VerifiedAt: &now, ExecutableVerificationOutput: versions},
		selections: []persistence.SourceAnalysisToolSelection{
			{PackageKind: "ffmpeg", InstallationID: id, RelativePath: "ffmpeg/7.0", Executable: "ffmpeg", Version: "ffmpeg 7.0 + ffprobe 7.0", VersionBanner: "ffmpeg version 7.0 build"},
			{PackageKind: "ffmpeg", InstallationID: id, RelativePath: "ffmpeg/7.0", Executable: "ffprobe", Version: "ffmpeg 7.0 + ffprobe 7.0", VersionBanner: "ffprobe version 7.0 build"},
		},
	}
}
