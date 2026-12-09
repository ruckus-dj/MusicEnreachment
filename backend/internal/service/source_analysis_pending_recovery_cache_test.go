package service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

type pendingRecoveryCacheRepositoryFixture struct {
	sourceAnalysisStartRepositoryFixture
	works          []persistence.SourceAnalysisPendingWork
	steps          map[uuid.UUID][]persistence.SourceAnalysisStep
	details        map[uuid.UUID]*persistence.SourceLocationDetailSnapshot
	fingerprint    *persistence.SourceFingerprintResult
	probe          *persistence.SourceMediaVariant
	probeChanged   bool
	missingInstall uuid.UUID
	probeLookups   []pendingProbeLookup
	fpLookups      [][sha256.Size]byte
	failures       []persistence.SourceAnalysisStepSelection
	reused         []persistence.SourceAnalysisStepSelection
	fpVersions     []string
}

type pendingProbeLookup struct {
	digest  [sha256.Size]byte
	version string
	policy  int
}

type pendingBatchAdmissionFixture struct {
	*pendingRecoveryCacheRepositoryFixture
}

func (repository *pendingBatchAdmissionFixture) CreateNormalizedSourceAnalysisOperationAndEnqueue(_ context.Context, operation *persistence.Operation, _ persistence.RiverInserter, _ river.JobArgs, _ *river.InsertOpts) error {
	snapshot, err := persistence.DecodeSourceAnalysisOperationSnapshot(operation.InputSnapshot)
	if err != nil {
		return err
	}
	repository.created = append(repository.created, operation)
	for _, selection := range snapshot.SelectedSteps {
		rows := repository.steps[selection.WorkID]
		remaining := rows[:0]
		for _, row := range rows {
			if row.Step != string(selection.Step) {
				remaining = append(remaining, row)
			}
		}
		repository.steps[selection.WorkID] = remaining
	}
	return nil
}

func (repository *pendingBatchAdmissionFixture) ListPendingSourceAnalysisWork(ctx context.Context, rootID uuid.UUID) ([]persistence.SourceAnalysisPendingWork, error) {
	works, err := repository.pendingRecoveryCacheRepositoryFixture.ListPendingSourceAnalysisWork(ctx, rootID)
	if err != nil {
		return nil, err
	}
	sort.Slice(works, func(i, j int) bool {
		return works[i].Work.ID.String() < works[j].Work.ID.String()
	})
	return works, nil
}

var _ sourceAnalysisPendingRepository = (*pendingRecoveryCacheRepositoryFixture)(nil)

func (repository *pendingRecoveryCacheRepositoryFixture) ListPendingSourceAnalysisRoots(context.Context) ([]persistence.SourceRoot, error) {
	if len(repository.works) == 0 {
		return nil, nil
	}
	return []persistence.SourceRoot{repository.works[0].Root}, nil
}

func (repository *pendingRecoveryCacheRepositoryFixture) ListPendingSourceAnalysisWork(context.Context, uuid.UUID) ([]persistence.SourceAnalysisPendingWork, error) {
	works := make([]persistence.SourceAnalysisPendingWork, 0, len(repository.works))
	for _, work := range repository.works {
		work.Steps = append([]persistence.SourceAnalysisStep(nil), repository.steps[work.Work.ID]...)
		if len(work.Steps) != 0 {
			works = append(works, work)
		}
	}
	return works, nil
}

func (repository *pendingRecoveryCacheRepositoryFixture) ReadPendingSourceAnalysisWorkBatch(ctx context.Context, rootID uuid.UUID, workIDs []uuid.UUID) ([]persistence.SourceAnalysisPendingWork, error) {
	works, err := repository.ListPendingSourceAnalysisWork(ctx, rootID)
	if err != nil {
		return nil, err
	}
	selected := make(map[uuid.UUID]struct{}, len(workIDs))
	for _, id := range workIDs {
		selected[id] = struct{}{}
	}
	result := make([]persistence.SourceAnalysisPendingWork, 0, len(workIDs))
	for _, work := range works {
		if _, ok := selected[work.Work.ID]; ok {
			result = append(result, work)
		}
	}
	return result, nil
}

