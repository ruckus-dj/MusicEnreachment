package jobs

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

type workerToolsDirectory struct {
	path string
	ok   bool
	err  error
}

func (directory workerToolsDirectory) GetToolsDirectory(context.Context) (string, bool, error) {
	return directory.path, directory.ok, directory.err
}

func TestSourceAnalysisWorkerPreparerConfigPinsOnlyRequestedTool(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	work := &persistence.SourceAnalysisWork{SizeBytes: 17}
	probeID, fpcalcID := uuid.New(), uuid.New()
	snapshot := persistence.SourceAnalysisOperationSnapshot{Tools: []persistence.SourceAnalysisToolSelection{
		{InstallationID: probeID, Executable: "ffprobe", RelativePath: "ffmpeg/8.0", Version: "8.0", VersionBanner: "ffprobe version 8.0"},
		{InstallationID: fpcalcID, Executable: "fpcalc", RelativePath: "chromaprint/1.2.3", Version: "1.2.3", VersionBanner: "fpcalc version 1.2.3"},
	}}
	worker := &SourceAnalysisWorker{toolsDirectory: workerToolsDirectory{path: root, ok: true},
		platform: settings.PlatformState{Platform: settings.Platform{GOOS: "linux", GOARCH: "amd64"}}}

	sha, err := worker.preparerConfig(ctx, snapshot, work, uuid.New(), 1, 10, persistence.SourceStepSHA256)
	if err != nil {
		t.Fatalf("SHA config: %v", err)
	}
	if sha.ProbeExecutable != "" || sha.FPCalcExecutable != "" || sha.Hold != nil {
		t.Fatalf("SHA config unexpectedly requires tools: %+v", sha)
	}

	probe, err := worker.preparerConfig(ctx, snapshot, work, uuid.New(), 1, 10, persistence.SourceStepProbe)
	if err != nil {
		t.Fatalf("probe config: %v", err)
	}
	if want := filepath.Join(root, "ffmpeg", "8.0", "ffprobe"); probe.ProbeExecutable != want {
		t.Fatalf("probe executable = %q, want %q", probe.ProbeExecutable, want)
	}
	if probe.FPCalcExecutable != "" || probe.FFProbeVersion != "ffprobe version 8.0" {
		t.Fatalf("probe config selected unrelated tool or wrong version: %+v", probe)
	}

	fingerprint, err := worker.preparerConfig(ctx, snapshot, work, uuid.New(), 1, 10, persistence.SourceStepFingerprint)
	if err != nil {
		t.Fatalf("fingerprint config: %v", err)
	}
	if want := filepath.Join(root, "chromaprint", "1.2.3", "fpcalc"); fingerprint.FPCalcExecutable != want {
		t.Fatalf("fpcalc executable = %q, want %q", fingerprint.FPCalcExecutable, want)
	}
	if fingerprint.ProbeExecutable != "" || fingerprint.FPCalcVersion.Version != "1.2.3" {
		t.Fatalf("fingerprint config selected unrelated tool or wrong version: %+v", fingerprint)
	}
}

