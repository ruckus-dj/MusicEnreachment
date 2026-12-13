package jobs

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/filedecision"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

type moveRepository interface {
	GetOperation(context.Context, uuid.UUID) (*persistence.Operation, error)
	ListInstallations(context.Context, string, string, string) ([]persistence.ToolInstallation, error)
	CommitToolsRootMove(context.Context, uuid.UUID, string, string) error
	RollbackToolsRootMove(context.Context, uuid.UUID, string, string) error
	FinishToolsRootMove(context.Context, uuid.UUID) error
}

type MoveWorker struct {
	repository moveRepository
	operations *service.Operations
	settings   moveSettings
	platform   tools.Platform
	lifecycle  *tools.Lifecycle
	pending    movePendingDispatcher
	inputs     toolsExecutionInputsReader
}

type movePendingDispatcher interface {
	DispatchPending(context.Context) error
}

type moveSettings interface {
	GetToolsDirectory(context.Context) (string, bool, error)
	GetOutputDirectory(context.Context) (string, bool, error)
}

func NewMoveWorker(repository moveRepository, operations *service.Operations, runtimeSettings moveSettings, platform tools.Platform, lifecycle *tools.Lifecycle) *MoveWorker {
	if lifecycle == nil {
		lifecycle = tools.NewLifecycle(nil)
	}
	return &MoveWorker{repository: repository, operations: operations, settings: runtimeSettings, platform: platform, lifecycle: lifecycle}
}

func (worker *MoveWorker) SetPendingDispatcher(dispatcher movePendingDispatcher) {
	worker.pending = dispatcher
}

func (worker *MoveWorker) SetExecutionInputsReader(reader toolsExecutionInputsReader) {
	worker.inputs = reader
}