func (repository *pendingRecoveryCacheRepositoryFixture) FailPendingSourceAnalysisStep(_ context.Context, _ uuid.UUID, workID uuid.UUID, step persistence.SourceStepName, _ string) (bool, error) {
	repository.failures = append(repository.failures, persistence.SourceAnalysisStepSelection{WorkID: workID, Step: step})
	rows := repository.steps[workID]
	remaining := rows[:0]
	for _, row := range rows {
		if row.Step != string(step) {
			remaining = append(remaining, row)
		}
	}
	repository.steps[workID] = remaining
	return len(remaining) != len(rows), nil
}

func (repository *pendingRecoveryCacheRepositoryFixture) ReadSourceLocationDetail(_ context.Context, rootID, locationID uuid.UUID) (*persistence.SourceLocationDetailSnapshot, error) {
	for _, work := range repository.works {
		if work.Root.ID == rootID && work.Location.ID == locationID {
			return repository.details[work.Work.ID], nil
		}
	}
	return nil, persistence.ErrSourceLocationNotFound
}

func (repository *pendingRecoveryCacheRepositoryFixture) GetInstallation(_ context.Context, id uuid.UUID) (*persistence.ToolInstallation, error) {
	if id == repository.missingInstall {
		return nil, sql.ErrNoRows
	}
	return repository.installation, nil
}

func (repository *pendingRecoveryCacheRepositoryFixture) LookupSourceProbe(_ context.Context, digest [sha256.Size]byte, version string, policy int) (*persistence.SourceMediaVariant, bool, error) {
	repository.probeLookups = append(repository.probeLookups, pendingProbeLookup{digest: digest, version: version, policy: policy})
	cached := repository.probe
	if cached != nil && *cached.FFProbeVersion == version && *cached.AnalysisPolicyVersion == policy {
		return cached, true, nil
	}
	return nil, false, nil
}

func (repository *pendingRecoveryCacheRepositoryFixture) LookupSourceFingerprint(_ context.Context, digest [sha256.Size]byte) (*persistence.SourceFingerprintResult, bool, error) {
	repository.fpLookups = append(repository.fpLookups, digest)
	return repository.fingerprint, repository.fingerprint != nil, nil
}

func (repository *pendingRecoveryCacheRepositoryFixture) ReusePendingSourceAnalysisCache(
	_ context.Context, _ uuid.UUID, workID uuid.UUID, step persistence.SourceStepName, _ uuid.UUID, expectedVersion string, _ settings.Platform,
) (bool, error) {
	if step == persistence.SourceStepProbe && repository.probeChanged {
		return false, persistence.ErrPendingSourceProbeVersionChanged
	}
	if step == persistence.SourceStepFingerprint {
		repository.fpVersions = append(repository.fpVersions, expectedVersion)
	}
	rows := repository.steps[workID]
	remaining := rows[:0]
	changed := false
	for _, row := range rows {
		if row.Step == string(step) {
			changed = true
			continue
		}
		remaining = append(remaining, row)
	}
	repository.steps[workID] = remaining
	if changed {
		repository.reused = append(repository.reused, persistence.SourceAnalysisStepSelection{WorkID: workID, Step: step})
	}
	return changed, nil
}

