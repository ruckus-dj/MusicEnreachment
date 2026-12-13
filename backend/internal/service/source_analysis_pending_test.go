package service

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestPendingStepsContainsOnlyEnumeratedPendingSteps(t *testing.T) {
	works := []persistence.SourceAnalysisPendingWork{
		{Steps: []persistence.SourceAnalysisStep{{Step: string(persistence.SourceStepSHA256)}, {Step: string(persistence.SourceStepProbe)}}},
		{Steps: []persistence.SourceAnalysisStep{{Step: string(persistence.SourceStepFingerprint)}}},
	}
	got := pendingSteps(works)
	for _, step := range []persistence.SourceStepName{
		persistence.SourceStepSHA256, persistence.SourceStepProbe, persistence.SourceStepFingerprint,
	} {
		if !got[step] {
			t.Errorf("pending step %q was omitted", step)
		}
	}
	if len(got) != 3 {
		t.Fatalf("got %d pending steps, want exactly 3", len(got))
	}
}

func TestRetainedPendingStepKeepsOnlyIntentAndSeparatesNeverAdmittedWork(t *testing.T) {
	workID := uuid.New()
	stepName := string(persistence.SourceStepFingerprint)
	rerun, shaEnabled, cacheOnly := false, true, false
	original := persistence.SourceAnalysisToolSelection{
		PackageKind: "fpcalc", InstallationID: uuid.New(), RelativePath: "fpcalc/1.5.0",
		Executable: "fpcalc", Version: "1.5.0", VersionBanner: "fpcalc version 1.5.0",
	}
	raw, err := persistence.ProjectSourceAnalysisStepSnapshot(persistence.SourceAnalysisOperationSnapshot{
		SchemaVersion: persistence.SourceAnalysisOperationSnapshotVersion,
		Mode:          persistence.SourceAnalysisModeSingleStep,
		WorkIDs:       []uuid.UUID{workID}, TargetWorkID: &workID, TargetStep: &stepName,
		RerunTarget: &rerun, SHA256Enabled: &shaEnabled, CacheOnlyReuse: &cacheOnly,
		ToolsReadRequired: true, Tools: []persistence.SourceAnalysisToolSelection{original},
	}, workID, persistence.SourceStepFingerprint)
	if err != nil {
		t.Fatal(err)
	}
	retained := persistence.SourceAnalysisPendingWork{
		Work:  persistence.SourceAnalysisWork{ID: workID, SHA256Enabled: true},
		Steps: []persistence.SourceAnalysisStep{{WorkID: workID, Step: stepName, State: "pending", InputSnapshot: raw}},
	}
	neverAdmitted := persistence.SourceAnalysisPendingWork{
		Work:  persistence.SourceAnalysisWork{ID: uuid.New(), SHA256Enabled: true},
		Steps: []persistence.SourceAnalysisStep{{Step: stepName}},
	}
	ordinary, intents, malformed := separateRetainedSourceAnalysisSteps([]persistence.SourceAnalysisPendingWork{retained, neverAdmitted})
	if len(malformed) != 0 || len(intents) != 1 || len(ordinary) != 1 || ordinary[0].Work.ID != neverAdmitted.Work.ID {
		t.Fatalf("ordinary=%+v intents=%+v malformed=%+v", ordinary, intents, malformed)
	}
	snapshot := intents[0].Snapshot
	if len(snapshot.Tools) != 0 || snapshot.CacheOnlyFPCalcVersion != "" {
		t.Fatalf("retained snapshot contains a historical tool pin: %+v", snapshot)
	}
	if got := intents[0].Snapshot.CacheOnlyReuse; got == nil || *got {
		t.Fatal("retained step should not be cache-only")
	}
}

func TestPendingSourceAnalysisCurrentPopulationIncludesBothPolicies(t *testing.T) {
	rootPath, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	filePath := filepath.Join(rootPath, "current.flac")
	if err := os.WriteFile(filePath, []byte("audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filePath)
	if err != nil {
		t.Fatal(err)
	}
	mtime := info.ModTime().UTC().Truncate(time.Microsecond)
	rootID := uuid.New()
	staleEnabled := pendingWork(rootID, rootPath, "stale.flac", info.Size(), mtime, true)
	currentDisabled := pendingWork(rootID, rootPath, "current.flac", info.Size(), mtime, false)

	// Filesystem filtering happens once for the population, then both policies
	// remain available for this admission pass.
	current := currentPendingSourceAnalysisCohorts(t.Context(), []persistence.SourceAnalysisPendingWork{staleEnabled, currentDisabled})
	if len(current) != 1 || current[0].Work.SHA256Enabled {
		t.Fatalf("got population %#v, want only current SHA-disabled work", current)
	}
}

func TestSamePendingSourceIdentityRequiresObservedVersion(t *testing.T) {
	stamp := time.Date(2026, 9, 2, 8, 30, 0, 123456000, time.UTC)
	before := pendingWork(uuid.New(), "/music", "track.flac", 5, stamp, true)
	after := before
	after.Work.Mtime = stamp.Add(789 * time.Nanosecond)
	if !samePendingSourceIdentity(before, after) {
		t.Fatal("sub-microsecond difference changed the pending work identity")
	}
	after.Location.Mtime = stamp.Add(time.Microsecond)
	if samePendingSourceIdentity(before, after) {
		t.Fatal("whole-microsecond difference matched the pending identity")
	}
	before.Location.Mtime, after.Location.Mtime = time.Time{}, time.Time{}
	if samePendingSourceIdentity(before, after) {
		t.Fatal("two unavailable versions matched the pending identity")
	}
}

func pendingWork(rootID uuid.UUID, rootPath, relativePath string, size int64, mtime time.Time, shaEnabled bool) persistence.SourceAnalysisPendingWork {
	return persistence.SourceAnalysisPendingWork{
		Root:     persistence.SourceRoot{ID: rootID, ConfiguredPath: rootPath, InventoryPath: &rootPath},
		Work:     persistence.SourceAnalysisWork{ID: uuid.New(), SourceRootID: rootID, ConfiguredPath: rootPath, InventoryPath: rootPath, RelativePath: relativePath, SizeBytes: size, Mtime: mtime, SHA256Enabled: shaEnabled},
		Location: persistence.SourceLocation{SourceRootID: rootID, RelativePath: relativePath, SizeBytes: size, Mtime: mtime},
	}
}

func TestPendingSourceFileCurrentRejectsUnavailableOrMismatchedWorkBeforeOpening(t *testing.T) {
	configuredPath := "/music"
	work := persistence.SourceAnalysisPendingWork{
		Root:     persistence.SourceRoot{ID: uuid.New(), ConfiguredPath: configuredPath, InventoryPath: &configuredPath},
		Work:     persistence.SourceAnalysisWork{ConfiguredPath: configuredPath, InventoryPath: configuredPath, RelativePath: "song.flac"},
		Location: persistence.SourceLocation{RelativePath: "song.flac"},
	}
	work.Root.InventoryPath = nil
	if pendingSourceFileCurrent(t.Context(), work) {
		t.Fatal("work on a root without inventory should not be dispatched")
	}
	work.Root.InventoryPath = &configuredPath
	work.Work.RelativePath = "other.flac"
	if pendingSourceFileCurrent(t.Context(), work) {
		t.Fatal("work whose immutable path differs from the location should not be dispatched")
	}
}