func (worker *MoveWorker) Work(ctx context.Context, operation *persistence.Operation) error {
	if operation.State == "succeeded" {
		var completed service.MoveSnapshot
		if err := json.Unmarshal(operation.InputSnapshot, &completed); err != nil {
			return filedecision.WithKind(errors.New("invalid succeeded move snapshot"), filedecision.CompletedCleanupOutstanding)
		}
		if err := validateMoveSnapshot(completed, worker.platform.GOOS); err != nil {
			return filedecision.WithKind(err, filedecision.CompletedCleanupOutstanding)
		}
		return cleanupCompletedMove(completed, operation.ID)
	}
	if operation.State == "failed" {
		return nil
	}
	var snapshot service.MoveSnapshot
	if err := json.Unmarshal(operation.InputSnapshot, &snapshot); err != nil {
		return worker.failBeforeRecovery(ctx, operation, err)
	}
	if err := validateMoveSnapshot(snapshot, worker.platform.GOOS); err != nil {
		switch operationStageAfterRetries(operation.Stage) {
		case "switched", "rollback_pending", "rolled_back":
			return filedecision.WithKind(err, filedecision.RecoveryRequired)
		}
		return worker.failBeforeRecovery(ctx, operation, err)
	}
	started := time.Now()
	inputs, err := worker.readCurrentInputs(ctx)
	logMoveStage(ctx, operation, "read_state", started, err)
	if err != nil {
		return err
	}
	currentRoot, exists := inputs.ToolsRoot, inputs.ToolsRoot != ""
	if exists && currentRoot == snapshot.OldRoot && operation.State == "running" && operation.Stage == "rolled_back" {
		if err := cleanupOldSourceRestoreStaging(snapshot, operation.ID); err != nil {
			return err
		}
		if err := tools.CleanupOperationStaging(snapshot.NewRoot, operation.ID); err != nil {
			return err
		}
		return worker.fail(ctx, operation, fmt.Errorf("tools root move rolled back"))
	}
	if exists && currentRoot == snapshot.NewRoot &&
		(operation.State == "running" && operation.Stage == "rollback_pending" || operation.State == "queued" && operationStageAfterRetries(operation.Stage) == "rollback_pending") {
		staging, err := tools.EnsureOperationStaging(snapshot.NewRoot, operation.ID)
		if err != nil {
			return err
		}
		return worker.rollbackSwitched(ctx, operation, snapshot, staging, fmt.Errorf("tools root move rollback resumed"))
	}
	if exists && currentRoot == snapshot.NewRoot && operation.State == "queued" && operationStageAfterRetries(operation.Stage) == "switched" {
		staging, err := tools.EnsureOperationStaging(snapshot.NewRoot, operation.ID)
		if err != nil {
			return err
		}
		return worker.rollbackSwitched(ctx, operation, snapshot, staging, fmt.Errorf("tools root move was interrupted after switching roots"))
	}
	if exists && currentRoot == snapshot.NewRoot && operation.State == "running" && operationStageAfterRetries(operation.Stage) == "switched" {
		staging, err := tools.EnsureOperationStaging(snapshot.NewRoot, operation.ID)
		if err != nil {
			return err
		}
		publication, err := loadMovePublication(staging, operation.ID, snapshot)
		if err != nil {
			return err
		}
		if err := verifyPublishedMoveTargets(snapshot, publication); err != nil {
			return worker.rollbackSwitched(ctx, operation, snapshot, staging, err)
		}
		if err := worker.verifyTargets(ctx, snapshot); err != nil {
			return worker.rollbackSwitched(ctx, operation, snapshot, staging, err)
		}
		if snapshot.RemoveOldFiles {
			if err := worker.removeOldSources(snapshot, staging); err != nil {
				return worker.rollbackSwitched(ctx, operation, snapshot, staging, err)
			}
		}
		if err := worker.repository.FinishToolsRootMove(ctx, operation.ID); err != nil {
			return err
		}
		worker.operations.Notify(operation.ID)
		worker.dispatchPending(ctx, operation.ID)
		return cleanupCompletedMove(snapshot, operation.ID)
	}
	if !exists || currentRoot != snapshot.OldRoot {
		return worker.failBeforeRecovery(ctx, operation, fmt.Errorf("current tools root does not match move snapshot"))
	}
	if inputs.OutputRoot != "" && settings.PathsOverlap(inputs.OutputRoot, snapshot.NewRoot) {
		return worker.failBeforeRecovery(ctx, operation, fmt.Errorf("new tools root overlaps output root"))
	}
	installations := inputs.Installations
	expectedTargets := make(map[string]persistence.ToolInstallation)
	readyByID := make(map[uuid.UUID]persistence.ToolInstallation, len(installations))
	for _, installation := range installations {
		if installation.State != "ready" {
			continue
		}
		readyByID[installation.ID] = installation
		for _, name := range tools.ExpectedExecutables(tools.PackageKind(installation.PackageKind), worker.platform.GOOS) {
			path := filepath.Join(snapshot.NewRoot, installation.RelativePath, name)
			expectedTargets[path] = installation
		}
	}
	if len(expectedTargets) != len(snapshot.Files) {
		return worker.failBeforeRecovery(ctx, operation, fmt.Errorf("move snapshot does not match managed installations"))
	}
	targets := make(map[string]struct{}, len(snapshot.Files))
	for _, file := range snapshot.Files {
		installation, ok := expectedTargets[filepath.Clean(file.TargetPath)]
		if !ok || installation.ID != file.InstallationID || filepath.Clean(installation.RelativePath) != filepath.Clean(file.RelativePath) ||
			installation.PackageKind != string(file.PackageKind) || installation.ReleaseIdentity != file.ReleaseIdentity {
			return worker.failBeforeRecovery(ctx, operation, fmt.Errorf("move snapshot does not match managed installation identity"))
		}
		targets[filepath.Clean(file.TargetPath)] = struct{}{}
	}
	if len(targets) != len(expectedTargets) {
		return worker.failBeforeRecovery(ctx, operation, fmt.Errorf("move snapshot contains duplicate target paths"))
	}
	for _, conflict := range snapshot.ConfirmedConflicts {
		if _, ok := targets[filepath.Clean(conflict)]; !ok {
			return worker.failBeforeRecovery(ctx, operation, fmt.Errorf("move snapshot contains an unowned conflict path"))
		}
	}
	// Forward execution requires the canonical version frozen for every file.
	// If the move was interrupted during target publication, a version error
	// must not discard evidence needed to roll back those filesystem changes.
	var versionErr error
	for _, file := range snapshot.Files {
		installation := expectedTargets[filepath.Clean(file.TargetPath)]
		if file.Version == "" || file.Version != installation.Version {
			versionErr = fmt.Errorf("move snapshot does not match managed installation version")
			break
		}
	}
	rollbackInterrupted := moveNeedsPreSwitchRollbackOnRetry(operation.Stage) &&
		(operation.State == "queued" || operation.State == "running" && versionErr != nil)
	retainedStaging := filepath.Join(snapshot.NewRoot, ".staging", operation.ID.String())
	if err := tools.HasSymlinkAncestors(snapshot.NewRoot, retainedStaging); err != nil {
		if rollbackInterrupted {
			return err
		}
		return worker.fail(ctx, operation, err)
	}
	publication, err := loadMovePublication(retainedStaging, operation.ID, snapshot)
	if err != nil {
		return err
	}
	if rollbackInterrupted && publication != nil {
		staging, err := tools.EnsureOperationStaging(snapshot.NewRoot, operation.ID)
		if err != nil {
			return err
		}
		cause := versionErr
		if cause == nil {
			cause = fmt.Errorf("tools root move was interrupted before switching roots")
		}
		return worker.rollbackTargets(ctx, operation, snapshot, staging, cause)
	}
	if versionErr != nil {
		if rollbackInterrupted {
			return filedecision.WithKind(
				fmt.Errorf("cannot roll back interrupted tools root move without its journal: %w", versionErr),
				filedecision.RecoveryRequired,
			)
		}
		return worker.fail(ctx, operation, versionErr)
	}
	staging, err := tools.EnsureOperationStaging(snapshot.NewRoot, operation.ID)
	if err != nil {
		return worker.fail(ctx, operation, err)
	}
	if err := worker.operations.RunningForDelivery(ctx, operation, "copy"); err != nil {
		return err
	}
	payloadRoot := filepath.Join(staging, "payload")
	if err := os.MkdirAll(payloadRoot, 0o700); err != nil {
		return worker.fail(ctx, operation, err)
	}
	var bytesCopied int64
	var bytesTotal int64
	for _, file := range snapshot.Files {
		bytesTotal += file.Size
	}
	started = time.Now()
	for _, file := range snapshot.Files {
		payloadPath := filepath.Join(payloadRoot, file.RelativePath, file.Executable)
		if err := copyMovePayload(snapshot.OldRoot, staging, file, payloadPath, func(copied int64) {
			_ = worker.operations.ProgressForDelivery(ctx, operation, "copy", bytesCopied+copied, &bytesTotal)
		}); err != nil {
			logMoveStage(ctx, operation, "copy", started, err)
			if ctx.Err() != nil {
				return err
			}
			return worker.rollbackTargets(ctx, operation, snapshot, staging, err)
		}
		bytesCopied += file.Size
		if err := worker.operations.ProgressForDelivery(ctx, operation, "copy", bytesCopied, &bytesTotal); err != nil {
			return err
		}
	}
	logMoveStage(ctx, operation, "copy", started, nil)
	if err := worker.operations.RunningForDelivery(ctx, operation, "verify"); err != nil {
		return err
	}
	verified := make(map[uuid.UUID]struct{})
	for _, file := range snapshot.Files {
		if _, done := verified[file.InstallationID]; done {
			continue
		}
		if err := worker.confirmInstallation(ctx, payloadRoot, readyByID[file.InstallationID], file); err != nil {
			return worker.rollbackTargets(ctx, operation, snapshot, staging, err)
		}
		verified[file.InstallationID] = struct{}{}
	}
	if err := worker.operations.RunningForDelivery(ctx, operation, "commit_targets"); err != nil {
		if ctx.Err() != nil {
			return err
		}
		return worker.rollbackTargets(ctx, operation, snapshot, staging, err)
	}
	if publication == nil {
		publication, err = newMovePublication(staging, operation.ID, snapshot)
		if err != nil {
			return worker.rollbackTargets(ctx, operation, snapshot, staging, err)
		}
	}
	started = time.Now()
	err = worker.commitTargets(ctx, snapshot, staging, publication)
	logMoveStage(ctx, operation, "commit_targets", started, err)
	if err != nil {
		if ctx.Err() != nil {
			return err
		}
		return worker.rollbackTargets(ctx, operation, snapshot, staging, err)
	}
	if err := worker.verifyTargets(ctx, snapshot); err != nil {
		return worker.rollbackTargets(ctx, operation, snapshot, staging, err)
	}
	if err := worker.operations.RunningForDelivery(ctx, operation, "prepare_restore"); err != nil {
		return err
	}
	if err := recordMoveSources(snapshot, staging); err != nil {
		if ctx.Err() != nil {
			return err
		}
		return worker.rollbackTargets(ctx, operation, snapshot, staging, err)
	}
	if err := worker.operations.RunningForDelivery(ctx, operation, "switch"); err != nil {
		if ctx.Err() != nil {
			return err
		}
		return worker.rollbackTargets(ctx, operation, snapshot, staging, err)
	}
	started = time.Now()
	err = worker.repository.CommitToolsRootMove(ctx, operation.ID, snapshot.OldRoot, snapshot.NewRoot)
	logMoveStage(ctx, operation, "switch", started, err)
	if err != nil {
		if ctx.Err() != nil {
			return err
		}
		return worker.rollbackTargets(ctx, operation, snapshot, staging, err)
	}
	worker.operations.Notify(operation.ID)
	if snapshot.RemoveOldFiles {
		if err := worker.removeOldSources(snapshot, staging); err != nil {
			return worker.rollbackSwitched(ctx, operation, snapshot, staging, err)
		}
	}
	if err := worker.repository.FinishToolsRootMove(ctx, operation.ID); err != nil {
		return err
	}
	worker.operations.Notify(operation.ID)
	worker.dispatchPending(ctx, operation.ID)
	return cleanupCompletedMove(snapshot, operation.ID)
}