func TestSourceAnalysisWorkerPreparerConfigRejectsInvalidPinnedTool(t *testing.T) {
	ctx := context.Background()
	worker := &SourceAnalysisWorker{toolsDirectory: workerToolsDirectory{path: t.TempDir(), ok: true},
		platform: settings.PlatformState{Platform: settings.Platform{GOOS: "linux", GOARCH: "amd64"}}}
	work := &persistence.SourceAnalysisWork{}
	operationID := uuid.New()
	cases := []struct {
		name    string
		tool    persistence.SourceAnalysisToolSelection
		wantErr bool
	}{
		{name: "path escapes managed root", tool: persistence.SourceAnalysisToolSelection{Executable: "ffprobe", RelativePath: "../../outside", Version: "8.0"}, wantErr: true},
		{name: "missing canonical fpcalc version", tool: persistence.SourceAnalysisToolSelection{Executable: "fpcalc", RelativePath: "fpcalc/1.2.3", VersionBanner: "not a version"}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			step := persistence.SourceStepProbe
			if tc.tool.Executable == "fpcalc" {
				step = persistence.SourceStepFingerprint
			}
			_, err := worker.preparerConfig(ctx, persistence.SourceAnalysisOperationSnapshot{Tools: []persistence.SourceAnalysisToolSelection{tc.tool}}, work, operationID, 1, 2, step)
			if (err != nil) != tc.wantErr {
				t.Fatalf("preparerConfig error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
	worker.toolsDirectory = workerToolsDirectory{}
	if _, err := worker.preparerConfig(ctx, persistence.SourceAnalysisOperationSnapshot{}, work, operationID, 1, 2, persistence.SourceStepProbe); err == nil {
		t.Fatal("missing managed tools directory accepted")
	}
}

type workerGroupRepository struct {
	analysisWorkerRepository
	mode          string
	claims        int
	shaApplies    int
	shaErr        error
	probeApplies  int
	fpApplies     int
	failures      []persistence.SourceStepFailure
	invalidations []struct {
		claim   persistence.SourceStepClaim
		attempt int
	}
	applyMu       sync.Mutex
	probeApplied  chan struct{}
	failureSignal chan persistence.SourceStepName
}

func (repository *workerGroupRepository) ClaimSourceAnalysisStep(context.Context, persistence.SourceStepClaim) (int, error) {
	repository.claims++
	return repository.claims, nil
}

func (repository *workerGroupRepository) GetSourceAnalysisWorkExecution(_ context.Context, fence persistence.SourceAnalysisArtifactFence) (*persistence.SourceAnalysisWorkExecution, error) {
	return &persistence.SourceAnalysisWorkExecution{WorkID: fence.WorkID, ProcessingMode: repository.mode}, nil
}

func (repository *workerGroupRepository) ApplySourceSHA256(_ context.Context, apply persistence.SourceSHA256Apply) (*persistence.SourceMediaVariant, error) {
	repository.shaApplies++
	if repository.shaErr != nil {
		return nil, repository.shaErr
	}
	return &persistence.SourceMediaVariant{ID: domain.MediaVariantID(apply.SHA256)}, nil
}

func (repository *workerGroupRepository) ApplySourceProbe(context.Context, persistence.SourceProbeApply) (*persistence.MediaProbeResult, error) {
	repository.applyMu.Lock()
	repository.probeApplies++
	repository.applyMu.Unlock()
	if repository.probeApplied != nil {
		close(repository.probeApplied)
	}
	return &persistence.MediaProbeResult{}, nil
}

func (repository *workerGroupRepository) ApplySourceFingerprint(context.Context, persistence.SourceFingerprintApply) (*persistence.SourceFingerprintResult, error) {
	repository.fpApplies++
	return &persistence.SourceFingerprintResult{}, nil
}

func (repository *workerGroupRepository) ApplySourceMetadata(context.Context, persistence.SourceMetadataApply) (*persistence.SourceMetadataResult, error) {
	return &persistence.SourceMetadataResult{}, nil
}

func (repository *workerGroupRepository) FailSourceAnalysisStep(_ context.Context, failure persistence.SourceStepFailure) error {
	repository.failures = append(repository.failures, failure)
	if repository.failureSignal != nil {
		repository.failureSignal <- persistence.SourceStepName(failure.Step)
	}
	return nil
}

func (repository *workerGroupRepository) InvalidateSourceAnalysisWork(_ context.Context, claim persistence.SourceStepClaim, attempt int) error {
	repository.invalidations = append(repository.invalidations, struct {
		claim   persistence.SourceStepClaim
		attempt int
	}{claim: claim, attempt: attempt})
	return nil
}

func (repository *workerGroupRepository) CheckNormalizedSourceAnalysisToolHold(context.Context, uuid.UUID, uuid.UUID, int, int64, string) error {
	return nil
}

type workerInputRepository struct {
	workerGroupRepository
	work     *persistence.SourceAnalysisWork
	location *persistence.SourceLocation
	root     *persistence.SourceRoot
}

func (repository *workerInputRepository) GetNormalizedSourceAnalysisWork(context.Context, uuid.UUID) (*persistence.SourceAnalysisWork, *persistence.SourceLocation, error) {
	return repository.work, repository.location, nil
}

func (repository *workerInputRepository) GetSourceRoot(context.Context, uuid.UUID) (*persistence.SourceRoot, error) {
	return repository.root, nil
}

func (repository *workerInputRepository) GetSourceAnalysisInputSnapshot(context.Context, uuid.UUID) (*persistence.SourceAnalysisWork, *persistence.SourceLocation, *persistence.SourceRoot, error) {
	return repository.work, repository.location, repository.root, nil
}

type stagedArtifactRepository struct {
	workID             uuid.UUID
	rootID             uuid.UUID
	size               int64
	mtime              time.Time
	sourceRelativePath string
	acquired           *persistence.SourceAnalysisArtifact
	ready              *persistence.SourceAnalysisArtifact
	readyCalls         int
	forgetCalls        int
}

func (repository *stagedArtifactRepository) Acquire(_ context.Context, id uuid.UUID, fence persistence.SourceAnalysisArtifactFence, _ string) (*persistence.SourceAnalysisArtifact, error) {
	artifact := &persistence.SourceAnalysisArtifact{
		ID: id, WorkID: repository.workID,
		RelativeOutputPath: sourcefs.StagedArtifactPath(repository.rootID, repository.workID, id, repository.sourceRelativePath),
		SourceSizeBytes:    repository.size, SourceMtime: repository.mtime,
		OwnerOperationID: fence.OperationID, OwnerOperationAttempt: fence.OperationAttempt, OwnerJobID: fence.JobID,
		State: persistence.SourceAnalysisArtifactAcquiring,
	}
	repository.acquired = artifact
	return artifact, nil
}

func (repository *stagedArtifactRepository) MarkReady(_ context.Context, id uuid.UUID, _ persistence.SourceAnalysisArtifactFence, staged fileversion.Stamp) (*persistence.SourceAnalysisArtifact, error) {
	if repository.acquired == nil || repository.acquired.ID != id {
		return nil, errors.New("mark ready for an unknown artifact")
	}
	repository.readyCalls++
	ready := *repository.acquired
	ready.State = persistence.SourceAnalysisArtifactReady
	ready.StagedSizeBytes, ready.StagedMtime = &staged.SizeBytes, &staged.MTime
	repository.ready = &ready
	return &ready, nil
}

func (repository *stagedArtifactRepository) ForgetUncreated(context.Context, uuid.UUID, persistence.SourceAnalysisArtifactFence) error {
	repository.forgetCalls++
	return nil
}

type workerStagedSettings struct{ path string }

func (settings workerStagedSettings) GetWorkDirectory(context.Context) (string, bool, error) {
	return settings.path, true, nil
}

type retiringWorkerRepository struct {
	*workerInputRepository
	artifacts *stagedArtifactRepository
	directory string
	retireErr error
	calls     int
	fence     persistence.SourceAnalysisArtifactFence
	removed   []string
}

func (repository *retiringWorkerRepository) RetireSourceAnalysisWorkArtifact(_ context.Context, workID uuid.UUID, delivery persistence.SourceAnalysisOperationDelivery, operationID uuid.UUID, remove func(string, persistence.SourceAnalysisArtifact) error) error {
	repository.calls++
	repository.fence = persistence.SourceAnalysisArtifactFence{WorkID: workID, OperationID: operationID, OperationAttempt: delivery.Attempt, JobID: delivery.JobID}
	if repository.retireErr != nil {
		return repository.retireErr
	}
	artifact := *repository.artifacts.ready
	if err := remove(repository.directory, artifact); err != nil {
		return err
	}
	repository.removed = append(repository.removed, artifact.RelativeOutputPath)
	return nil
}

type recordingWorkerInputPreparer struct {
	preparer *service.SourceAnalysisInputPreparer
	modes    []string
	lastErr  error
}

func (preparer *recordingWorkerInputPreparer) PrepareMode(ctx context.Context, fence persistence.SourceAnalysisArtifactFence, mode string) (*service.SourceAnalysisPreparedInput, error) {
	preparer.modes = append(preparer.modes, mode)
	input, err := preparer.preparer.PrepareMode(ctx, fence, mode)
	preparer.lastErr = err
	return input, err
}

func newWorkerGroup(t *testing.T, repo *workerInputRepository, runner service.SourceAnalysisPreparing) (*SourceAnalysisWorker, persistence.SourceAnalysisOperationSnapshot, *persistence.Operation, []persistence.SourceAnalysisExecution, *recordingWorkerInputPreparer) {
	t.Helper()
	rootPath, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(rootPath, "source.bin")
	contents := []byte("worker input bytes")
	if err := os.WriteFile(path, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	rootID, workID, locationID := uuid.New(), uuid.New(), uuid.New()
	repo.mode = "in_place"
	repo.work = &persistence.SourceAnalysisWork{ID: workID, LocationID: locationID, CurrentLocationID: &locationID, SourceRootID: rootID,
		ConfiguredPath: rootPath, InventoryPath: rootPath, RelativePath: filepath.Base(path), SizeBytes: info.Size(), Mtime: info.ModTime()}
	repo.location = &persistence.SourceLocation{SourceFile: domain.SourceFile{ID: locationID, SourceRootID: rootID, RelativePath: filepath.Base(path), SizeBytes: info.Size(), Mtime: info.ModTime()}}
	repo.root = &persistence.SourceRoot{ID: rootID, ConfiguredPath: rootPath, InventoryPath: &rootPath}
	input := &recordingWorkerInputPreparer{preparer: service.NewSourceAnalysisInputPreparer(repo, nil, nil, nil, nil)}
	worker := &SourceAnalysisWorker{repository: repo, inputPreparer: input, preparer: runner,
		toolsDirectory: workerToolsDirectory{}, platform: settings.PlatformState{Platform: settings.Platform{GOOS: "darwin", GOARCH: "arm64"}}}
	operation := &persistence.Operation{ID: uuid.New(), Attempt: 1, RerunTarget: false}
	steps := []persistence.SourceAnalysisExecution{}
	for _, step := range []persistence.SourceStepName{persistence.SourceStepSHA256, persistence.SourceStepProbe, persistence.SourceStepFingerprint} {
		steps = append(steps, persistence.SourceAnalysisExecution{Work: *repo.work, Step: persistence.SourceAnalysisStep{Step: string(step)}})
	}
	cacheOnly := true
	return worker, persistence.SourceAnalysisOperationSnapshot{Mode: persistence.SourceAnalysisModeBatch, CacheOnlyReuse: &cacheOnly}, operation, steps, input
}

func TestSourceAnalysisWorkerWithInputPreparerSharesOneInputAndAppliesFastProbe(t *testing.T) {
	probeApplied := make(chan struct{})
	repo := &workerInputRepository{workerGroupRepository: workerGroupRepository{probeApplied: probeApplied}}
	releaseFingerprint := make(chan struct{})
	runner := workerGroupPreparingFunc(func(_ context.Context, request service.SourceAnalysisPrepareRequest) service.SourceAnalysisPreparation {
		if request.Targets&service.SourceAnalysisTargetSHA256 != 0 {
			return preparedSHA()
		}
		if request.Targets&service.SourceAnalysisTargetProbe != 0 {
			return preparedProbe()
		}
		<-releaseFingerprint
		return preparedFingerprint()
	})
	worker, snapshot, operation, executions, input := newWorkerGroup(t, repo, runner)
	done := make(chan error, 1)
	doneReceived := false
	releaseFingerprintOnce := sync.Once{}
	release := func() { releaseFingerprintOnce.Do(func() { close(releaseFingerprint) }) }
	t.Cleanup(func() {
		release()
		if !doneReceived {
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("worker returned error after releasing fingerprint runner: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Error("worker did not exit after releasing fingerprint runner")
			}
		}
	})
	go func() {
		done <- worker.runWorkGroup(context.Background(), operation, snapshot, 9, executions)
	}()
	select {
	case <-probeApplied:
	case err := <-done:
		doneReceived = true
		release()
		t.Fatalf("worker returned before probe apply: %v (input preparation: %v)", err, input.lastErr)
	case <-time.After(2 * time.Second):
		release()
		select {
		case err := <-done:
			doneReceived = true
			if err != nil {
				t.Fatalf("run work group after releasing fingerprint runner: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("worker did not exit after releasing fingerprint runner")
		}
		t.Fatal("probe was not applied while fingerprint was blocked")
	}
	if repo.shaApplies != 1 || repo.probeApplies != 1 || repo.fpApplies != 0 {
		t.Fatalf("applies before fingerprint release: sha=%d probe=%d fingerprint=%d", repo.shaApplies, repo.probeApplies, repo.fpApplies)
	}
	release()
	select {
	case err := <-done:
		doneReceived = true
		if err != nil {
			t.Fatalf("run work group: %v (input preparation: %v)", err, input.lastErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not finish after releasing fingerprint runner")
	}
	if len(input.modes) != 1 || input.modes[0] != "in_place" {
		t.Fatalf("input preparation modes = %v", input.modes)
	}
	if repo.fpApplies != 1 {
		t.Fatalf("fingerprint apply count = %d, want 1", repo.fpApplies)
	}
}

func TestSourceAnalysisWorkerWithInputPreparerReusesExistingSHAWhenNotSelected(t *testing.T) {
	repo := &workerInputRepository{}
	var requests []service.SourceAnalysisPrepareRequest
	var requestMu sync.Mutex
	runner := workerGroupPreparingFunc(func(_ context.Context, request service.SourceAnalysisPrepareRequest) service.SourceAnalysisPreparation {
		requestMu.Lock()
		requests = append(requests, request)
		requestMu.Unlock()
		return preparedProbe()
	})
	worker, snapshot, operation, executions, input := newWorkerGroup(t, repo, runner)
	executions = executions[1:2]
	digest := preparedSHA().SHA256.Digest
	executions[0].ExistingSHA256 = &digest
	if err := worker.runWorkGroup(context.Background(), operation, snapshot, 9, executions); err != nil {
		t.Fatalf("run work group: %v (input preparation: %v)", err, input.lastErr)
	}
	if repo.shaApplies != 0 || len(requests) != 1 || requests[0].Targets != service.SourceAnalysisTargetProbe || requests[0].ExistingSHA256 == nil || *requests[0].ExistingSHA256 != digest {
		t.Fatalf("SHA unexpectedly requested/applied: sha=%d requests=%+v", repo.shaApplies, requests)
	}
	if len(input.modes) != 1 || input.modes[0] != "in_place" {
		t.Fatalf("input preparation modes = %v", input.modes)
	}
}

func TestSourceAnalysisWorkerRetiresUsedStagedArtifact(t *testing.T) {
	repo := &workerInputRepository{}
	var readerPaths []string
	worker, snapshot, operation, executions, _ := newWorkerGroup(t, repo, workerGroupPreparingFunc(func(_ context.Context, request service.SourceAnalysisPrepareRequest) service.SourceAnalysisPreparation {
		if request.Targets&service.SourceAnalysisTargetSHA256 != 0 {
			return preparedSHA()
		}
		if request.Targets&service.SourceAnalysisTargetProbe != 0 {
			return preparedProbe()
		}
		readerPaths = append(readerPaths, request.ServerPath)
		return preparedFingerprint()
	}))
	repo.mode = "staged"
	workDirectory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	artifacts := &stagedArtifactRepository{workID: repo.work.ID, rootID: repo.work.SourceRootID, size: repo.work.SizeBytes, mtime: repo.work.Mtime, sourceRelativePath: repo.work.RelativePath}
	worker.inputPreparer = service.NewSourceAnalysisInputPreparer(repo, artifacts, workerStagedSettings{path: workDirectory}, nil, nil)
	retiring := &retiringWorkerRepository{workerInputRepository: repo, artifacts: artifacts, directory: workDirectory}
	worker.repository = retiring

	if err := worker.runWorkGroup(context.Background(), operation, snapshot, 9, executions); err != nil {
		t.Fatalf("run staged work group: %v", err)
	}
	suffix := filepath.Ext(repo.work.RelativePath)
	if len(readerPaths) != 1 || !strings.HasSuffix(readerPaths[0], suffix) {
		t.Fatalf("staged fingerprint server paths = %v, want one ending in %q", readerPaths, suffix)
	}
	if want := filepath.Join(workDirectory, filepath.FromSlash(artifacts.acquired.RelativeOutputPath)); readerPaths[0] != want {
		t.Fatalf("staged reader server path = %q, want canonical %q", readerPaths[0], want)
	}
	wantFence := persistence.SourceAnalysisArtifactFence{WorkID: repo.work.ID, OperationID: operation.ID, OperationAttempt: operation.Attempt, JobID: 9}
	if retiring.calls != 1 || retiring.fence != wantFence {
		t.Fatalf("staged retirement = %d calls with fence %+v, want one call with fence %+v", retiring.calls, retiring.fence, wantFence)
	}
	if artifacts.readyCalls != 1 || artifacts.forgetCalls != 0 {
		t.Fatalf("staged transitions: ready=%d forget=%d, want ready=1 forget=0", artifacts.readyCalls, artifacts.forgetCalls)
	}
	canonical := artifacts.acquired.RelativeOutputPath
	if len(retiring.removed) != 1 || retiring.removed[0] != canonical {
		t.Fatalf("removed artifacts = %v, want %q", retiring.removed, canonical)
	}
	if _, err := os.Stat(filepath.Join(workDirectory, filepath.FromSlash(canonical))); !os.IsNotExist(err) {
		t.Fatalf("staged artifact remained after successful analysis: %v", err)
	}

	// In-place work owns no staged copy and must never attempt retirement.
	repo.mode = "in_place"
	if err := worker.runWorkGroup(context.Background(), operation, snapshot, 9, executions); err != nil {
		t.Fatalf("run in-place work group: %v", err)
	}
	if retiring.calls != 1 {
		t.Fatalf("in-place retirement calls = %d, want 1", retiring.calls)
	}

	// A failed retirement is logged and must not change the analysis outcome.
	repo.mode = "staged"
	retiring.retireErr = errors.New("retirement unavailable")
	if err := worker.runWorkGroup(context.Background(), operation, snapshot, 9, executions); err != nil {
		t.Fatalf("run staged work group with failed retirement: %v", err)
	}
	if retiring.calls != 2 {
		t.Fatalf("retirement attempts = %d, want 2", retiring.calls)
	}
}

func TestSourceAnalysisWorkerInvalidatesChangedInputWithoutFailingStep(t *testing.T) {
	repo := &workerInputRepository{}
	var sourcePath string
	runner := workerGroupPreparingFunc(func(_ context.Context, request service.SourceAnalysisPrepareRequest) service.SourceAnalysisPreparation {
		if err := os.WriteFile(sourcePath, []byte("changed input bytes"), 0o600); err != nil {
			t.Errorf("change source: %v", err)
		}
		return preparedSHA()
	})
	worker, snapshot, operation, executions, _ := newWorkerGroup(t, repo, runner)
	sourcePath = filepath.Join(*repo.root.InventoryPath, repo.work.RelativePath)

	err := worker.runWorkGroup(context.Background(), operation, snapshot, 9, executions)
	if !errors.Is(err, service.ErrSourceAnalysisInputChanged) || describeDeliveryCause(err).Reason != "inputs_changed" {
		t.Fatalf("run work group error = %v, want input changed", err)
	}
	if len(repo.invalidations) != 1 {
		t.Fatalf("invalidation count = %d, want 1", len(repo.invalidations))
	}
	invalidation := repo.invalidations[0]
	if invalidation.claim.WorkID != repo.work.ID || invalidation.claim.OperationID != operation.ID || invalidation.claim.OperationAttempt != operation.Attempt || invalidation.claim.JobID != 9 || invalidation.claim.Step != persistence.SourceStepSHA256 || invalidation.attempt != 1 {
		t.Fatalf("invalidation fence = %+v attempt=%d", invalidation.claim, invalidation.attempt)
	}
	if len(repo.failures) != 0 || repo.shaApplies != 0 {
		t.Fatalf("invalidated input was ordinarily failed/applied: failures=%+v SHA applies=%d", repo.failures, repo.shaApplies)
	}
}

func TestSourceAnalysisWorkerStopsWithoutDigest(t *testing.T) {
	for _, scenario := range []string{"compute", "validate", "apply", "missing"} {
		t.Run(scenario, func(t *testing.T) {
			repo := &workerInputRepository{}
			var downstream atomic.Int32
			runner := workerGroupPreparingFunc(func(_ context.Context, request service.SourceAnalysisPrepareRequest) service.SourceAnalysisPreparation {
				if request.Targets != service.SourceAnalysisTargetSHA256 {
					downstream.Add(1)
					return service.SourceAnalysisPreparation{}
				}
				if scenario == "compute" {
					return failedWorkerSHA()
				}
				return preparedSHA()
			})
			worker, snapshot, operation, executions, recording := newWorkerGroup(t, repo, runner)
			executions = append(executions, persistence.SourceAnalysisExecution{Work: *repo.work, Step: persistence.SourceAnalysisStep{Step: string(persistence.SourceStepMetadata)}})
			previous := preparedSHA().SHA256.Digest
			executions[0].ExistingSHA256 = &previous
			switch scenario {
			case "validate":
				path := filepath.Join(*repo.root.InventoryPath, repo.work.RelativePath)
				worker.inputPreparer = &metadataGateInputPreparer{preparer: recording.preparer, sourcePath: path, movedPath: path + ".moved"}
			case "apply":
				repo.shaErr = errors.New("cannot store digest")
			case "missing":
				executions = executions[1:]
			}
			err := worker.runWorkGroup(t.Context(), operation, snapshot, 9, executions)
			var failure *sourceAnalysisStepFailure
			if !errors.As(err, &failure) || downstream.Load() != 0 || len(repo.failures) != len(executions) {
				t.Fatalf("error=%v downstream calls=%d failed steps=%d, want %d", err, downstream.Load(), len(repo.failures), len(executions))
			}
			for i, execution := range executions {
				if got := repo.failures[i]; string(got.Step) != execution.Step.Step || got.StepAttempt != i+1 {
					t.Fatalf("failure %d = %+v", i, got)
				}
			}
		})
	}
}

func TestSourceAnalysisWorkerRunsSHAWhenToolConfigurationIsUnavailable(t *testing.T) {
	repo := &workerInputRepository{}
	runner := workerGroupPreparingFunc(func(_ context.Context, request service.SourceAnalysisPrepareRequest) service.SourceAnalysisPreparation {
		if request.Targets != service.SourceAnalysisTargetSHA256 || request.ExistingSHA256 != nil {
			t.Fatalf("unexpected preparation request despite unavailable tools: %+v", request)
		}
		return preparedSHA()
	})
	worker, snapshot, operation, executions, _ := newWorkerGroup(t, repo, runner)
	cacheOnly := false
	snapshot.CacheOnlyReuse = &cacheOnly
	executions = executions[:2]
	err := worker.runWorkGroup(context.Background(), operation, snapshot, 9, executions)
	var stepFailure *sourceAnalysisStepFailure
	if !errors.As(err, &stepFailure) {
		t.Fatalf("group error = %v, want tool step failure", err)
	}
	if repo.shaApplies != 1 || len(repo.failures) != 1 || repo.failures[0].Step != persistence.SourceStepProbe {
		t.Fatalf("SHA/tool outcomes: SHA applies=%d failures=%+v", repo.shaApplies, repo.failures)
	}
}

func TestSourceAnalysisWorkerFailsClosedWithoutInputPreparerForRegisteredExecution(t *testing.T) {
	repo := &workerInputRepository{}
	worker, _, operation, executions, _ := newWorkerGroup(t, repo, workerGroupPreparingFunc(func(context.Context, service.SourceAnalysisPrepareRequest) service.SourceAnalysisPreparation {
		t.Fatal("analysis runner called without an input preparer")
		return service.SourceAnalysisPreparation{}
	}))
	worker.inputPreparer = nil
	err := worker.runWorkGroup(context.Background(), operation, persistence.SourceAnalysisOperationSnapshot{}, 9, executions[:1])
	if err == nil || err.Error() != "source analysis input preparer is unavailable" {
		t.Fatalf("missing input preparer error = %v", err)
	}
}

type staleSourceAnalysisInputPreparer struct{}

func (staleSourceAnalysisInputPreparer) PrepareMode(context.Context, persistence.SourceAnalysisArtifactFence, string) (*service.SourceAnalysisPreparedInput, error) {
	return nil, persistence.ErrSourceAnalysisStale
}

func TestSourceAnalysisWorkerPropagatesStalePreparedInputForRecovery(t *testing.T) {
	repo := &workerInputRepository{}
	worker, snapshot, operation, executions, _ := newWorkerGroup(t, repo, workerGroupPreparingFunc(func(context.Context, service.SourceAnalysisPrepareRequest) service.SourceAnalysisPreparation {
		t.Fatal("analysis runner called for stale prepared input")
		return service.SourceAnalysisPreparation{}
	}))
	worker.inputPreparer = staleSourceAnalysisInputPreparer{}
	err := worker.runWorkGroup(context.Background(), operation, snapshot, 9, executions[:1])
	if !errors.Is(err, persistence.ErrSourceAnalysisStale) {
		t.Fatalf("run work group error = %v, want ErrSourceAnalysisStale", err)
	}
	if len(repo.failures) != 0 {
		t.Fatalf("stale prepared input failed steps: %+v", repo.failures)
	}
}

func TestSourceAnalysisWorkerJoinsCanceledRunnerBeforeReturning(t *testing.T) {
	repo := &workerInputRepository{}
	started, release := make(chan struct{}), make(chan struct{})
	var startedOnce, releaseOnce sync.Once
	runner := workerGroupPreparingFunc(func(ctx context.Context, request service.SourceAnalysisPrepareRequest) service.SourceAnalysisPreparation {
		if request.Targets == service.SourceAnalysisTargetSHA256 {
			return preparedSHA()
		}
		startedOnce.Do(func() { close(started) })
		<-ctx.Done()
		<-release
		return service.SourceAnalysisPreparation{}
	})
	worker, snapshot, operation, executions, _ := newWorkerGroup(t, repo, runner)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	unlock := func() { releaseOnce.Do(func() { close(release) }) }
	done := make(chan error, 1)
	doneReceived := false
	t.Cleanup(func() {
		unlock()
		cancel()
		if !doneReceived {
			select {
			case err := <-done:
				if err != nil && !errors.Is(err, context.Canceled) {
					t.Errorf("canceled worker returned unexpected error: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Error("worker did not exit after releasing canceled runner")
			}
		}
	})
	go func() { done <- worker.runWorkGroup(ctx, operation, snapshot, 9, executions) }()
	select {
	case <-started:
	case err := <-done:
		doneReceived = true
		cancel()
		unlock()
		t.Fatalf("worker returned before runner started: %v", err)
	case <-time.After(2 * time.Second):
		cancel()
		unlock()
		select {
		case err := <-done:
			doneReceived = true
			t.Fatalf("runner did not start; worker returned: %v", err)
		case <-time.After(2 * time.Second):
			t.Fatal("runner did not start and worker did not exit")
		}
	}
	cancel()
	select {
	case err := <-done:
		doneReceived = true
		t.Fatalf("group returned before canceled runner exited: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	unlock()
	select {
	case err := <-done:
		doneReceived = true
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled group error = %v, want context canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not return after canceled runner was released")
	}
}

// metadataGateInputPreparer wraps the real in-place preparer and moves the
// source path away after preparation so the shared input's namespace check
// fails. It lets a test force exactly one validation failure while the sibling
// runners are held, then restore the file for their later validation.
type metadataGateInputPreparer struct {
	preparer   *service.SourceAnalysisInputPreparer
	sourcePath string
	movedPath  string
}

func (preparer *metadataGateInputPreparer) PrepareMode(ctx context.Context, fence persistence.SourceAnalysisArtifactFence, mode string) (*service.SourceAnalysisPreparedInput, error) {
	input, err := preparer.preparer.PrepareMode(ctx, fence, mode)
	if err != nil {
		return nil, err
	}
	if err := os.Rename(preparer.sourcePath, preparer.movedPath); err != nil {
		return nil, err
	}
	// A temporary non-regular entry is a read error. A missing path
	// after hashing would instead transfer work to another copy.
	if err := os.Mkdir(preparer.sourcePath, 0o700); err != nil {
		return nil, err
	}
	return input, nil
}

func TestSourceAnalysisWorkerMetadataPreValidationFailureSkipsReaderAndKeepsSiblings(t *testing.T) {
	releaseSiblings := make(chan struct{})
	releaseOnce := sync.Once{}
	release := func() { releaseOnce.Do(func() { close(releaseSiblings) }) }
	var metadataCalls atomic.Int32
	runner := workerGroupPreparingFunc(func(_ context.Context, request service.SourceAnalysisPrepareRequest) service.SourceAnalysisPreparation {
		if request.Targets&service.SourceAnalysisTargetMetadata != 0 {
			metadataCalls.Add(1)
			return service.SourceAnalysisPreparation{}
		}
		<-releaseSiblings
		if request.Targets&service.SourceAnalysisTargetProbe != 0 {
			return preparedProbe()
		}
		return preparedFingerprint()
	})
	repo := &workerInputRepository{workerGroupRepository: workerGroupRepository{failureSignal: make(chan persistence.SourceStepName, 4)}}
	worker, snapshot, operation, executions, recording := newWorkerGroup(t, repo, runner)
	sourcePath := filepath.Join(*repo.root.InventoryPath, repo.work.RelativePath)
	movedPath := sourcePath + ".moved"
	worker.inputPreparer = &metadataGateInputPreparer{preparer: recording.preparer, sourcePath: sourcePath, movedPath: movedPath}
	metadataExecution := persistence.SourceAnalysisExecution{Work: *repo.work, Step: persistence.SourceAnalysisStep{Step: string(persistence.SourceStepMetadata)}}
	executions = append(executions[1:], metadataExecution)
	digest := preparedSHA().SHA256.Digest
	executions[0].ExistingSHA256 = &digest

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		release()
		_ = os.Rename(movedPath, sourcePath)
	})
	done := make(chan error, 1)
	go func() { done <- worker.runWorkGroup(ctx, operation, snapshot, 9, executions) }()

	select {
	case step := <-repo.failureSignal:
		if step != persistence.SourceStepMetadata {
			release()
			t.Fatalf("pre-validation failed step %q, want metadata", step)
		}
	case <-time.After(2 * time.Second):
		release()
		t.Fatal("metadata pre-validation failure was not recorded")
	}
	if calls := metadataCalls.Load(); calls != 0 {
		release()
		t.Fatalf("metadata reader ran %d times despite failed pre-validation", calls)
	}
	if err := os.Remove(sourcePath); err != nil {
		release()
		t.Fatal(err)
	}
	if err := os.Rename(movedPath, sourcePath); err != nil {
		release()
		t.Fatal(err)
	}
	release()
	select {
	case err := <-done:
		var stepFailure *sourceAnalysisStepFailure
		if !errors.As(err, &stepFailure) {
			t.Fatalf("group error = %v, want metadata step failure", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not finish after releasing siblings")
	}
	if len(repo.failures) != 1 || repo.failures[0].Step != persistence.SourceStepMetadata {
		t.Fatalf("failures = %+v, want only metadata", repo.failures)
	}
	if repo.probeApplies != 1 || repo.fpApplies != 1 {
		t.Fatalf("sibling applies: probe=%d fingerprint=%d, want 1 each", repo.probeApplies, repo.fpApplies)
	}
}

type workerGroupPreparingFunc func(context.Context, service.SourceAnalysisPrepareRequest) service.SourceAnalysisPreparation

func (prepare workerGroupPreparingFunc) Prepare(ctx context.Context, request service.SourceAnalysisPrepareRequest) service.SourceAnalysisPreparation {
	return prepare(ctx, request)
}

func failedWorkerSHA() service.SourceAnalysisPreparation {
	return service.SourceAnalysisPreparation{SHA256: service.SourceAnalysisSHA256Outcome{
		SourceAnalysisStepOutcome: service.SourceAnalysisStepOutcome{State: service.SourceAnalysisFailed, SafeError: "Digest read failed."},
	}}
}

func preparedSHA() service.SourceAnalysisPreparation {
	return service.SourceAnalysisPreparation{SHA256: service.SourceAnalysisSHA256Outcome{SourceAnalysisStepOutcome: service.SourceAnalysisStepOutcome{State: service.SourceAnalysisSucceeded}, Digest: sha256.Sum256([]byte("worker input bytes"))}}
}

func preparedProbe() service.SourceAnalysisPreparation {
	policy, version, inspected := persistence.SourceAnalysisPolicyVersion, "8.0", time.Now().UTC()
	return service.SourceAnalysisPreparation{Probe: service.SourceAnalysisProbeOutcome{SourceAnalysisStepOutcome: service.SourceAnalysisStepOutcome{State: service.SourceAnalysisSucceeded}, Result: &persistence.MediaProbeResult{AnalysisPolicyVersion: &policy, FFProbeVersion: &version, InspectedAt: &inspected}}}
}

func preparedFingerprint() service.SourceAnalysisPreparation {
	return service.SourceAnalysisPreparation{Fingerprint: service.SourceAnalysisFingerprintOutcome{SourceAnalysisStepOutcome: service.SourceAnalysisStepOutcome{State: service.SourceAnalysisSucceeded}, Result: &persistence.SourceFingerprintResult{FPCalcVersion: "1.0", Fingerprint: "AQID"}}}
}

func (*workerGroupRepository) AcquireVariantAnalysis(context.Context, persistence.SourceStepClaim, int) (bool, error) {
	return true, nil
}

func (*workerGroupRepository) ReuseSourceMetadata(context.Context, persistence.SourceStepClaim, int) (bool, error) {
	return false, nil
}

func (*workerGroupRepository) LookupSourceProbe(context.Context, domain.MediaVariantID, string, int) (*persistence.MediaProbeResult, bool, error) {
	return nil, false, nil
}

func (*workerGroupRepository) LookupSourceFingerprint(context.Context, domain.MediaVariantID) (*persistence.SourceFingerprintResult, bool, error) {
	return nil, false, nil
}
