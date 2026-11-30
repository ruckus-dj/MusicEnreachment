package jobs

import (
	"path/filepath"
	"runtime"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

func TestSourceAnalysisProbeFactoryUsesSetupVersionWithoutRunningTools(t *testing.T) {
	const ffprobeBanner = "ffprobe version v8.0-custom\nCopyright (c) fixture\nBuild details retained verbatim\n"
	const canonical = "ffmpeg n8.0-custom + ffprobe v8.0-custom"

	root := t.TempDir() // No executables: starting either version command would fail.
	worker := &SourceAnalysisWorker{
		toolsDirectory: workerToolsDirectory{path: root, ok: true},
		platform:       settings.PlatformState{Platform: settings.Platform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}},
	}
	config, err := worker.preparerConfig(
		t.Context(),
		persistence.SourceAnalysisOperationSnapshot{
			Tools: []persistence.SourceAnalysisToolSelection{{
				InstallationID: uuid.New(), Executable: "ffprobe", RelativePath: "ffmpeg-package",
				Version: canonical, VersionBanner: ffprobeBanner,
			}},
		},
		&persistence.SourceAnalysisWork{SizeBytes: 1},
		uuid.New(),
		1,
		2,
		persistence.SourceStepProbe,
	)
	if err != nil {
		t.Fatalf("build probe config: %v", err)
	}
	name := "ffprobe"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if want := filepath.Join(root, "ffmpeg-package", name); config.ProbeExecutable != want {
		t.Fatalf("probe path = %q, want %q", config.ProbeExecutable, want)
	}
	if config.FFProbeVersion != ffprobeBanner {
		t.Fatalf("cache version = %q, want exact Setup ffprobe banner", config.FFProbeVersion)
	}
	if _, err := config.ProbeFactory(config.ProbeExecutable); err != nil {
		t.Fatalf("construct probe without running tools: %v", err)
	}
}