func cleanupCompletedMove(snapshot service.MoveSnapshot, operationID uuid.UUID) error {
	if err := cleanupOldSourceRestoreStaging(snapshot, operationID); err != nil {
		return filedecision.WithKind(err, filedecision.CompletedCleanupOutstanding)
	}
	return filedecision.WithKind(
		tools.CleanupOperationStaging(snapshot.NewRoot, operationID),
		filedecision.CompletedCleanupOutstanding,
	)
}

func (worker *MoveWorker) readCurrentInputs(ctx context.Context) (persistence.ToolsExecutionInputs, error) {
	if worker.inputs != nil {
		return worker.inputs.ReadToolsExecutionInputs(ctx, nil, worker.platform.GOOS, worker.platform.GOARCH)
	}
	root, _, err := worker.settings.GetToolsDirectory(ctx)
	if err != nil {
		return persistence.ToolsExecutionInputs{}, err
	}
	output, _, err := worker.settings.GetOutputDirectory(ctx)
	if err != nil {
		return persistence.ToolsExecutionInputs{}, err
	}
	installations, err := worker.repository.ListInstallations(ctx, "", worker.platform.GOOS, worker.platform.GOARCH)
	return persistence.ToolsExecutionInputs{ToolsRoot: root, OutputRoot: output, Installations: installations}, err
}