func TestPendingSourceAnalysisAdmitsOneBatchPerWorkWithExactSteps(t *testing.T) {
	rootPath, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rootID := uuid.New()
	tool := persistence.SourceAnalysisToolSelection{
		PackageKind: "fpcalc", InstallationID: uuid.New(), RelativePath: "fpcalc/1.5.0",
		Executable: "fpcalc", Version: "1.5.0", VersionBanner: "fpcalc version 1.5.0",
	}
	base := &pendingRecoveryCacheRepositoryFixture{
		sourceAnalysisStartRepositoryFixture: sourceAnalysisStartRepositoryFixture{operations: map[uuid.UUID]*persistence.Operation{}},
		steps:                                map[uuid.UUID][]persistence.SourceAnalysisStep{},
		details:                              map[uuid.UUID]*persistence.SourceLocationDetailSnapshot{},
	}
	base.installation = &persistence.ToolInstallation{
		ID: tool.InstallationID, PackageKind: tool.PackageKind, State: "ready", RelativePath: tool.RelativePath,
		PlatformGOOS: "linux", PlatformGOARCH: "amd64", Version: tool.Version, VerifiedAt: new(time.Now()),
		ExecutableVerificationOutput: []byte(`{"fpcalc":"fpcalc version 1.5.0"}`),
	}
	fixture := &pendingBatchAdmissionFixture{pendingRecoveryCacheRepositoryFixture: base}
	wantSteps := map[uuid.UUID]persistence.SourceStepName{}
	for index, step := range []persistence.SourceStepName{persistence.SourceStepSHA256, persistence.SourceStepFingerprint} {
		filePath := filepath.Join(rootPath, string(rune('a'+index))+".flac")
		if err := os.WriteFile(filePath, []byte("audio "+string(rune('1'+index))), 0o600); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(filePath)
		if err != nil {
			t.Fatal(err)
		}
		work := pendingWork(rootID, rootPath, filepath.Base(filePath), info.Size(), info.ModTime().UTC().Truncate(time.Microsecond), true)
		workID, locationID := uuid.New(), uuid.New()
		work.Work.ID, work.Work.LocationID = workID, locationID
		work.Work.CurrentLocationID = &locationID
		work.Location.ID = locationID
		wantSteps[workID] = step
		work.Steps = nil
		work.Steps = append(work.Steps, persistence.SourceAnalysisStep{WorkID: workID, Step: string(step), State: "pending"})
		fixture.works = append(fixture.works, work)
		fixture.steps[workID] = append([]persistence.SourceAnalysisStep(nil), work.Steps...)
		fixture.details[workID] = &persistence.SourceLocationDetailSnapshot{Root: &work.Root, Location: &work.Location, Work: &work.Work}
	}
	service := NewSourceAnalysisOperations(fixture, sourceAnalysisStartSetupFixture(true), sourceAnalysisStartRuntimeFixture(settings.RuntimeSettings{
		ActiveFPCalcInstallation: tool.InstallationID.String(),
	}), settings.PlatformState{Platform: settings.Platform{GOOS: "linux", GOARCH: "amd64"}}, sourceAnalysisStartRiverFixture{})

	if _, err := service.AdmitPending(context.Background(), rootID); err != nil {
		t.Fatal(err)
	}
	if len(fixture.created) != 2 {
		t.Fatalf("admitted %d operations, want one per pending work item; prerequisite failures: %+v; pending: %+v", len(fixture.created), fixture.failures, fixture.steps)
	}
	for index, operation := range fixture.created {
		snapshot, err := persistence.DecodeSourceAnalysisOperationSnapshot(operation.InputSnapshot)
		if err != nil {
			t.Fatalf("decode admitted operation %d: %v", index, err)
		}
		if len(snapshot.WorkIDs) != 1 || len(snapshot.SelectedSteps) != 1 {
			t.Errorf("operation %d selected work/steps = %v/%v, want exactly one work and one selected step", index, snapshot.WorkIDs, snapshot.SelectedSteps)
			continue
		}
		wantStep, exists := wantSteps[snapshot.WorkIDs[0]]
		if !exists || snapshot.SelectedSteps[0] != (persistence.SourceAnalysisStepSelection{WorkID: snapshot.WorkIDs[0], Step: wantStep}) {
			t.Errorf("operation %d selected work/steps = %v/%v, want exact step %q for its work", index, snapshot.WorkIDs, snapshot.SelectedSteps, wantStep)
		}
	}
}

func TestRetainedRecoveryUsesApplicableCurrentCache(t *testing.T) {
	for _, tt := range []struct {
		name          string
		probeCache    string
		activeProbe   bool
		probeChanged  bool
		rerun         bool
		ordinaryProbe bool
	}{
		{name: "old probe cache misses, fingerprint needs no fpcalc", probeCache: "ffprobe version 7", activeProbe: true},
		{name: "compatible current probe and fingerprint hit", probeCache: "ffprobe version 8", activeProbe: true},
		{name: "no active probe does not reuse an old banner", probeCache: "ffprobe version 7"},
		{name: "explicit fingerprint rerun bypasses cache", probeCache: "ffprobe version 8", activeProbe: true, rerun: true},
		{name: "active probe change leaves the step pending", probeCache: "ffprobe version 8", activeProbe: true, probeChanged: true},
		{
			name: "active probe change leaves never-admitted probe pending", probeCache: "ffprobe version 8",
			activeProbe: true, probeChanged: true, ordinaryProbe: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			testRetainedRecoveryCache(t, tt.probeCache, tt.activeProbe, tt.probeChanged, tt.rerun, tt.ordinaryProbe)
		})
	}
}

