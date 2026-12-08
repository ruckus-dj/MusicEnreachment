//go:build integration

package persistence_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/riverqueue/river/rivermigrate"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
	"github.com/uptrace/bun"
)

type testToolsDirectory string

func (directory testToolsDirectory) GetToolsDirectory(context.Context) (string, bool, error) {
	return string(directory), true, nil
}

type acceptingInstallationVerifier struct{}

func (acceptingInstallationVerifier) ConfirmReadyInstallation(_ context.Context, _ string, installation tools.ReadyInstallation) (tools.VerificationResult, error) {
	return tools.VerificationResult{Version: installation.Version, Evidence: installation.Evidence}, nil
}

type transactionTestArgs struct{}

func (transactionTestArgs) Kind() string { return "setup_manager_integration_test" }

func TestSetupManagerPersistenceWithPostgreSQL(t *testing.T) {
	t.Parallel()
	database := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	repository := persistence.NewSetupManagerRepository(database)
	toolsRoot, err := settings.NormalizePath(t.TempDir())
	if err != nil {
		t.Fatalf("normalize tools root: %v", err)
	}
	if err := persistence.NewSettingsRepository(database).Set(ctx, settings.ToolsDirectoryKey, toolsRoot); err != nil {
		t.Fatalf("set tools root before creating installations: %v", err)
	}
	installation := &persistence.ToolInstallation{
		ID:                 uuid.New(),
		PackageKind:        "ffmpeg",
		PlatformGOOS:       "linux",
		PlatformGOARCH:     "amd64",
		SourceName:         "btbn",
		ReleaseIdentity:    "7.1",
		RelativePath:       "ffmpeg/7.1",
		State:              "preparing",
		ArtifactIdentities: json.RawMessage(`{"archive":"ffmpeg-7.1"}`),
	}
	if err := repository.CreateInstallation(ctx, installation); err != nil {
		t.Fatalf("create installation: %v", err)
	}
	duplicate := *installation
	duplicate.ID = uuid.New()
	if err := repository.CreateInstallation(ctx, &duplicate); err == nil {
		t.Fatal("duplicate installation identity was accepted")
	}
	installations, err := repository.ListInstallations(ctx, "ffmpeg", "linux", "amd64")
	if err != nil || len(installations) != 1 {
		t.Fatalf("list installations = %d, %v; want 1, nil", len(installations), err)
	}
	if _, err := repository.GetInstallationByIdentity(ctx, "ffmpeg", "btbn", "7.1", "linux", "amd64"); err != nil {
		t.Fatalf("get installation by identity: %v", err)
	}
	verifiedAt := time.Now().UTC()
	if err := repository.MarkInstallationReady(ctx, installation.ID, json.RawMessage(`{"ffmpeg":"ffmpeg version 7.1","ffprobe":"ffprobe version 7.1"}`), verifiedAt); err != nil {
		t.Fatalf("mark installation ready: %v", err)
	}
	ready, err := repository.GetInstallation(ctx, installation.ID)
	if err != nil || ready.State != "ready" || ready.VerifiedAt == nil {
		t.Fatalf("ready installation = %#v, %v", ready, err)
	}
	if err := settings.New(persistence.NewSettingsRepository(database), nil).CompleteSetup(ctx); err != nil {
		t.Fatalf("complete setup before retry history scenario: %v", err)
	}

	snapshot, err := json.Marshal(map[string]string{"target_identity": "ffmpeg:btbn:7.1:linux:amd64"})
	if err != nil {
		t.Fatalf("marshal operation snapshot: %v", err)
	}
	operation := &persistence.Operation{ID: uuid.New(), Kind: "install", State: "queued", Stage: "download", InputSnapshot: json.RawMessage(snapshot), TargetInstallationID: &installation.ID}
	if err := repository.CreateOperation(ctx, operation); err != nil {
		t.Fatalf("create operation: %v", err)
	}
	duplicateOperation := *operation
	duplicateOperation.ID = uuid.New()
	duplicateOperation.InputSnapshot = json.RawMessage(`{"target_identity":"different-client-value"}`)
	if err := repository.CreateOperation(ctx, &duplicateOperation); err == nil {
		t.Fatal("conflicting operation for the same installation was accepted")
	}
	differentTarget := &persistence.ToolInstallation{ID: uuid.New(), PackageKind: "fpcalc", PlatformGOOS: "linux", PlatformGOARCH: "amd64", SourceName: "chromaprint", ReleaseIdentity: "1.5.1", RelativePath: "fpcalc/1.5.1", State: "preparing"}
	if err := repository.CreateInstallation(ctx, differentTarget); err != nil {
		t.Fatalf("create different target installation: %v", err)
	}
	differentTargetOperation := &persistence.Operation{ID: uuid.New(), Kind: "install", State: "queued", Stage: "download", InputSnapshot: json.RawMessage(`{"target_identity":"fpcalc:chromaprint:1.5.1:linux:amd64"}`), TargetInstallationID: &differentTarget.ID}
	if err := repository.CreateOperation(ctx, differentTargetOperation); err != nil {
		t.Fatalf("create operation for a different installation: %v", err)
	}
	moveOperation := &persistence.Operation{
		ID:            uuid.New(),
		Kind:          "move_tools_root",
		State:         "queued",
		Stage:         "preflight",
		InputSnapshot: json.RawMessage(`{"old_root":"/tools","new_root":"/new-tools"}`),
	}
	if err := repository.CreateOperation(ctx, moveOperation); err == nil {
		t.Fatal("tools-root move concurrent with installation was accepted")
	}
	operations, err := repository.ListOperations(ctx, "queued")
	if err != nil || len(operations) != 2 {
		t.Fatalf("list queued operations = %d, %v; want 2, nil", len(operations), err)
	}
	err = database.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		locked, err := repository.GetInstallationForUpdate(ctx, tx, installation.ID)
		if err != nil || locked.ID != installation.ID {
			t.Fatalf("lock installation = %#v, %v", locked, err)
		}
		conflicts, err := repository.ListActiveOperationConflictsForUpdate(ctx, tx, installation.ID)
		if err != nil || len(conflicts) != 1 {
			t.Fatalf("lock operation conflicts = %d, %v; want 1, nil", len(conflicts), err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("lock persistence rows: %v", err)
	}

	assertTransactionalRiverEnqueue(t, ctx, database, repository)
}

func TestActivateInstallationWithPostgreSQL(t *testing.T) {
	t.Parallel()
	database := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	repository := persistence.NewSetupManagerRepository(database)
	ready := createReadyInstallation(t, ctx, repository, "ffmpeg", "linux", "amd64", "7.1")
	activations := service.NewInstallations(repository, settings.Platform{GOOS: "linux", GOARCH: "amd64"}, testToolsDirectory("/tools"), acceptingInstallationVerifier{})
	if err := activations.Activate(ctx, "fpcalc", ready.ID); err == nil {
		t.Fatal("activation accepted the wrong package")
	}
	if err := service.NewInstallations(repository, settings.Platform{GOOS: "darwin", GOARCH: "arm64"}, testToolsDirectory("/tools"), acceptingInstallationVerifier{}).Activate(ctx, "ffmpeg", ready.ID); err == nil {
		t.Fatal("activation accepted the wrong platform")
	}
	unready := &persistence.ToolInstallation{ID: uuid.New(), PackageKind: "ffmpeg", PlatformGOOS: "linux", PlatformGOARCH: "amd64", SourceName: "test", ReleaseIdentity: "6.0", RelativePath: "ffmpeg/6.0", State: "preparing"}
	if err := repository.CreateInstallation(ctx, unready); err != nil {
		t.Fatalf("create unready installation: %v", err)
	}
	if err := activations.Activate(ctx, "ffmpeg", unready.ID); err == nil {
		t.Fatal("activation accepted an unready installation")
	}
	if err := settings.New(persistence.NewSettingsRepository(database), nil).CompleteSetup(ctx); err != nil {
		t.Fatalf("complete setup before explicit activation: %v", err)
	}
	if err := activations.Activate(ctx, "ffmpeg", ready.ID); err != nil {
		t.Fatalf("activate ready installation: %v", err)
	}
	var active string
	if err := database.QueryRowContext(ctx, "SELECT setting_value FROM app_setting WHERE setting_name = ?", settings.ActiveFFmpegInstallationKey).Scan(&active); err != nil || active != ready.ID.String() {
		t.Fatalf("active installation = %q, %v; want %q", active, err, ready.ID)
	}

	second := createReadyInstallation(t, ctx, repository, "ffmpeg", "linux", "amd64", "8.0")
	errors := make(chan error, 2)
	go func() { errors <- activations.Activate(ctx, "ffmpeg", ready.ID) }()
	go func() { errors <- activations.Activate(ctx, "ffmpeg", second.ID) }()
	for range 2 {
		if err := <-errors; err != nil {
			t.Fatalf("concurrent activation: %v", err)
		}
	}
	if err := database.QueryRowContext(ctx, "SELECT setting_value FROM app_setting WHERE setting_name = ?", settings.ActiveFFmpegInstallationKey).Scan(&active); err != nil || (active != ready.ID.String() && active != second.ID.String()) {
		t.Fatalf("concurrent active installation = %q, %v", active, err)
	}
}

func TestCommitToolsRootMoveSwitchesSettingAndOperationAtomically(t *testing.T) {
	t.Parallel()
	database := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	repository := persistence.NewSetupManagerRepository(database)
	settingsRepository := persistence.NewSettingsRepository(database)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	oldRoot, newRoot := filepath.Join(base, "old-tools"), filepath.Join(base, "new-tools")
	rollbackRoot, pendingRoot := filepath.Join(base, "rollback-tools"), filepath.Join(base, "pending-tools")
	otherRoot, wrongRoot := filepath.Join(base, "other-tools"), filepath.Join(base, "wrong-root")
	snapshot := func(oldRoot, newRoot string) json.RawMessage {
		t.Helper()
		value, err := json.Marshal(map[string]string{"old_root": oldRoot, "new_root": newRoot})
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	if err := settingsRepository.Set(ctx, settings.ToolsDirectoryKey, oldRoot); err != nil {
		t.Fatal(err)
	}
	operation := &persistence.Operation{
		ID: uuid.New(), Kind: "move_tools_root", State: "running", Stage: "switch",
		InputSnapshot: snapshot(oldRoot, newRoot),
	}
	if err := repository.CreateOperation(ctx, operation); err != nil {
		t.Fatal(err)
	}
	if err := repository.CommitToolsRootMove(ctx, operation.ID, oldRoot, newRoot); err != nil {
		t.Fatal(err)
	}
	current, _, err := settingsRepository.Get(ctx, settings.ToolsDirectoryKey)
	if err != nil || current != newRoot {
		t.Fatalf("tools directory = %q, %v", current, err)
	}
	switched, err := repository.GetOperation(ctx, operation.ID)
	if err != nil || switched.State != "running" || switched.Stage != "switched" {
		t.Fatalf("switched move operation = %#v, %v", switched, err)
	}
	if err := repository.FinishToolsRootMove(ctx, operation.ID); err != nil {
		t.Fatal(err)
	}
	finished, err := repository.GetOperation(ctx, operation.ID)
	if err != nil || finished.State != "succeeded" || finished.Stage != "switched" || finished.FinishedAt == nil {
		t.Fatalf("finished move operation = %#v, %v", finished, err)
	}

	rollback := &persistence.Operation{
		ID: uuid.New(), Kind: "move_tools_root", State: "running", Stage: "switch",
		InputSnapshot: snapshot(newRoot, rollbackRoot),
	}
	if err := repository.CreateOperation(ctx, rollback); err != nil {
		t.Fatalf("create rollback move: %v", err)
	}
	if err := repository.CommitToolsRootMove(ctx, rollback.ID, newRoot, rollbackRoot); err != nil {
		t.Fatalf("switch rollback move: %v", err)
	}
	if err := repository.RollbackToolsRootMove(ctx, rollback.ID, newRoot, wrongRoot); err == nil {
		t.Fatal("rollback accepted a root that was not current")
	}
	current, _, err = settingsRepository.Get(ctx, settings.ToolsDirectoryKey)
	if err != nil || current != rollbackRoot {
		t.Fatalf("rejected rollback changed tools directory = %q, %v", current, err)
	}
	switchedAgain, err := repository.GetOperation(ctx, rollback.ID)
	if err != nil || switchedAgain.State != "running" || switchedAgain.Stage != "switched" {
		t.Fatalf("rejected rollback changed operation = %#v, %v", switchedAgain, err)
	}
	if err := repository.RollbackToolsRootMove(ctx, rollback.ID, newRoot, rollbackRoot); err != nil {
		t.Fatalf("rollback switched tools root: %v", err)
	}
	current, _, err = settingsRepository.Get(ctx, settings.ToolsDirectoryKey)
	if err != nil || current != newRoot {
		t.Fatalf("rolled-back tools directory = %q, %v", current, err)
	}
	rolledBack, err := repository.GetOperation(ctx, rollback.ID)
	if err != nil || rolledBack.State != "running" || rolledBack.Stage != "rolled_back" {
		t.Fatalf("rolled-back operation = %#v, %v; want running/rolled_back", rolledBack, err)
	}
	target := createReadyInstallation(t, ctx, repository, "ffmpeg", "linux", "amd64", "rollback-target")
	blocked := &persistence.Operation{
		ID: uuid.New(), Kind: "install", State: "queued", Stage: "queued",
		InputSnapshot: json.RawMessage(`{"target_identity":"ffmpeg:rollback-target"}`), TargetInstallationID: &target.ID,
	}
	if err := repository.CreateOperation(ctx, blocked); err == nil {
		t.Fatal("operation was admitted while the rolled-back move remained active")
	}
	if err := repository.TransitionOperation(ctx, rollback.ID, func(operation *persistence.Operation) error {
		now := time.Now().UTC()
		safeError := "move rolled back"
		operation.State = "failed"
		operation.SafeError = &safeError
		operation.FinishedAt = &now
		return nil
	}); err != nil {
		t.Fatalf("finish rolled-back move: %v", err)
	}
	if err := repository.CreateOperation(ctx, blocked); err != nil {
		t.Fatalf("operation remained blocked after move became terminal: %v", err)
	}
	finishOperation(t, ctx, repository, blocked.ID)

	pendingRollback := &persistence.Operation{
		ID: uuid.New(), Kind: "move_tools_root", State: "running", Stage: "switch",
		InputSnapshot: snapshot(newRoot, pendingRoot),
	}
	if err := repository.CreateOperation(ctx, pendingRollback); err != nil {
		t.Fatalf("create pending rollback move: %v", err)
	}
	if err := repository.CommitToolsRootMove(ctx, pendingRollback.ID, newRoot, pendingRoot); err != nil {
		t.Fatalf("switch pending rollback move: %v", err)
	}
	if err := repository.TransitionOperation(ctx, pendingRollback.ID, func(operation *persistence.Operation) error {
		operation.Stage = "rollback_pending"
		return nil
	}); err != nil {
		t.Fatalf("mark rollback pending: %v", err)
	}
	if err := repository.RollbackToolsRootMove(ctx, pendingRollback.ID, newRoot, pendingRoot); err != nil {
		t.Fatalf("rollback pending tools root move: %v", err)
	}
	current, _, err = settingsRepository.Get(ctx, settings.ToolsDirectoryKey)
	if err != nil || current != newRoot {
		t.Fatalf("pending rollback tools directory = %q, %v", current, err)
	}
	pendingRolledBack, err := repository.GetOperation(ctx, pendingRollback.ID)
	if err != nil || pendingRolledBack.State != "running" || pendingRolledBack.Stage != "rolled_back" {
		t.Fatalf("pending rollback operation = %#v, %v; want running/rolled_back", pendingRolledBack, err)
	}
	if err := repository.TransitionOperation(ctx, pendingRollback.ID, func(operation *persistence.Operation) error {
		now := time.Now().UTC()
		safeError := "move rolled back"
		operation.State = "failed"
		operation.SafeError = &safeError
		operation.FinishedAt = &now
		return nil
	}); err != nil {
		t.Fatalf("finish pending rollback move: %v", err)
	}

	stale := &persistence.Operation{
		ID: uuid.New(), Kind: "move_tools_root", State: "running", Stage: "switch",
		InputSnapshot: snapshot(oldRoot, otherRoot),
	}
	if err := repository.CreateOperation(ctx, stale); err != nil {
		t.Fatal(err)
	}
	if err := repository.CommitToolsRootMove(ctx, stale.ID, oldRoot, otherRoot); err == nil {
		t.Fatal("stale move switched the tools root")
	}
	current, _, err = settingsRepository.Get(ctx, settings.ToolsDirectoryKey)
	if err != nil || current != newRoot {
		t.Fatalf("stale move changed tools directory to %q: %v", current, err)
	}
}

func TestDeleteInstallationCallbackFailureRollsBackRow(t *testing.T) {
	t.Parallel()
	database := testpostgres.OpenMigratedWithRiver(t)
	ctx := context.Background()
	repository := persistence.NewSetupManagerRepository(database)
	installation := createReadyInstallation(t, ctx, repository, "fpcalc", "linux", "amd64", "1.5.1")
	if _, err := database.ExecContext(ctx, "INSERT INTO app_setting (setting_name, setting_value, updated_at) VALUES (?, ?, now())", "tools_directory", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	wantErr := errors.New("filesystem removal failed")
	err := repository.DeleteInstallation(ctx, installation.ID, "fpcalc", "linux", "amd64", settings.ActiveFPCalcInstallationKey,
		func(*persistence.ToolInstallation, string) error { return wantErr })
	if !errors.Is(err, wantErr) {
		t.Fatalf("delete error = %v, want callback error", err)
	}
	if _, err := repository.GetInstallation(ctx, installation.ID); err != nil {
		t.Fatalf("installation row was deleted after callback failure: %v", err)
	}
}

func TestDeleteInstallationAndRetryUseConsistentOperationLockOrder(t *testing.T) {
	t.Parallel()
	database := testpostgres.OpenMigratedWithRiver(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	repository := persistence.NewSetupManagerRepository(database)
	driver := riverdatabasesql.New(database.DB)
	migrator, err := rivermigrate.New(driver, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := migrator.Migrate(ctx, rivermigrate.DirectionUp, nil); err != nil {
		t.Fatal(err)
	}
	client, err := river.NewClient(driver, &river.Config{})
	if err != nil {
		t.Fatal(err)
	}
	installation := createReadyInstallation(t, ctx, repository, "ffmpeg", "linux", "amd64", "7.1")
	if _, err := database.ExecContext(ctx, "UPDATE tool_installation SET state = 'failed' WHERE id = ?", installation.ID); err != nil {
		t.Fatal(err)
	}
	toolsRoot, err := settings.NormalizePath(t.TempDir())
	if err != nil {
		t.Fatalf("normalize tools root: %v", err)
	}
	if _, err := database.ExecContext(ctx, "INSERT INTO app_setting (setting_name, setting_value, updated_at) VALUES (?, ?, now())", "tools_directory", toolsRoot); err != nil {
		t.Fatal(err)
	}
	managedFile := filepath.Join(toolsRoot, installation.RelativePath, "probe")
	if err := os.MkdirAll(filepath.Dir(managedFile), 0o755); err != nil {
		t.Fatalf("create managed installation directory: %v", err)
	}
	if err := os.WriteFile(managedFile, []byte("preserve"), 0o600); err != nil {
		t.Fatalf("create managed installation file: %v", err)
	}
	finished := time.Now().UTC()
	safeError := "previous attempt failed"
	snapshot, err := json.Marshal(struct {
		TargetIdentity string `json:"target_identity"`
		SchemaVersion  int    `json:"schema_version"`
		ToolsRoot      string `json:"tools_root"`
	}{TargetIdentity: "ffmpeg:test:7.1:linux:amd64", SchemaVersion: 2, ToolsRoot: toolsRoot})
	if err != nil {
		t.Fatal(err)
	}
	operation := &persistence.Operation{
		ID: installation.ID, Kind: "install", State: "failed", Stage: "download",
		InputSnapshot:        snapshot,
		TargetInstallationID: &installation.ID, FinishedAt: &finished, SafeError: &safeError,
	}
	if err := repository.CreateOperation(ctx, operation); err != nil {
		t.Fatal(err)
	}
	attachTerminalToolJob := func(operation *persistence.Operation) {
		t.Helper()
		if err := database.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			job, err := client.InsertTx(ctx, tx.Tx, service.OperationJobArgs{OperationID: operation.ID}, nil)
			if err != nil {
				return err
			}
			operation.RiverJobID = &job.Job.ID
			_, err = tx.ExecContext(ctx, "UPDATE operation SET river_job_id = ? WHERE id = ?", job.Job.ID, operation.ID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := client.JobCancel(ctx, *operation.RiverJobID); err != nil {
			t.Fatal(err)
		}
	}
	attachTerminalToolJob(operation)

	inserter := riverInsertPause{RiverInserter: client, entered: make(chan struct{}), release: make(chan struct{})}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(inserter.release) }) }
	retryDone := make(chan error, 1)
	deleteDone := make(chan error, 1)
	deleteStarted := false
	retryJoined := false
	deleteJoined := false
	defer func() {
		release()
		if !retryJoined {
			<-retryDone
		}
		if deleteStarted && !deleteJoined {
			<-deleteDone
		}
	}()
	// Pause after retry holds the package and installation locks, before the job
	// insert and final UPDATE, to create a deterministic contention point.
	go func() {
		_, retryErr := repository.RetryOperationAndEnqueue(ctx, operation.ID, inserter,
			service.OperationJobArgs{OperationID: operation.ID}, nil)
		retryDone <- retryErr
	}()
	select {
	case <-inserter.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("retry did not reach River insert barrier")
	}

	deleteCallbackCalled := make(chan struct{}, 1)
	deleteStarted = true
	go func() {
		deleteDone <- repository.DeleteInstallation(ctx, installation.ID, "ffmpeg", "linux", "amd64", settings.ActiveFFmpegInstallationKey,
			func(target *persistence.ToolInstallation, root string) error {
				deleteCallbackCalled <- struct{}{}
				return os.RemoveAll(filepath.Join(root, target.RelativePath))
			})
	}()
	waitForDatabaseLockWait(t, ctx, database)
	select {
	case <-deleteCallbackCalled:
		t.Fatal("delete removed installation files while retry was becoming active")
	default:
	}
	release()
	retryErr := <-retryDone
	retryJoined = true
	if retryErr != nil {
		t.Fatalf("retry failed while delete waited for the package lock: %v", retryErr)
	}
	deleteErr := <-deleteDone
	deleteJoined = true
	if deleteErr == nil || (!strings.Contains(deleteErr.Error(), "not deletable") && !strings.Contains(deleteErr.Error(), "active operation")) {
		t.Fatalf("delete error = %v, want a refusal for the retried installation", deleteErr)
	}
	select {
	case <-deleteCallbackCalled:
		t.Fatal("delete called filesystem remover after retry became active")
	default:
	}
	remaining, err := repository.GetInstallation(ctx, installation.ID)
	if err != nil || remaining.State != "preparing" || remaining.PlatformGOOS != "linux" || remaining.PlatformGOARCH != "amd64" {
		t.Fatalf("installation after retry/delete contention = %#v, %v; want preparing linux/amd64", remaining, err)
	}
	if _, err := os.Stat(managedFile); err != nil {
		t.Fatalf("managed file was removed during retry contention: %v", err)
	}
	queued, err := repository.GetOperation(ctx, operation.ID)
	if err != nil || queued.State != "queued" || queued.TargetInstallationID == nil || *queued.TargetInstallationID != installation.ID {
		t.Fatalf("retried operation = %#v, %v; want queued with original target", queued, err)
	}

	// Activation retry uses the same generic repository entry point but does not
	// reset the installation to preparing. Its queued operation must still block
	// deletion before the filesystem callback runs.
	activationTarget := createReadyInstallation(t, ctx, repository, "fpcalc", "linux", "amd64", "1.6.0")
	activationFile := filepath.Join(toolsRoot, activationTarget.RelativePath, "probe")
	if err := os.MkdirAll(filepath.Dir(activationFile), 0o755); err != nil {
		t.Fatalf("create activation target directory: %v", err)
	}
	if err := os.WriteFile(activationFile, []byte("preserve"), 0o600); err != nil {
		t.Fatalf("create activation target file: %v", err)
	}
	activationFinished := time.Now().UTC()
	activationOperation := &persistence.Operation{
		ID: uuid.New(), Kind: "activate", State: "failed", Stage: "verify",
		InputSnapshot:        json.RawMessage(`{"target_identity":"fpcalc:test:1.6.0:linux:amd64"}`),
		TargetInstallationID: &activationTarget.ID, FinishedAt: &activationFinished, SafeError: &safeError,
	}
	if err := repository.CreateOperation(ctx, activationOperation); err != nil {
		t.Fatalf("create failed activation operation: %v", err)
	}
	attachTerminalToolJob(activationOperation)
	activationInserter := riverInsertPause{RiverInserter: client, entered: make(chan struct{}), release: make(chan struct{})}
	var activationReleaseOnce sync.Once
	activationRelease := func() { activationReleaseOnce.Do(func() { close(activationInserter.release) }) }
	activationRetryDone := make(chan error, 1)
	activationDeleteDone := make(chan error, 1)
	activationCallbackCalled := make(chan struct{}, 1)
	activationDeleteStarted := false
	activationRetryJoined := false
	activationDeleteJoined := false
	defer func() {
		activationRelease()
		if !activationRetryJoined {
			<-activationRetryDone
		}
		if activationDeleteStarted && !activationDeleteJoined {
			<-activationDeleteDone
		}
	}()
	go func() {
		_, retryErr := repository.RetryOperationAndEnqueue(ctx, activationOperation.ID, activationInserter,
			service.OperationJobArgs{OperationID: activationOperation.ID}, nil)
		activationRetryDone <- retryErr
	}()
	select {
	case <-activationInserter.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("activation retry did not reach River insert barrier")
	}
	activationDeleteStarted = true
	go func() {
		activationDeleteDone <- repository.DeleteInstallation(ctx, activationTarget.ID, "fpcalc", "linux", "amd64", settings.ActiveFPCalcInstallationKey,
			func(target *persistence.ToolInstallation, root string) error {
				activationCallbackCalled <- struct{}{}
				return os.RemoveAll(filepath.Join(root, target.RelativePath))
			})
	}()
	waitForDatabaseLockWait(t, ctx, database)
	select {
	case <-activationCallbackCalled:
		t.Fatal("delete removed activation target files while retry was becoming active")
	default:
	}
	activationRelease()
	activationRetryErr := <-activationRetryDone
	activationRetryJoined = true
	if activationRetryErr != nil {
		t.Fatalf("activation retry failed while delete waited for the package lock: %v", activationRetryErr)
	}
	activationDeleteErr := <-activationDeleteDone
	activationDeleteJoined = true
	if activationDeleteErr == nil || !strings.Contains(activationDeleteErr.Error(), "active operation") {
		t.Fatalf("activation delete error = %v, want active operation conflict", activationDeleteErr)
	}
	select {
	case <-activationCallbackCalled:
		t.Fatal("delete called filesystem remover after activation retry became active")
	default:
	}
	if _, err := os.Stat(activationFile); err != nil {
		t.Fatalf("activation target file was removed during retry contention: %v", err)
	}
	activationAfterRace, err := repository.GetInstallation(ctx, activationTarget.ID)
	if err != nil || activationAfterRace.State != "ready" || activationAfterRace.PlatformGOOS != "linux" || activationAfterRace.PlatformGOARCH != "amd64" {
		t.Fatalf("activation target after retry/delete contention = %#v, %v; want ready linux/amd64", activationAfterRace, err)
	}
	activationQueued, err := repository.GetOperation(ctx, activationOperation.ID)
	if err != nil || activationQueued.State != "queued" || activationQueued.TargetInstallationID == nil || *activationQueued.TargetInstallationID != activationTarget.ID {
		t.Fatalf("retried activation = %#v, %v; want queued with original target", activationQueued, err)
	}
}

type riverInsertPause struct {
	persistence.RiverInserter
	entered chan struct{}
	release chan struct{}
}

func (inserter riverInsertPause) InsertTx(ctx context.Context, tx *sql.Tx, args river.JobArgs, options *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	close(inserter.entered)
	select {
	case <-inserter.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return inserter.RiverInserter.InsertTx(ctx, tx, args, options)
}

func (inserter riverInsertPause) JobRetryTx(ctx context.Context, tx *sql.Tx, id int64) (*rivertype.JobRow, error) {
	close(inserter.entered)
	select {
	case <-inserter.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return inserter.RiverInserter.(persistence.RiverRetrier).JobRetryTx(ctx, tx, id)
}

func waitForDatabaseLockWait(t *testing.T, ctx context.Context, database *bun.DB) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var waiting bool
		if err := database.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM pg_stat_activity
			WHERE wait_event_type = 'Lock'
			AND query LIKE '%pg_advisory_xact_lock%'
			AND cardinality(pg_blocking_pids(pid)) > 0
		)`).Scan(ctx, &waiting); err != nil {
			t.Fatalf("observe package lock waiter: %v", err)
		}
		if waiting {
			return
		}
		runtime.Gosched()
	}
	t.Fatal("delete did not block on the package lock")
}

func createReadyInstallation(t *testing.T, ctx context.Context, repository *persistence.SetupManagerRepository, packageKind, goos, goarch, release string) *persistence.ToolInstallation {
	t.Helper()
	separator := "/"
	if goos == "windows" {
		separator = `\`
	}
	installation := &persistence.ToolInstallation{ID: uuid.New(), PackageKind: packageKind, PlatformGOOS: goos, PlatformGOARCH: goarch, SourceName: "test", ReleaseIdentity: release, RelativePath: packageKind + separator + release, State: "preparing"}
	if err := repository.CreateInstallation(ctx, installation); err != nil {
		t.Fatalf("create installation: %v", err)
	}
	versions := json.RawMessage(`{"fpcalc":"fpcalc version 1.5.1"}`)
	if packageKind == "ffmpeg" {
		versions = json.RawMessage(`{"ffmpeg":"ffmpeg version 7.1","ffprobe":"ffprobe version 7.1"}`)
	}
	if err := repository.MarkInstallationReady(ctx, installation.ID, versions, time.Now().UTC()); err != nil {
		t.Fatalf("mark installation ready: %v", err)
	}
	return installation
}

func finishOperation(t *testing.T, ctx context.Context, repository *persistence.SetupManagerRepository, id uuid.UUID) {
	t.Helper()
	if err := repository.TransitionOperation(ctx, id, func(operation *persistence.Operation) error {
		now := time.Now().UTC()
		operation.State = "succeeded"
		operation.Stage = "complete"
		operation.FinishedAt = &now
		return nil
	}); err != nil {
		t.Fatalf("finish operation %s: %v", id, err)
	}
}

func assertTransactionalRiverEnqueue(t *testing.T, ctx context.Context, database *bun.DB, repository *persistence.SetupManagerRepository) {
	t.Helper()
	expectedToolsRoot, exists, err := persistence.NewSettingsRepository(database).Get(ctx, settings.ToolsDirectoryKey)
	if err != nil || !exists {
		t.Fatalf("read tools root for installation enqueue: %q, exists=%v, err=%v", expectedToolsRoot, exists, err)
	}
	driver := riverdatabasesql.New(database.DB)
	migrator, err := rivermigrate.New(driver, nil)
	if err != nil {
		t.Fatalf("create River migrator: %v", err)
	}
	if _, err := migrator.Migrate(ctx, rivermigrate.DirectionUp, nil); err != nil {
		t.Fatalf("apply River migrations: %v", err)
	}
	client, err := river.NewClient(driver, &river.Config{})
	if err != nil {
		t.Fatalf("create River client: %v", err)
	}
	transactionInstallation := createReadyInstallation(t, ctx, repository, "fpcalc", "linux", "amd64", "1.5.1")
	committedSnapshot := json.RawMessage(`{"target_identity":"fpcalc:chromaprint:1.5.1:linux:amd64"}`)
	committedOperation := &persistence.Operation{ID: uuid.New(), Kind: "install", State: "queued", Stage: "download", InputSnapshot: committedSnapshot, TargetInstallationID: &transactionInstallation.ID}
	err = repository.CreateOperationAndEnqueue(ctx, committedOperation, client, transactionTestArgs{}, nil)
	if err != nil {
		t.Fatalf("commit operation and River job transaction: %v", err)
	}
	var committedOperations int
	if err := database.QueryRowContext(ctx, "SELECT count(*) FROM operation WHERE id = ?", committedOperation.ID).Scan(&committedOperations); err != nil {
		t.Fatalf("count committed operation: %v", err)
	}
	if committedOperations != 1 {
		t.Fatalf("committed operations = %d, want 1", committedOperations)
	}

	rolledBackSnapshot := committedSnapshot
	rolledBackOperation := &persistence.Operation{ID: uuid.New(), Kind: "install", State: "queued", Stage: "download", InputSnapshot: rolledBackSnapshot}
	err = repository.CreateOperationAndEnqueue(ctx, rolledBackOperation, client, transactionTestArgs{}, nil)
	if err == nil {
		t.Fatal("conflicting operation and River job were committed")
	}
	var rolledBackOperations int
	if err := database.QueryRowContext(ctx, "SELECT count(*) FROM operation WHERE id = ?", rolledBackOperation.ID).Scan(&rolledBackOperations); err != nil {
		t.Fatalf("count rolled-back operation: %v", err)
	}
	if rolledBackOperations != 0 {
		t.Fatalf("rolled-back operations = %d, want 0", rolledBackOperations)
	}
	var jobs int
	if err := database.QueryRowContext(ctx, "SELECT count(*) FROM river_job WHERE kind = ?", transactionTestArgs{}.Kind()).Scan(&jobs); err != nil {
		t.Fatalf("count River jobs: %v", err)
	}
	if jobs != 1 {
		t.Fatalf("River jobs = %d, want 1 committed job", jobs)
	}
	if _, err := client.JobCancel(ctx, *committedOperation.RiverJobID); err != nil {
		t.Fatal(err)
	}

	retryInstallation := createReadyInstallation(t, ctx, repository, "ffmpeg", "linux", "amd64", "8.0")
	retryRoot, exists, err := persistence.NewSettingsRepository(database).Get(ctx, settings.ToolsDirectoryKey)
	if err != nil || !exists {
		t.Fatalf("read tools root for retry: %q, exists=%v, err=%v", retryRoot, exists, err)
	}
	retrySnapshot, err := json.Marshal(service.InstallInputSnapshot{
		TargetIdentity: "ffmpeg:test:8.0:linux:amd64", SchemaVersion: 2, ToolsRoot: retryRoot,
		PackageKind: tools.PackageFFmpeg, SourceName: "test", ReleaseIdentity: "8.0",
	})
	if err != nil {
		t.Fatalf("marshal retry installation snapshot: %v", err)
	}
	finishedAt := time.Now().UTC()
	retryOperation := &persistence.Operation{ID: uuid.New(), Kind: "install", State: "failed", Stage: "verify", InputSnapshot: retrySnapshot, TargetInstallationID: &retryInstallation.ID, SafeError: stringPointer("safe failure"), FinishedAt: &finishedAt}
	if err := repository.CreateOperation(ctx, retryOperation); err != nil {
		t.Fatalf("create failed operation: %v", err)
	}
	if err := database.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		job, err := client.InsertTx(ctx, tx.Tx, service.OperationJobArgs{OperationID: retryOperation.ID}, nil)
		if err != nil {
			return err
		}
		retryOperation.RiverJobID = &job.Job.ID
		_, err = tx.ExecContext(ctx, "UPDATE operation SET river_job_id = ? WHERE id = ?", job.Job.ID, retryOperation.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.JobCancel(ctx, *retryOperation.RiverJobID); err != nil {
		t.Fatal(err)
	}
	if _, err := database.ExecContext(ctx, "UPDATE tool_installation SET state = 'failed' WHERE id = ?", retryInstallation.ID); err != nil {
		t.Fatalf("mark retry target failed: %v", err)
	}
	oldUpdatedAt := time.Date(2020, time.January, 1, 0, 0, 0, 0, time.UTC)
	if _, err := database.ExecContext(ctx, "UPDATE operation SET updated_at = ? WHERE id = ?", oldUpdatedAt, retryOperation.ID); err != nil {
		t.Fatalf("set old retry timestamp: %v", err)
	}
	retried, err := repository.RetryOperationAndEnqueue(ctx, retryOperation.ID, client, service.OperationJobArgs{OperationID: retryOperation.ID}, nil)
	if err != nil {
		t.Fatalf("retry operation: %v", err)
	}
	if retried.Attempt != 2 || retried.TargetInstallationID == nil || *retried.TargetInstallationID != retryInstallation.ID || retried.RiverJobID == nil || *retried.RiverJobID != *retryOperation.RiverJobID {
		t.Fatalf("retried operation did not preserve its target and create attempt: %#v", retried)
	}
	if !retried.UpdatedAt.After(oldUpdatedAt) {
		t.Fatalf("retry updated_at = %v; want after %v", retried.UpdatedAt, oldUpdatedAt)
	}
	retriedInstallation, err := repository.GetInstallation(ctx, retryInstallation.ID)
	if err != nil || retriedInstallation.State != "preparing" {
		t.Fatalf("retry installation state = %#v, %v; want preparing", retriedInstallation, err)
	}
	installations, err := repository.ListInstallations(ctx, "ffmpeg", "linux", "amd64")
	if err != nil || len(installations) != 2 {
		t.Fatalf("retry installations = %d, %v; want two existing targets", len(installations), err)
	}

	rollbackInstallation := createReadyInstallation(t, ctx, repository, "fpcalc", "linux", "amd64", "1.6.0")
	blockingOperation := &persistence.Operation{ID: uuid.New(), Kind: "install", State: "queued", Stage: "download", InputSnapshot: json.RawMessage(`{"target_identity":"fpcalc:test:1.6.0:linux:amd64"}`), TargetInstallationID: &rollbackInstallation.ID}
	if err := repository.CreateOperation(ctx, blockingOperation); err != nil {
		t.Fatalf("create retry blocker: %v", err)
	}
	failedRetry := &persistence.Operation{ID: uuid.New(), Kind: "install", State: "failed", Stage: "verify", InputSnapshot: json.RawMessage(`{"target_identity":"different-client-value"}`), TargetInstallationID: &rollbackInstallation.ID, SafeError: stringPointer("safe failure"), FinishedAt: &finishedAt}
	if err := repository.CreateOperation(ctx, failedRetry); err != nil {
		t.Fatalf("create failed retry candidate: %v", err)
	}
	if _, err := repository.RetryOperationAndEnqueue(ctx, failedRetry.ID, client, transactionTestArgs{}, nil); err == nil {
		t.Fatal("retry conflicting with an active operation was committed")
	}
	failedAfterRollback, err := repository.GetOperation(ctx, failedRetry.ID)
	if err != nil || failedAfterRollback.State != "failed" || failedAfterRollback.Attempt != 1 || failedAfterRollback.RiverJobID != nil {
		t.Fatalf("rolled-back retry changed operation: %#v, %v", failedAfterRollback, err)
	}
	if err := database.QueryRowContext(ctx, "SELECT count(*) FROM river_job WHERE kind = ?", transactionTestArgs{}.Kind()).Scan(&jobs); err != nil {
		t.Fatalf("count River jobs after retry rollback: %v", err)
	}
	if jobs != 1 {
		t.Fatalf("River jobs after retry rollback = %d, want one transaction-test job", jobs)
	}
	if _, err := client.JobCancel(ctx, *retried.RiverJobID); err != nil {
		t.Fatal(err)
	}

	preparing := &persistence.ToolInstallation{
		ID: uuid.New(), PackageKind: "fpcalc", PlatformGOOS: "linux", PlatformGOARCH: "amd64",
		SourceName: "chromaprint", ReleaseIdentity: "1.7.0", RelativePath: "fpcalc/1.7.0",
		State: "preparing", ArtifactIdentities: json.RawMessage(`[{"name":"chromaprint-fpcalc-1.7.0-linux-x86_64.tar.gz"}]`),
	}
	installOperation := &persistence.Operation{
		ID: uuid.New(), Kind: "install", State: "queued", Stage: "queued",
		InputSnapshot:        json.RawMessage(`{"target_identity":"fpcalc:chromaprint:1.7.0:linux:amd64"}`),
		TargetInstallationID: &preparing.ID,
	}
	if err := repository.CreateInstallationOperationAndEnqueue(ctx, expectedToolsRoot, preparing, installOperation, client, transactionTestArgs{}, nil); err != nil {
		t.Fatalf("atomically create installation, operation, and job: %v", err)
	}
	if _, err := repository.GetInstallation(ctx, preparing.ID); err != nil {
		t.Fatalf("get atomically created installation: %v", err)
	}
	var jobsAfterInstall int
	if err := database.QueryRowContext(ctx, "SELECT count(*) FROM river_job WHERE kind = ?", transactionTestArgs{}.Kind()).Scan(&jobsAfterInstall); err != nil {
		t.Fatal(err)
	}
	if jobsAfterInstall != 2 {
		t.Fatalf("River jobs after install start = %d, want 2", jobsAfterInstall)
	}
	if _, err := client.JobCancel(ctx, *installOperation.RiverJobID); err != nil {
		t.Fatal(err)
	}

	duplicateTarget := *preparing
	duplicateTarget.ID = uuid.New()
	duplicateOperation := &persistence.Operation{
		ID: uuid.New(), Kind: "install", State: "queued", Stage: "queued",
		InputSnapshot: installOperation.InputSnapshot, TargetInstallationID: &duplicateTarget.ID,
	}
	if err := repository.CreateInstallationOperationAndEnqueue(ctx, expectedToolsRoot, &duplicateTarget, duplicateOperation, client, transactionTestArgs{}, nil); err == nil {
		t.Fatal("duplicate installation identity was enqueued")
	}
	var rolledBackInstallRows int
	if err := database.QueryRowContext(ctx, "SELECT count(*) FROM tool_installation WHERE id = ?", duplicateTarget.ID).Scan(&rolledBackInstallRows); err != nil {
		t.Fatal(err)
	}
	if rolledBackInstallRows != 0 {
		t.Fatalf("duplicate installation rows = %d, want 0", rolledBackInstallRows)
	}
	if err := database.QueryRowContext(ctx, "SELECT count(*) FROM river_job WHERE kind = ?", transactionTestArgs{}.Kind()).Scan(&jobsAfterInstall); err != nil {
		t.Fatal(err)
	}
	if jobsAfterInstall != 2 {
		t.Fatalf("River job persisted after failed install creation: %d", jobsAfterInstall)
	}

	_, err = database.ExecContext(ctx, "INSERT INTO operation (id, kind, state, stage, input_snapshot) VALUES (?, 'install', 'failed', 'download', '{}'::jsonb)", uuid.New())
	if err == nil {
		t.Fatal("failed operation without safe error was accepted")
	}
}

func stringPointer(value string) *string { return &value }