func (worker *MoveWorker) failBeforeRecovery(ctx context.Context, operation *persistence.Operation, cause error) error {
	if moveNeedsRollbackOnRetry(operation.Stage) {
		return filedecision.WithKind(cause, filedecision.RecoveryRequired)
	}
	// Reaching this check before recovery does not prove a deterministic
	// refusal. In particular, fail may return a settlement error rather
	// than the original action error.
	return worker.fail(ctx, operation, cause)
}

func validateMoveSnapshot(snapshot service.MoveSnapshot, goos string) error {
	if snapshot.SchemaVersion != 1 || !filepath.IsAbs(snapshot.OldRoot) || filepath.Clean(snapshot.OldRoot) != snapshot.OldRoot ||
		settings.PathsOverlap(snapshot.OldRoot, snapshot.NewRoot) {
		return fmt.Errorf("invalid move snapshot")
	}
	normalized, err := settings.NormalizePath(snapshot.NewRoot)
	if err != nil || normalized != snapshot.NewRoot {
		return fmt.Errorf("move snapshot contains an invalid new tools root")
	}
	for _, file := range snapshot.Files {
		if err := validateMoveFile(file, snapshot, goos); err != nil {
			return err
		}
	}
	return nil
}

func validateMoveFile(file service.MoveFileIdentity, snapshot service.MoveSnapshot, goos string) error {
	relative, err := tools.ManagedRelativePath(file.PackageKind, file.ReleaseIdentity)
	if err != nil || relative != filepath.Clean(file.RelativePath) {
		return fmt.Errorf("move snapshot has an invalid managed relative path")
	}
	if file.SourcePath != filepath.Join(snapshot.OldRoot, relative, file.Executable) ||
		file.TargetPath != filepath.Join(snapshot.NewRoot, relative, file.Executable) {
		return fmt.Errorf("move snapshot contains a non-managed executable path")
	}
	expected := false
	for _, name := range tools.ExpectedExecutables(file.PackageKind, goos) {
		expected = expected || file.Executable == name
	}
	if !expected {
		return fmt.Errorf("move snapshot contains an unexpected executable")
	}
	if len(file.SHA256) != 64 || file.Size < 0 || file.MTime == nil {
		return fmt.Errorf("move snapshot has invalid executable identity")
	}
	if _, err := hex.DecodeString(file.SHA256); err != nil {
		return fmt.Errorf("move snapshot has invalid executable identity")
	}
	return nil
}

func moveSourceStamp(file service.MoveFileIdentity) *toolFileStamp {
	if file.MTime == nil {
		return nil
	}
	return &toolFileStamp{Size: file.Size, MTime: fileversion.NormalizeMTime(time.Unix(0, *file.MTime)).UnixNano()}
}

func copyMovePayload(oldRoot, staging string, file service.MoveFileIdentity, destination string, progress func(int64)) error {
	source := file.SourcePath
	info, err := inspectToolFile(oldRoot, source, false)
	if err != nil || !moveSourceStamp(file).matches(info) {
		return fmt.Errorf("managed source metadata changed after move preflight")
	}
	if _, err := inspectToolFile(staging, destination, false); err == nil {
		if err := tools.VerifySHA256(destination, file.SHA256); err == nil {
			return nil
		}
		if err := os.Remove(destination); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	digest, err := tools.SHA256File(source)
	if err != nil || digest != file.SHA256 {
		return fmt.Errorf("managed source changed after move preflight")
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
		return err
	}
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer func() { _ = input.Close() }()
	output, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o700)
	if err != nil {
		return err
	}
	written, copyErr := io.Copy(&moveProgressWriter{writer: output, progress: progress}, input)
	closeErr := output.Close()
	if copyErr != nil {
		_ = os.Remove(destination)
		return copyErr
	}
	if closeErr != nil {
		_ = os.Remove(destination)
		return closeErr
	}
	if written != file.Size {
		_ = os.Remove(destination)
		return fmt.Errorf("managed executable size changed during copy")
	}
	return tools.VerifySHA256(destination, file.SHA256)
}

type moveProgressWriter struct {
	writer   io.Writer
	progress func(int64)
	count    int64
}

func (writer *moveProgressWriter) Write(data []byte) (int, error) {
	n, err := writer.writer.Write(data)
	writer.count += int64(n)
	if writer.progress != nil && n > 0 {
		writer.progress(writer.count)
	}
	return n, err
}