func testRetainedRecoveryCache(t *testing.T, probeCache string, activeProbe, probeChanged, rerun, ordinaryProbe bool) {
	t.Helper()
	rootPath, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rootID, ownerID := uuid.New(), uuid.New()
	rawSHA := sha256.Sum256([]byte("audio"))
	toolProbe := persistence.SourceAnalysisToolSelection{PackageKind: "ffmpeg", InstallationID: uuid.New(), RelativePath: "ffmpeg/8", Executable: "ffprobe", Version: "ffmpeg 8 + ffprobe 8", VersionBanner: "ffprobe version 8"}
	toolFP := persistence.SourceAnalysisToolSelection{PackageKind: "fpcalc", InstallationID: uuid.New(), RelativePath: "fpcalc/1.5", Executable: "fpcalc", Version: "1.5.0", VersionBanner: "fpcalc version 1.5.0"}
	fixture := &pendingRecoveryCacheRepositoryFixture{
		sourceAnalysisStartRepositoryFixture: sourceAnalysisStartRepositoryFixture{operations: map[uuid.UUID]*persistence.Operation{}},
		steps:                                map[uuid.UUID][]persistence.SourceAnalysisStep{}, details: map[uuid.UUID]*persistence.SourceLocationDetailSnapshot{},
		fingerprint:    &persistence.SourceFingerprintResult{ID: uuid.New(), FPCalcVersion: "1.4.0"},
		missingInstall: toolFP.InstallationID,
		probeChanged:   probeChanged,
		probe: &persistence.SourceMediaVariant{
			ID: uuid.New(), FFProbeVersion: &probeCache, AnalysisPolicyVersion: new(persistence.SourceAnalysisPolicyVersion),
		},
	}
	for index, entry := range []struct {
		step string
		tool persistence.SourceAnalysisToolSelection
	}{{string(persistence.SourceStepProbe), toolProbe}, {string(persistence.SourceStepFingerprint), toolFP}} {
		filePath := filepath.Join(rootPath, string(rune('a'+index))+".flac")
		if err := os.WriteFile(filePath, []byte("audio"), 0o600); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(filePath)
		if err != nil {
			t.Fatal(err)
		}
		mtime := info.ModTime().UTC().Truncate(time.Microsecond)
		workID, locationID := uuid.New(), uuid.New()
		work := pendingWork(rootID, rootPath, filepath.Base(filePath), info.Size(), mtime, true)
		work.Work.ID, work.Work.LocationID = workID, locationID
		work.Work.CurrentLocationID = &locationID
		work.Location.ID = locationID
		work.Steps = nil
		step := persistence.SourceAnalysisStep{WorkID: workID, Step: entry.step, State: "pending", LastOperationID: &ownerID}
		stepName := entry.step
		run, shaEnabled, cacheOnly := rerun && entry.step == string(persistence.SourceStepFingerprint), true, false
		historicalTool := entry.tool
		if historicalTool.Executable == "ffprobe" {
			historicalTool.VersionBanner = "ffprobe version 7"
		}
		raw, err := persistence.ProjectSourceAnalysisStepSnapshot(persistence.SourceAnalysisOperationSnapshot{
			SchemaVersion: persistence.SourceAnalysisOperationSnapshotVersion, Mode: persistence.SourceAnalysisModeSingleStep,
			WorkIDs: []uuid.UUID{workID}, TargetWorkID: &workID, TargetStep: &stepName,
			RerunTarget: &run, SHA256Enabled: &shaEnabled, CacheOnlyReuse: &cacheOnly,
			ToolsReadRequired: true, Tools: []persistence.SourceAnalysisToolSelection{historicalTool},
		}, workID, persistence.SourceStepName(entry.step))
		if err != nil {
			t.Fatal(err)
		}
		step.InputSnapshot = raw
		if ordinaryProbe && stepName == string(persistence.SourceStepProbe) {
			step.InputSnapshot = nil
			step.LastOperationID = nil
		}
		fixture.works = append(fixture.works, work)
		fixture.steps[workID] = []persistence.SourceAnalysisStep{step}
		fixture.details[workID] = &persistence.SourceLocationDetailSnapshot{
			Root: &work.Root, Location: &work.Location, Work: &work.Work,
			SHAVariant: &persistence.SourceMediaVariant{SourceSHA256: rawSHA[:]},
		}
	}
	fixture.normalizedWork = &fixture.works[0].Work
	fixture.normalizedLocation = &fixture.works[0].Location
	fixture.installation = &persistence.ToolInstallation{ID: toolProbe.InstallationID, PackageKind: "ffmpeg", State: "ready", RelativePath: toolProbe.RelativePath,
		PlatformGOOS: "linux", PlatformGOARCH: "amd64", Version: "ffmpeg 8 + ffprobe 8", VerifiedAt: new(time.Now()), ExecutableVerificationOutput: []byte(`{"ffmpeg":"ffmpeg version 8","ffprobe":"ffprobe version 8"}`)}
	runtime := settings.RuntimeSettings{ActiveFPCalcInstallation: toolFP.InstallationID.String()}
	if activeProbe {
		runtime.ActiveFFmpegInstallation = toolProbe.InstallationID.String()
	}
	service := NewSourceAnalysisOperations(
		fixture,
		sourceAnalysisStartSetupFixture(true),
		sourceAnalysisStartRuntimeFixture(runtime),
		settings.PlatformState{Platform: settings.Platform{GOOS: "linux", GOARCH: "amd64"}},
		sourceAnalysisStartRiverFixture{},
	)

	operation, err := service.AdmitPending(context.Background(), rootID)
	if err != nil {
		t.Fatal(err)
	}
	probe := persistence.SourceAnalysisStepSelection{WorkID: fixture.works[0].Work.ID, Step: persistence.SourceStepProbe}
	fp := persistence.SourceAnalysisStepSelection{WorkID: fixture.works[1].Work.ID, Step: persistence.SourceStepFingerprint}
	var wantReused, wantFailed []persistence.SourceAnalysisStepSelection
	if rerun {
		wantFailed = append(wantFailed, fp)
		if len(fixture.fpLookups) != 0 {
			t.Errorf("explicit rerun unexpectedly looked up fingerprint cache: %x", fixture.fpLookups)
		}
	} else {
		wantReused = append(wantReused, fp)
		if len(fixture.fpLookups) != 1 || fixture.fpLookups[0] != rawSHA {
			t.Errorf("fingerprint lookups = %x, want only the successful SHA digest %x", fixture.fpLookups, rawSHA)
		}
		if len(fixture.fpVersions) != 1 || fixture.fpVersions[0] != "" {
			t.Errorf("fingerprint cache reuse was version-gated: %v", fixture.fpVersions)
		}
	}
	if activeProbe {
		wantLookup := pendingProbeLookup{digest: rawSHA, version: toolProbe.VersionBanner, policy: persistence.SourceAnalysisPolicyVersion}
		if len(fixture.probeLookups) != 1 || fixture.probeLookups[0] != wantLookup {
			t.Errorf("probe lookups = %+v, want only the current cache key %+v", fixture.probeLookups, wantLookup)
		}
	} else {
		wantFailed = append(wantFailed, probe)
		if len(fixture.probeLookups) != 0 {
			t.Errorf("probe looked up a cache entry with no active FFprobe: %+v", fixture.probeLookups)
		}
	}
	probeHit := activeProbe && probeCache == toolProbe.VersionBanner && !probeChanged
	if probeHit {
		wantReused = append(wantReused, probe)
	}
	if !slices.Equal(fixture.failures, wantFailed) || !slices.Equal(fixture.reused, wantReused) {
		t.Errorf("failed/reused steps = %v/%v, want %v/%v", fixture.failures, fixture.reused, wantFailed, wantReused)
	}
	if probeChanged && len(fixture.steps[probe.WorkID]) != 1 {
		t.Fatal("probe must remain pending when the active version changes before applying its cache result")
	}
	if !activeProbe || probeHit || probeChanged {
		if operation != nil || len(fixture.created) != 0 {
			t.Fatalf("operation=%+v admitted=%d, want no enqueue after cache/prerequisite checks", operation, len(fixture.created))
		}
		return
	}
	if operation == nil || len(fixture.created) != 1 {
		t.Fatalf("operation=%+v admitted=%d, want exactly one probe admission", operation, len(fixture.created))
	}
	var snapshot persistence.SourceAnalysisOperationSnapshot
	if err := json.Unmarshal(operation.InputSnapshot, &snapshot); err != nil ||
		snapshot.Mode != persistence.SourceAnalysisModeSingleStep || len(snapshot.WorkIDs) != 1 || snapshot.WorkIDs[0] != probe.WorkID ||
		snapshot.TargetStep == nil || *snapshot.TargetStep != string(probe.Step) || len(snapshot.Tools) != 0 {
		t.Errorf("admitted snapshot=%+v decode error=%v, want the exact remaining probe step", snapshot, err)
	}
	if len(operation.SourceAnalysisTools) != 1 || operation.SourceAnalysisTools[0].InstallationID != toolProbe.InstallationID {
		t.Errorf("transient current tool selection=%+v, want active ffprobe %s", operation.SourceAnalysisTools, toolProbe.InstallationID)
	}
}

