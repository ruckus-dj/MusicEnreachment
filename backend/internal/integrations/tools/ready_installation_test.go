package tools

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type countingLifecycleRunner struct{ calls int }

func (runner *countingLifecycleRunner) Run(_ context.Context, executable string, _ ...string) ([]byte, error) {
	runner.calls++
	if strings.Contains(filepath.Base(executable), "ffprobe") {
		return []byte("ffprobe version 8.0"), nil
	}
	return []byte("ffmpeg version 8.0"), nil
}

func TestInstallationRunsVersionQueryAndReadyConfirmationDoesNot(t *testing.T) {
	staging, root := t.TempDir(), t.TempDir()
	writeExecutables(t, staging, "linux")
	runner := &countingLifecycleRunner{}
	lifecycle := NewLifecycle(runner)
	relative, evidence, err := lifecycle.Materialize(context.Background(), staging, root, PackageFFmpeg, "8.0", MaterializeOptions{GOOS: "linux", GOARCH: "amd64"})
	if err != nil {
		t.Fatal(err)
	}
	if runner.calls != 2 {
		t.Fatalf("installation version queries = %d, want 2", runner.calls)
	}
	canonical, err := CanonicalPackageVersion(evidence, PackageFFmpeg, "linux")
	if err != nil {
		t.Fatal(err)
	}
	runner.calls = 0
	confirmed, err := lifecycle.ConfirmReadyInstallation(context.Background(), root, ReadyInstallation{
		PackageKind: PackageFFmpeg, ReleaseIdentity: "8.0", RelativePath: relative,
		Version: canonical, GOOS: "linux", Evidence: evidence,
	})
	if err != nil || confirmed.Version != canonical {
		t.Fatalf("ConfirmReadyInstallation() = %+v, %v", confirmed, err)
	}
	if runner.calls != 0 {
		t.Fatalf("ready confirmation executed %d managed binaries", runner.calls)
	}
}

func TestReadyConfirmationAcceptsStoredPatchBuildForMinorRelease(t *testing.T) {
	staging, root := t.TempDir(), t.TempDir()
	writeExecutables(t, staging, "linux")
	runner := &countingLifecycleRunner{}
	lifecycle := NewLifecycle(runner)
	relative, _, err := lifecycle.Materialize(context.Background(), staging, root, PackageFFmpeg, "8.0", MaterializeOptions{GOOS: "linux", GOARCH: "amd64"})
	if err != nil {
		t.Fatal(err)
	}
	evidence := map[string]string{"ffmpeg": "ffmpeg version 8.0.1", "ffprobe": "ffprobe version 8.0.1"}
	canonical, err := CanonicalPackageVersion(evidence, PackageFFmpeg, "linux")
	if err != nil {
		t.Fatal(err)
	}
	runner.calls = 0
	confirmed, err := lifecycle.ConfirmReadyInstallation(context.Background(), root, ReadyInstallation{
		PackageKind: PackageFFmpeg, ReleaseIdentity: "8.0", RelativePath: relative,
		Version: canonical, GOOS: "linux", Evidence: evidence,
	})
	if err != nil || confirmed.Version != canonical {
		t.Fatalf("ConfirmReadyInstallation() = %+v, %v", confirmed, err)
	}
	if runner.calls != 0 {
		t.Fatalf("ready confirmation executed %d managed binaries", runner.calls)
	}
}

func TestReadyConfirmationRejectsMissingUnsafeAndMismatchedInstallations(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*testing.T, string, *ReadyInstallation)
	}{
		{name: "missing executable", mutate: func(t *testing.T, root string, installation *ReadyInstallation) {
			if err := os.Remove(filepath.Join(root, installation.RelativePath, "ffprobe")); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "symlink executable", mutate: func(t *testing.T, root string, installation *ReadyInstallation) {
			path := filepath.Join(root, installation.RelativePath, "ffprobe")
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("ffmpeg", path); err != nil {
				t.Skip(err)
			}
		}},
		{name: "path identity mismatch", mutate: func(_ *testing.T, _ string, installation *ReadyInstallation) {
			installation.RelativePath = "ffmpeg/9.0"
		}},
		{name: "canonical version mismatch", mutate: func(_ *testing.T, _ string, installation *ReadyInstallation) {
			installation.Version = "ffmpeg 9.0 + ffprobe 9.0"
		}},
		{name: "persisted evidence mismatch", mutate: func(_ *testing.T, _ string, installation *ReadyInstallation) {
			installation.Evidence = map[string]string{"ffmpeg": "ffmpeg version 9.0", "ffprobe": "ffprobe version 9.0"}
		}},
		{name: "stored banner does not match release identity", mutate: func(_ *testing.T, _ string, installation *ReadyInstallation) {
			installation.Evidence = map[string]string{"ffmpeg": "ffmpeg version 9.0", "ffprobe": "ffprobe version 9.0"}
			installation.Version = "ffmpeg 9.0 + ffprobe 9.0"
		}},
		{name: "non-executable executable", mutate: func(t *testing.T, root string, installation *ReadyInstallation) {
			if runtime.GOOS == "windows" {
				t.Skip("Windows file modes do not carry executable bits")
			}
			if err := os.Chmod(filepath.Join(root, installation.RelativePath, "ffprobe"), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			staging, root := t.TempDir(), t.TempDir()
			writeExecutables(t, staging, "linux")
			runner := &countingLifecycleRunner{}
			lifecycle := NewLifecycle(runner)
			relative, evidence, err := lifecycle.Materialize(context.Background(), staging, root, PackageFFmpeg, "8.0", MaterializeOptions{GOOS: "linux", GOARCH: "amd64"})
			if err != nil {
				t.Fatal(err)
			}
			canonical, err := CanonicalPackageVersion(evidence, PackageFFmpeg, "linux")
			if err != nil {
				t.Fatal(err)
			}
			runner.calls = 0
			installation := ReadyInstallation{
				PackageKind: PackageFFmpeg, ReleaseIdentity: "8.0", RelativePath: relative,
				Version: canonical, GOOS: "linux", Evidence: evidence,
			}
			test.mutate(t, root, &installation)
			if _, err := lifecycle.ConfirmReadyInstallation(context.Background(), root, installation); err == nil {
				t.Fatal("unsafe ready installation was confirmed")
			}
			if runner.calls != 0 {
				t.Fatalf("ready confirmation executed %d managed binaries", runner.calls)
			}
		})
	}
}

func TestReadyConfirmationRejectsSymlinkedPackageDirectory(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	real := filepath.Join(outside, "8.0")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range ExpectedExecutables(PackageFFmpeg, "linux") {
		if err := os.WriteFile(filepath.Join(real, name), []byte("binary"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(root, "ffmpeg")); err != nil {
		t.Skip(err)
	}
	evidence := map[string]string{"ffmpeg": "ffmpeg version 8.0", "ffprobe": "ffprobe version 8.0"}
	canonical, err := CanonicalPackageVersion(evidence, PackageFFmpeg, "linux")
	if err != nil {
		t.Fatal(err)
	}
	_, err = ConfirmReadyInstallation(root, ReadyInstallation{
		PackageKind: PackageFFmpeg, ReleaseIdentity: "8.0", RelativePath: "ffmpeg/8.0",
		Version: canonical, GOOS: "linux", Evidence: evidence,
	})
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("symlinked package directory error = %v", err)
	}
}