func (worker *MoveWorker) commitTargets(ctx context.Context, snapshot service.MoveSnapshot, staging string, publication *movePublication) error {
	for index, file := range snapshot.Files {
		record := &publication.Files[index]
		target := record.Target
		if err := tools.HasSymlinkAncestors(snapshot.NewRoot, filepath.Dir(target)); err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		targetInfo, err := inspectToolFile(snapshot.NewRoot, target, true)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		backup := filepath.Join(staging, "target-backups", strconv.Itoa(index))
		if record.Payload.matches(targetInfo) {
			if !record.Linked {
				return ambiguousToolTarget(target)
			}
			if record.Original != nil {
				info, err := inspectToolFile(staging, backup, true)
				if err != nil || !record.Original.matches(info) {
					return fmt.Errorf("confirmed move backup changed")
				}
			}
			continue
		}
		payload := filepath.Join(staging, "payload", file.RelativePath, file.Executable)
		info, err := inspectToolFile(staging, payload, false)
		if err != nil {
			return err
		}
		if record.Payload != nil && !record.Payload.matches(info) {
			return fmt.Errorf("move executable metadata changed before publication")
		}
		if err := tools.VerifySHA256(payload, file.SHA256); err != nil {
			return fmt.Errorf("verified move executable changed before publication: %w", err)
		}
		if record.Original != nil {
			if err := stageToolConflict(staging, target, backup, targetInfo, record.Original, record.Payload != nil); err != nil {
				return err
			}
		} else if targetInfo != nil {
			return fmt.Errorf("unconfirmed target appeared after move preflight")
		}
		if record.Payload == nil || record.Linked {
			// Persist the expected target tuple before the no-clobber link.
			stamp := observeToolFile(info)
			record.Payload, record.Linked = &stamp, false
			if err := saveMovePublication(staging, publication); err != nil {
				return err
			}
		}
		if err := os.Link(payload, target); err != nil {
			return fmt.Errorf("publish move target without overwrite: %w", err)
		}
		record.Linked = true
		if err := saveMovePublication(staging, publication); err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return verifyPublishedMoveTargets(snapshot, publication)
}

func oldSourceRestorePaths(target string, token uuid.UUID) (string, string) {
	dir := filepath.Join(filepath.Dir(target), ".melotrove-restore-"+token.String())
	return filepath.Join(dir, "source"), filepath.Join(dir, "backup")
}

type moveRestoreRecord struct {
	Token      uuid.UUID      `json:"token"`
	Lease      uuid.UUID      `json:"lease"`
	SourcePath string         `json:"source_path"`
	Source     *toolFileStamp `json:"source"`
	Backup     *toolFileStamp `json:"backup,omitempty"`
	Ready      bool           `json:"ready"`
}

func (record *moveRestoreRecord) matchesSource(file service.MoveFileIdentity) bool {
	expected := moveSourceStamp(file)
	return record != nil && record.Token != uuid.Nil && record.Lease != uuid.Nil && record.SourcePath == file.SourcePath &&
		record.Source.sameVersion(expected)
}

func oldSourceRestoreJournal(staging string, index int) string {
	return filepath.Join(staging, fmt.Sprintf("old-source-restore-%d.json", index))
}

func recordMoveSources(snapshot service.MoveSnapshot, staging string) error {
	for index, file := range snapshot.Files {
		info, err := inspectToolFile(snapshot.OldRoot, file.SourcePath, false)
		if err != nil || !moveSourceStamp(file).matches(info) {
			return fmt.Errorf("managed source metadata changed before root switch")
		}
		if err := tools.VerifySHA256(file.SourcePath, file.SHA256); err != nil {
			return err
		}
		journal := oldSourceRestoreJournal(staging, index)
		record, err := loadOldSourceRestoreRecord(journal)
		if err != nil {
			return err
		}
		if record != nil {
			if !record.matchesSource(file) {
				return fmt.Errorf("managed source ownership changed before root switch")
			}
		} else {
			record = &moveRestoreRecord{Token: uuid.New(), Lease: uuid.New(), SourcePath: file.SourcePath, Source: moveSourceStamp(file)}
			if err := saveOldSourceRestoreRecord(journal, record); err != nil {
				return err
			}
		}
		if err := prepareOldSourceRestore(snapshot.OldRoot, file, journal, record); err != nil {
			return err
		}
	}
	return nil
}

func loadOldSourceRestoreRecord(journal string) (*moveRestoreRecord, error) {
	info, err := os.Lstat(journal)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > 1<<20 {
		return nil, fmt.Errorf("invalid old source restore journal")
	}
	raw, err := os.ReadFile(journal)
	if err != nil {
		return nil, err
	}
	var record moveRestoreRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		return nil, err
	}
	return &record, nil
}

func saveOldSourceRestoreRecord(journal string, record *moveRestoreRecord) error {
	file, err := os.CreateTemp(filepath.Dir(journal), ".old-source-restore-")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	writeErr := json.NewEncoder(file).Encode(record)
	syncErr := file.Sync()
	if err := errors.Join(writeErr, syncErr, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), journal)
}