// changedBeforeFinalAdmissionRepositoryFixture applies a deterministic source
// change after the first batch reread, so the final admission reread observes a
// different work version than the snapshot taken at the start of the pass.
type changedBeforeFinalAdmissionRepositoryFixture struct {
	*pendingRecoveryCacheRepositoryFixture
	onChange   func()
	batchReads int
}

func (repository *changedBeforeFinalAdmissionRepositoryFixture) ReadPendingSourceAnalysisWorkBatch(ctx context.Context, rootID uuid.UUID, workIDs []uuid.UUID) ([]persistence.SourceAnalysisPendingWork, error) {
	works, err := repository.pendingRecoveryCacheRepositoryFixture.ReadPendingSourceAnalysisWorkBatch(ctx, rootID, workIDs)
	if err != nil {
		return nil, err
	}
	repository.batchReads++
	if repository.batchReads == 1 && repository.onChange != nil {
		repository.onChange()
	}
	return works, nil
}

func TestRetainedAdmissionSkipsWorkChangedAfterInitialSnapshot(t *testing.T) {
	rootPath, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rootID := uuid.New()
	filePath := filepath.Join(rootPath, "changed.flac")
	if err := os.WriteFile(filePath, []byte("audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filePath)
	if err != nil {
		t.Fatal(err)
	}
	workID, locationID := uuid.New(), uuid.New()
	work := pendingWork(rootID, rootPath, filepath.Base(filePath), info.Size(), info.ModTime().UTC().Truncate(time.Microsecond), true)
	work.Work.ID, work.Work.LocationID = workID, locationID
	work.Work.CurrentLocationID = &locationID
	work.Location.ID = locationID
	run, shaEnabled, cacheOnly := false, true, true
	stepName := string(persistence.SourceStepSHA256)
	raw, err := persistence.ProjectSourceAnalysisStepSnapshot(persistence.SourceAnalysisOperationSnapshot{
		SchemaVersion: persistence.SourceAnalysisOperationSnapshotVersion, Mode: persistence.SourceAnalysisModeSingleStep,
		WorkIDs: []uuid.UUID{workID}, TargetWorkID: &workID, TargetStep: &stepName,
		RerunTarget: &run, SHA256Enabled: &shaEnabled, CacheOnlyReuse: &cacheOnly,
	}, workID, persistence.SourceStepSHA256)
	if err != nil {
		t.Fatal(err)
	}
	work.Steps = []persistence.SourceAnalysisStep{{WorkID: workID, Step: stepName, State: "pending", InputSnapshot: raw}}
	base := &pendingRecoveryCacheRepositoryFixture{
		sourceAnalysisStartRepositoryFixture: sourceAnalysisStartRepositoryFixture{operations: map[uuid.UUID]*persistence.Operation{}},
		steps:                                map[uuid.UUID][]persistence.SourceAnalysisStep{},
		details:                              map[uuid.UUID]*persistence.SourceLocationDetailSnapshot{},
	}
	base.works = append(base.works, work)
	base.steps[workID] = append([]persistence.SourceAnalysisStep(nil), work.Steps...)
	base.details[workID] = &persistence.SourceLocationDetailSnapshot{Root: &base.works[0].Root, Location: &base.works[0].Location, Work: &base.works[0].Work}
	base.normalizedWork = &base.works[0].Work
	base.normalizedLocation = &base.works[0].Location
	fixture := &changedBeforeFinalAdmissionRepositoryFixture{pendingRecoveryCacheRepositoryFixture: base}
	fixture.onChange = func() {
		if err := os.WriteFile(filePath, []byte("audio with a different size"), 0o600); err != nil {
			t.Fatal(err)
		}
		changed := info.ModTime().Add(2 * time.Second)
		if err := os.Chtimes(filePath, changed, changed); err != nil {
			t.Fatal(err)
		}
		updated, err := os.Stat(filePath)
		if err != nil {
			t.Fatal(err)
		}
		mtime := updated.ModTime().UTC().Truncate(time.Microsecond)
		base.works[0].Work.SizeBytes, base.works[0].Work.Mtime = updated.Size(), mtime
		base.works[0].Location.SizeBytes, base.works[0].Location.Mtime = updated.Size(), mtime
	}
	service := NewSourceAnalysisOperations(fixture, sourceAnalysisStartSetupFixture(true), sourceAnalysisStartRuntimeFixture(settings.RuntimeSettings{}),
		settings.PlatformState{Platform: settings.Platform{GOOS: "linux", GOARCH: "amd64"}}, sourceAnalysisStartRiverFixture{})

	operation, err := service.AdmitPending(context.Background(), rootID)
	if err != nil {
		t.Fatal(err)
	}
	if operation != nil || len(base.created) != 0 {
		t.Fatalf("operation=%+v admitted=%d, want the changed work kept out of the queue", operation, len(base.created))
	}
	if len(base.failures) != 0 {
		t.Fatalf("failed steps=%+v, want stale work left pending for inventory/dispatch", base.failures)
	}
	if rows := base.steps[workID]; len(rows) != 1 || rows[0].Step != stepName || rows[0].State != "pending" {
		t.Fatalf("remaining steps=%+v, want the original step still pending", rows)
	}
}

// busyRetainedSiblingFixture reports a work-scoped busy refusal for one retained
// work, mirroring an already-held admission for another step of that same work.
type busyRetainedSiblingFixture struct {
	*pendingRecoveryCacheRepositoryFixture
	busyWorkID uuid.UUID
}

func (repository *busyRetainedSiblingFixture) CreateNormalizedSourceAnalysisOperationAndEnqueue(ctx context.Context, operation *persistence.Operation, inserter persistence.RiverInserter, args river.JobArgs, opts *river.InsertOpts) error {
	if operation.TargetWorkID != nil && *operation.TargetWorkID == repository.busyWorkID {
		return persistence.ErrSourceRootActiveAnalysis
	}
	return repository.pendingRecoveryCacheRepositoryFixture.CreateNormalizedSourceAnalysisOperationAndEnqueue(ctx, operation, inserter, args, opts)
}

func TestRetainedRecoverySkipsBusyWorkAndAdmitsIndependentSibling(t *testing.T) {
	rootPath, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rootID, ownerID := uuid.New(), uuid.New()
	toolProbe := persistence.SourceAnalysisToolSelection{PackageKind: "ffmpeg", InstallationID: uuid.New(), RelativePath: "ffmpeg/8", Executable: "ffprobe", Version: "ffmpeg 8 + ffprobe 8", VersionBanner: "ffprobe version 8"}
	base := &pendingRecoveryCacheRepositoryFixture{
		sourceAnalysisStartRepositoryFixture: sourceAnalysisStartRepositoryFixture{operations: map[uuid.UUID]*persistence.Operation{}},
		steps:                                map[uuid.UUID][]persistence.SourceAnalysisStep{}, details: map[uuid.UUID]*persistence.SourceLocationDetailSnapshot{},
	}
	base.installation = &persistence.ToolInstallation{ID: toolProbe.InstallationID, PackageKind: "ffmpeg", State: "ready", RelativePath: toolProbe.RelativePath,
		PlatformGOOS: "linux", PlatformGOARCH: "amd64", Version: "ffmpeg 8 + ffprobe 8", VerifiedAt: new(time.Now()), ExecutableVerificationOutput: []byte(`{"ffmpeg":"ffmpeg version 8","ffprobe":"ffprobe version 8"}`)}
	fixture := &busyRetainedSiblingFixture{pendingRecoveryCacheRepositoryFixture: base}
	var busyWorkID uuid.UUID
	for index := 0; index < 2; index++ {
		filePath := filepath.Join(rootPath, string(rune('a'+index))+".flac")
		if err := os.WriteFile(filePath, []byte("audio"), 0o600); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(filePath)
		if err != nil {
			t.Fatal(err)
		}
		workID, locationID := uuid.New(), uuid.New()
		work := pendingWork(rootID, rootPath, filepath.Base(filePath), info.Size(), info.ModTime().UTC().Truncate(time.Microsecond), true)
		work.Work.ID, work.Work.LocationID = workID, locationID
		work.Work.CurrentLocationID = &locationID
		work.Location.ID = locationID
		run, shaEnabled, cacheOnly := false, true, false
		stepName := string(persistence.SourceStepProbe)
		raw, err := persistence.ProjectSourceAnalysisStepSnapshot(persistence.SourceAnalysisOperationSnapshot{
			SchemaVersion: persistence.SourceAnalysisOperationSnapshotVersion, Mode: persistence.SourceAnalysisModeSingleStep,
			WorkIDs: []uuid.UUID{workID}, TargetWorkID: &workID, TargetStep: &stepName,
			RerunTarget: &run, SHA256Enabled: &shaEnabled, CacheOnlyReuse: &cacheOnly,
			ToolsReadRequired: true, Tools: []persistence.SourceAnalysisToolSelection{toolProbe},
		}, workID, persistence.SourceStepProbe)
		if err != nil {
			t.Fatal(err)
		}
		work.Steps = []persistence.SourceAnalysisStep{{WorkID: workID, Step: stepName, State: "pending", LastOperationID: &ownerID, InputSnapshot: raw}}
		fixture.works = append(fixture.works, work)
		fixture.steps[workID] = work.Steps
		fixture.details[workID] = &persistence.SourceLocationDetailSnapshot{Root: &work.Root, Location: &work.Location, Work: &work.Work}
		if index == 0 {
			busyWorkID = workID
		}
	}
	fixture.busyWorkID = busyWorkID
	fixture.normalizedWork = &fixture.works[0].Work
	fixture.normalizedLocation = &fixture.works[0].Location
	service := NewSourceAnalysisOperations(fixture, sourceAnalysisStartSetupFixture(true), sourceAnalysisStartRuntimeFixture(settings.RuntimeSettings{
		ActiveFFmpegInstallation: toolProbe.InstallationID.String(),
	}), settings.PlatformState{Platform: settings.Platform{GOOS: "linux", GOARCH: "amd64"}}, sourceAnalysisStartRiverFixture{})

	operation, err := service.AdmitPending(context.Background(), rootID)
	if err != nil {
		t.Fatal(err)
	}
	if operation == nil || len(fixture.created) != 1 {
		t.Fatalf("operation=%+v admitted=%d, want the busy work skipped and its independent sibling admitted", operation, len(fixture.created))
	}
	var intent persistence.SourceAnalysisOperationSnapshot
	if err := json.Unmarshal(operation.InputSnapshot, &intent); err != nil || len(intent.WorkIDs) != 1 || intent.WorkIDs[0] == busyWorkID || intent.TargetStep == nil || *intent.TargetStep != string(persistence.SourceStepProbe) {
		t.Fatalf("admitted operation=%+v decode error=%v, want the non-busy sibling probe", intent, err)
	}
}