func prepareOldSourceRestore(root string, file service.MoveFileIdentity, journal string, record *moveRestoreRecord) error {
	target := file.SourcePath
	original, backup := oldSourceRestorePaths(target, record.Token)
	dir := filepath.Dir(original)
	if err := reserveMoveRestoreDirectory(root, dir, record.Lease); err != nil {
		return err
	}
	// Retain the original bytes until cleanup; never modify the live source.
	if err := os.Link(target, original); err != nil && !os.IsExist(err) {
		return err
	}
	info, err := inspectToolFile(root, original, false)
	if err != nil || !record.Source.matches(info) {
		return fmt.Errorf("unknown original source witness")
	}
	if record.Backup != nil {
		info, err := inspectToolFile(root, backup, false)
		if err != nil || !record.Backup.matches(info) {
			return fmt.Errorf("unknown old source recovery copy")
		}
		if err := tools.VerifySHA256(backup, file.SHA256); err != nil {
			return err
		}
		record.Ready = true
		return saveOldSourceRestoreRecord(journal, record)
	}
	input, err := os.Open(original)
	if err != nil {
		return err
	}
	defer func() { _ = input.Close() }()
	info, err = input.Stat()
	if err != nil || !record.Source.matches(info) {
		return fmt.Errorf("move recovery source changed before copy")
	}
	// Only the leased private directory may have an interrupted copy. Unlink
	// that entry rather than truncating it, so even an external alias is intact.
	if _, err := inspectToolFile(root, backup, false); err == nil {
		if err := os.Remove(backup); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("move recovery copy at %q is blocked; inspect and move the entry aside, then retry: %w", backup, err)
	}
	output, err := os.OpenFile(backup, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o700)
	if err != nil {
		return err
	}
	defer func() { _ = output.Close() }()
	if _, err := io.Copy(output, input); err != nil {
		return err
	}
	if err := output.Chmod(info.Mode().Perm()); err != nil {
		return err
	}
	if err := output.Sync(); err != nil {
		return err
	}
	info, err = output.Stat()
	if err != nil {
		return err
	}
	if info.ModTime().IsZero() {
		return fmt.Errorf("old source recovery copy modification time is unavailable")
	}
	if err := output.Close(); err != nil {
		return err
	}
	stamp := observeToolFile(info)
	info, err = inspectToolFile(root, backup, false)
	if err != nil || !stamp.matches(info) {
		return fmt.Errorf("old source recovery copy changed before journaling")
	}
	if err := tools.VerifySHA256(backup, file.SHA256); err != nil {
		return err
	}
	record.Backup, record.Ready = &stamp, true
	return saveOldSourceRestoreRecord(journal, record)
}

func restoreMoveSource(root string, file service.MoveFileIdentity, staging string, index int) error {
	record, err := loadOldSourceRestoreRecord(oldSourceRestoreJournal(staging, index))
	if err != nil {
		return err
	}
	if !record.matchesSource(file) || !record.Ready || record.Backup == nil {
		return fmt.Errorf("old source restoration witnesses were not prepared before switch")
	}
	info, err := inspectToolFile(root, file.SourcePath, false)
	if err == nil {
		if !record.Source.matches(info) && !record.Backup.matches(info) {
			return fmt.Errorf("unknown old source blocks restoration")
		}
		return tools.VerifySHA256(file.SourcePath, file.SHA256)
	} else if !os.IsNotExist(err) {
		return err
	}
	original, backup := oldSourceRestorePaths(file.SourcePath, record.Token)
	if err := checkMoveRestoreLease(root, filepath.Dir(backup), record.Lease); err != nil {
		return err
	}
	for _, candidate := range []struct {
		path  string
		stamp *toolFileStamp
	}{{backup, record.Backup}, {original, record.Source}} {
		info, err := inspectToolFile(root, candidate.path, false)
		if err != nil || !candidate.stamp.matches(info) {
			continue
		}
		if err := tools.VerifySHA256(candidate.path, file.SHA256); err == nil {
			// No allocation, truncation, or copy after switch. The link cannot
			// overwrite an operator file that appeared at the source pathname.
			return os.Link(candidate.path, file.SourcePath)
		}
	}
	return fmt.Errorf("no fresh old source restoration witness remains valid")
}

func cleanupOldSourceRestoreStaging(snapshot service.MoveSnapshot, operationID uuid.UUID) error {
	staging := filepath.Join(snapshot.NewRoot, ".staging", operationID.String())
	if err := tools.HasSymlinkAncestors(snapshot.NewRoot, staging); err != nil {
		return err
	}
	for index, file := range snapshot.Files {
		record, err := loadOldSourceRestoreRecord(oldSourceRestoreJournal(staging, index))
		if err != nil {
			return err
		}
		if !record.matchesSource(file) {
			continue
		}
		original, backup := oldSourceRestorePaths(file.SourcePath, record.Token)
		dir := filepath.Dir(backup)
		if err := checkMoveRestoreLease(snapshot.OldRoot, dir, record.Lease); os.IsNotExist(err) {
			continue
		} else if err != nil {
			return err
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		if len(entries) == 1 && entries[0].Name() == moveRestoreLeaseFile {
			if err := os.Remove(filepath.Join(dir, moveRestoreLeaseFile)); err != nil {
				return err
			}
			if err := os.Remove(dir); err != nil {
				return err
			}
		}
		for _, witness := range []struct {
			path  string
			stamp *toolFileStamp
		}{{original, record.Source}, {backup, record.Backup}} {
			if witness.stamp == nil {
				continue
			}
			info, err := os.Lstat(witness.path)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() || !witness.stamp.matches(info) {
				continue
			}
			if err := os.Remove(witness.path); err != nil {
				return err
			}
		}
	}
	return nil
}

func (worker *MoveWorker) verifyTargets(ctx context.Context, snapshot service.MoveSnapshot) error {
	installations, err := worker.repository.ListInstallations(ctx, "", worker.platform.GOOS, worker.platform.GOARCH)
	if err != nil {
		return err
	}
	byID := make(map[uuid.UUID]persistence.ToolInstallation, len(installations))
	for _, installation := range installations {
		if installation.State == "ready" {
			byID[installation.ID] = installation
		}
	}
	verified := make(map[uuid.UUID]struct{})
	for _, file := range snapshot.Files {
		installation, ok := byID[file.InstallationID]
		if !ok || filepath.Clean(installation.RelativePath) != filepath.Clean(file.RelativePath) || installation.PackageKind != string(file.PackageKind) || installation.ReleaseIdentity != file.ReleaseIdentity {
			return fmt.Errorf("move snapshot does not match managed installation identity")
		}
		if file.Version == "" || file.Version != installation.Version {
			return fmt.Errorf("move snapshot does not match managed installation version")
		}
		if _, done := verified[file.InstallationID]; done {
			continue
		}
		if err := worker.confirmInstallation(ctx, snapshot.NewRoot, installation, file); err != nil {
			return err
		}
		verified[file.InstallationID] = struct{}{}
	}
	return nil
}

func (worker *MoveWorker) confirmInstallation(ctx context.Context, root string, installation persistence.ToolInstallation, file service.MoveFileIdentity) error {
	if installation.ID != file.InstallationID || installation.PackageKind != string(file.PackageKind) ||
		filepath.Clean(filepath.FromSlash(installation.RelativePath)) != filepath.Clean(filepath.FromSlash(file.RelativePath)) ||
		installation.ReleaseIdentity != file.ReleaseIdentity ||
		installation.PlatformGOOS != worker.platform.GOOS || installation.PlatformGOARCH != worker.platform.GOARCH {
		return fmt.Errorf("move snapshot does not match managed installation identity")
	}
	if file.Version == "" || file.Version != installation.Version {
		return fmt.Errorf("move snapshot does not match managed installation version")
	}
	_, err := confirmReadyInstallation(ctx, worker.lifecycle, root, &installation, worker.platform.GOOS)
	return err
}

func (worker *MoveWorker) removeOldSources(snapshot service.MoveSnapshot, staging string) error {
	for index, file := range snapshot.Files {
		record, err := loadOldSourceRestoreRecord(oldSourceRestoreJournal(staging, index))
		if err != nil {
			return err
		}
		if !record.matchesSource(file) || !record.Ready || record.Backup == nil {
			return fmt.Errorf("old source restoration witnesses were not prepared before cleanup")
		}
		original, backup := oldSourceRestorePaths(file.SourcePath, record.Token)
		if err := checkMoveRestoreLease(snapshot.OldRoot, filepath.Dir(backup), record.Lease); err != nil {
			return err
		}
		originalInfo, err := inspectToolFile(snapshot.OldRoot, original, false)
		if err != nil || !record.Source.matches(originalInfo) {
			return fmt.Errorf("old source restoration witness ownership changed")
		}
		backupInfo, err := inspectToolFile(snapshot.OldRoot, backup, false)
		if err != nil || !record.Backup.matches(backupInfo) {
			return fmt.Errorf("old source recovery copy changed")
		}
		if err := tools.VerifySHA256(backup, file.SHA256); err != nil {
			return err
		}
		sourceInfo, err := inspectToolFile(snapshot.OldRoot, file.SourcePath, false)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if !record.Source.matches(sourceInfo) {
			return fmt.Errorf("unknown old managed source blocks cleanup")
		}
		if err := tools.VerifySHA256(file.SourcePath, file.SHA256); err != nil {
			return err
		}
		if err := os.Remove(file.SourcePath); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func (worker *MoveWorker) rollbackSwitched(ctx context.Context, operation *persistence.Operation, snapshot service.MoveSnapshot, staging string, cause error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if operation.Stage != "rollback_pending" {
		if err := worker.operations.RunningForDelivery(ctx, operation, "rollback_pending"); err != nil {
			return err
		}
	}
	for index, file := range snapshot.Files {
		if err := restoreMoveSource(snapshot.OldRoot, file, staging, index); err != nil {
			return filedecision.WithKind(err, filedecision.RecoveryRequired)
		}
	}
	if err := restoreMoveTargets(snapshot, staging, operation.ID); err != nil {
		return filedecision.WithKind(errors.Join(cause, err), filedecision.RecoveryRequired)
	}
	if err := worker.repository.RollbackToolsRootMove(ctx, operation.ID, snapshot.OldRoot, snapshot.NewRoot); err != nil {
		return err
	}
	worker.operations.Notify(operation.ID)
	if err := cleanupOldSourceRestoreStaging(snapshot, operation.ID); err != nil {
		return err
	}
	if err := tools.CleanupOperationStaging(snapshot.NewRoot, operation.ID); err != nil {
		return err
	}
	return worker.fail(ctx, operation, cause)
}

func restoreMoveTargets(snapshot service.MoveSnapshot, staging string, operationID uuid.UUID) error {
	publication, err := loadMovePublication(staging, operationID, snapshot)
	if err != nil {
		return err
	}
	var rollbackErrors []error
	for index := len(snapshot.Files) - 1; index >= 0; index-- {
		file := snapshot.Files[index]
		backup := filepath.Join(staging, "target-backups", strconv.Itoa(index))
		backupInfo, backupErr := inspectToolFile(staging, backup, true)
		if backupErr != nil && !os.IsNotExist(backupErr) {
			rollbackErrors = append(rollbackErrors, backupErr)
			continue
		}
		record := &movePublicationFile{}
		if publication != nil {
			record = &publication.Files[index]
		}
		if backupInfo != nil && !record.Original.matches(backupInfo) {
			rollbackErrors = append(rollbackErrors, fmt.Errorf("confirmed move backup is not journaled or changed"))
			continue
		}
		if backupInfo == nil && record.Original != nil && record.Payload != nil && !record.Restored {
			rollbackErrors = append(rollbackErrors, fmt.Errorf("confirmed move backup %q is missing; recover the backup before retrying", backup))
			continue
		}
		if backupInfo == nil && record.Payload == nil {
			continue
		}
		targetInfo, err := inspectToolFile(snapshot.NewRoot, file.TargetPath, true)
		if err != nil && !os.IsNotExist(err) {
			rollbackErrors = append(rollbackErrors, err)
			continue
		}
		if targetInfo != nil {
			// A matching tuple establishes freshness, not that the live entry
			// is ours to unlink. This holds even after a completed link.
			if (!record.Restored || !record.Original.matches(targetInfo)) &&
				(backupInfo != nil || record.Payload.matches(targetInfo)) {
				rollbackErrors = append(rollbackErrors, ambiguousToolTarget(file.TargetPath))
			}
			continue
		}
		if backupInfo != nil {
			if err := os.Link(backup, file.TargetPath); err != nil {
				rollbackErrors = append(rollbackErrors, err)
				continue
			}
			record.Restored = true
			if err := saveMovePublication(staging, publication); err != nil {
				rollbackErrors = append(rollbackErrors, err)
				break
			}
		}
	}
	if len(rollbackErrors) > 0 {
		return fmt.Errorf("move target rollback incomplete: %w", errors.Join(rollbackErrors...))
	}
	return nil
}

func (worker *MoveWorker) rollbackTargets(ctx context.Context, operation *persistence.Operation, snapshot service.MoveSnapshot, staging string, cause error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := restoreMoveTargets(snapshot, staging, operation.ID); err != nil {
		return filedecision.WithKind(errors.Join(cause, err), filedecision.RecoveryRequired)
	}
	if err := cleanupOldSourceRestoreStaging(snapshot, operation.ID); err != nil {
		return errors.Join(cause, fmt.Errorf("move rollback cleanup failed: %w", err))
	}
	if err := tools.CleanupOperationStaging(snapshot.NewRoot, operation.ID); err != nil {
		return fmt.Errorf("move rollback cleanup failed: %w", err)
	}
	return worker.fail(ctx, operation, cause)
}

func (worker *MoveWorker) fail(ctx context.Context, operation *persistence.Operation, cause error) error {
	if ctx.Err() != nil {
		return cause
	}
	facts := toolOperationFailureFacts(cause, deliverydiagnostic.ActionMoveTools, deliverydiagnostic.StageMovingTools)
	if err := worker.operations.FailForDelivery(ctx, operation, "move", "The tools directory move failed. The current tools directory is unchanged.", facts); err != nil {
		return fmt.Errorf("%v; mark move failed: %w", cause, err)
	}
	worker.dispatchPending(ctx, operation.ID)
	return nil
}

func (worker *MoveWorker) dispatchPending(ctx context.Context, operationID uuid.UUID) {
	if worker.pending == nil {
		return
	}
	started := time.Now()
	if err := worker.pending.DispatchPending(context.WithoutCancel(ctx)); err != nil {
		slog.WarnContext(ctx, "pending source analysis dispatch failed after tools root move",
			"operation_id", operationID, "stage", "dispatch_pending", "reason", maintenanceReason(err),
			"duration_ms", time.Since(started).Milliseconds())
	}
}

func logMoveStage(ctx context.Context, operation *persistence.Operation, stage string, started time.Time, err error) {
	level := slog.LevelDebug
	if err != nil {
		level = slog.LevelWarn
	}
	slog.Log(ctx, level, "tools move stage completed", "operation_id", operation.ID, "job_id", operation.RiverJobID,
		"application_attempt", operation.Attempt, "stage", stage, "reason", maintenanceReason(err),
		"duration_ms", time.Since(started).Milliseconds())
}
