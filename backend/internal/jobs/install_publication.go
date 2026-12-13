package jobs

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/filedecision"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/service"
)

var errInstallConflict = errors.New("installation target changed after preflight")

type installPublicationFile struct {
	Name     string         `json:"name"`
	SHA256   string         `json:"sha256"`
	File     *toolFileStamp `json:"file"`
	Original *toolFileStamp `json:"original,omitempty"`
	Linking  bool           `json:"linking,omitempty"`
	Linked   bool           `json:"linked,omitempty"`
	Restored bool           `json:"restored,omitempty"`
}

type installPublication struct {
	OperationID    uuid.UUID                `json:"operation_id"`
	InstallationID uuid.UUID                `json:"installation_id"`
	Root           string                   `json:"root"`
	PackageKind    tools.PackageKind        `json:"package_kind"`
	Release        string                   `json:"release"`
	Confirmed      []string                 `json:"confirmed"`
	Files          []installPublicationFile `json:"files"`
	Mode           string                   `json:"mode,omitempty"`
}

func installPublicationPath(staging string) string {
	return filepath.Join(staging, "publication.json")
}

func installCandidate(staging string, relative string, name string) string {
	return filepath.Join(staging, "candidate", relative, name)
}

func installTarget(root string, relative string, name string) string {
	return filepath.Join(root, relative, name)
}

func installBackup(staging string, name string) string {
	return filepath.Join(staging, "backups", name)
}

func refuseUnjournaledInstallBackups(staging string) error {
	entries, err := os.ReadDir(filepath.Join(staging, "backups"))
	if err == nil {
		if len(entries) > 0 {
			return filedecision.WithKind(
				errors.New("installation backups exist without ownership journal"),
				filedecision.RecoveryRequired,
			)
		}
		return nil
	}
	if !os.IsNotExist(err) {
		return fmt.Errorf("inspect unjournaled installation backups: %w", err)
	}
	return nil
}

func sameInstallPaths(first, second []string) bool {
	if len(first) != len(second) {
		return false
	}
	for index := range first {
		if first[index] != second[index] {
			return false
		}
	}
	return true
}

func loadInstallPublication(staging string, operation *persistence.Operation, installation *persistence.ToolInstallation, snapshot service.InstallInputSnapshot, root, goos string) (*installPublication, error) {
	path := installPublicationPath(staging)
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect installation publication: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() > 16<<10 {
		return nil, fmt.Errorf("%w: installation publication has an invalid file type or size", errInvalidInstallPublicationEvidence)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read installation publication: %w", err)
	}
	var publication installPublication
	if err := json.Unmarshal(raw, &publication); err != nil {
		return nil, fmt.Errorf("%w: decode installation publication: %w", errInvalidInstallPublicationEvidence, err)
	}
	expected := tools.ExpectedExecutables(snapshot.PackageKind, goos)
	relative, err := tools.ManagedRelativePath(snapshot.PackageKind, snapshot.ReleaseIdentity)
	if err != nil {
		return nil, err
	}
	if publication.OperationID != operation.ID || publication.InstallationID != installation.ID ||
		publication.Root != root || publication.PackageKind != snapshot.PackageKind ||
		publication.Release != snapshot.ReleaseIdentity ||
		(publication.Mode != "" && publication.Mode != "rollback") || len(publication.Files) != len(expected) {
		return nil, fmt.Errorf("%w: installation publication identity changed", errInvalidInstallPublicationEvidence)
	}
	confirmed := append([]string(nil), snapshot.ConfirmedConflicts...)
	sort.Strings(confirmed)
	if !sameInstallPaths(publication.Confirmed, confirmed) {
		return nil, fmt.Errorf("%w: installation publication conflicts changed", errInvalidInstallPublicationEvidence)
	}
	for index, name := range expected {
		file := publication.Files[index]
		target := installTarget(root, relative, name)
		confirmedIndex := sort.SearchStrings(confirmed, target)
		isConfirmed := confirmedIndex < len(confirmed) && confirmed[confirmedIndex] == target
		if file.Name != name || len(file.SHA256) != 64 || file.File == nil || file.File.Type != 0 ||
			(file.Original != nil) != isConfirmed || (file.Linked && !file.Linking) ||
			(file.Restored && file.Original == nil) {
			return nil, fmt.Errorf("%w: installation publication executable identity changed", errInvalidInstallPublicationEvidence)
		}
		if _, err := hex.DecodeString(file.SHA256); err != nil {
			return nil, fmt.Errorf("%w: installation publication executable digest is invalid", errInvalidInstallPublicationEvidence)
		}
	}
	return &publication, nil
}

func saveInstallPublication(staging string, publication *installPublication) error {
	raw, err := json.Marshal(publication)
	if err != nil {
		return fmt.Errorf("encode installation publication: %w", err)
	}
	file, err := os.CreateTemp(staging, ".publication-")
	if err != nil {
		return fmt.Errorf("create installation publication: %w", err)
	}
	defer func() { _ = os.Remove(file.Name()) }()
	if _, err := file.Write(raw); err != nil {
		_ = file.Close()
		return fmt.Errorf("write installation publication: %w", err)
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return fmt.Errorf("sync installation publication: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close installation publication: %w", err)
	}
	if err := os.Rename(file.Name(), installPublicationPath(staging)); err != nil {
		return fmt.Errorf("publish installation journal: %w", err)
	}
	return nil
}

func prepareInstallPublication(staging string, operation *persistence.Operation, installation *persistence.ToolInstallation, snapshot service.InstallInputSnapshot, root, goos string) (*installPublication, error) {
	preflight, err := tools.PreflightTargets(root, snapshot.PackageKind, snapshot.ReleaseIdentity, goos, map[string]struct{}{})
	if err != nil {
		return nil, err
	}
	confirmed := append([]string(nil), snapshot.ConfirmedConflicts...)
	sort.Strings(confirmed)
	sort.Strings(preflight.Conflicts)
	if !sameInstallPaths(preflight.Conflicts, confirmed) {
		return nil, errInstallConflict
	}
	relative, err := tools.ManagedRelativePath(snapshot.PackageKind, snapshot.ReleaseIdentity)
	if err != nil {
		return nil, err
	}
	publication := &installPublication{
		OperationID: operation.ID, InstallationID: installation.ID,
		Root: root, PackageKind: snapshot.PackageKind, Release: snapshot.ReleaseIdentity,
		Confirmed: confirmed, Files: make([]installPublicationFile, 0, len(preflight.Targets)),
	}
	for _, name := range tools.ExpectedExecutables(snapshot.PackageKind, goos) {
		candidate := installCandidate(staging, relative, name)
		info, err := inspectToolFile(staging, candidate, false)
		if err != nil {
			return nil, err
		}
		stamp := observeToolFile(info)
		digest, err := tools.SHA256File(candidate)
		if err != nil {
			return nil, fmt.Errorf("hash verified executable: %w", err)
		}
		target := installTarget(root, relative, name)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return nil, fmt.Errorf("prepare executable destination: %w", err)
		}
		record := installPublicationFile{Name: name, SHA256: digest, File: &stamp}
		if index := sort.SearchStrings(confirmed, target); index < len(confirmed) && confirmed[index] == target {
			info, err := inspectToolFile(root, target, true)
			if err != nil {
				return nil, err
			}
			original := observeToolFile(info)
			record.Original = &original
		}
		publication.Files = append(publication.Files, record)
	}
	if err := saveInstallPublication(staging, publication); err != nil {
		return nil, err
	}
	return publication, nil
}

func (worker *InstallationWorker) resumeInstallPublication(ctx context.Context, operation *persistence.Operation, installation *persistence.ToolInstallation, snapshot service.InstallInputSnapshot, root, staging string, publication *installPublication) error {
	if publication.Mode == "rollback" {
		return worker.rollbackInstallPublication(ctx, operation, installation, root, staging, publication)
	}
	if err := worker.publishInstallFiles(ctx, staging, publication); err != nil {
		if ctx.Err() != nil || !errors.Is(err, errInstallConflict) {
			return err
		}
		publication.Mode = "rollback"
		if journalErr := saveInstallPublication(staging, publication); journalErr != nil {
			return journalErr
		}
		cause := deliverydiagnostic.WithFacts(err, deliverydiagnostic.Facts{
			Reason: "inputs_changed", RetryCondition: deliverydiagnostic.RetryInputsRefreshed, NextStep: deliverydiagnostic.NextCheckInputs,
		})
		return worker.rollbackInstallPublicationForFailure(ctx, operation, installation, root, staging, publication, cause)
	}
	verified, err := worker.lifecycle.VerifyInstallationVerified(ctx, root, installation.RelativePath, snapshot.PackageKind, snapshot.ReleaseIdentity, worker.platform.GOOS)
	if err != nil {
		if ctx.Err() != nil {
			return err
		}
		publication.Mode = "rollback"
		if journalErr := saveInstallPublication(staging, publication); journalErr != nil {
			return journalErr
		}
		return worker.rollbackInstallPublicationForFailure(ctx, operation, installation, root, staging, publication, err)
	}
	if err := worker.operations.RunningForDelivery(ctx, operation, "files_materialized"); err != nil {
		return err
	}
	verifiedAt := time.Now().UTC()
	installation.VerifiedAt = &verifiedAt
	return worker.finish(ctx, operation, installation, root, snapshot, verified)
}

func (worker *InstallationWorker) publishInstallFiles(ctx context.Context, staging string, publication *installPublication) error {
	relative, err := tools.ManagedRelativePath(publication.PackageKind, publication.Release)
	if err != nil {
		return err
	}
	for index := range publication.Files {
		file := &publication.Files[index]
		if err := ctx.Err(); err != nil {
			return err
		}
		target := installTarget(publication.Root, relative, file.Name)
		backup := installBackup(staging, file.Name)
		targetInfo, targetErr := inspectToolFile(publication.Root, target, true)
		if targetErr != nil && !os.IsNotExist(targetErr) {
			return targetErr
		}
		if file.Linking && file.File.matches(targetInfo) {
			if !file.Linked {
				return fmt.Errorf("%w: %w", errInstallConflict, ambiguousToolTarget(target))
			}
			if file.Original != nil {
				info, err := inspectToolFile(staging, backup, true)
				if err != nil || !file.Original.matches(info) {
					return fmt.Errorf("%w: confirmed original backup changed", errInstallConflict)
				}
			}
			if err := tools.VerifySHA256(target, file.SHA256); err != nil {
				return fmt.Errorf("%w: published executable failed integrity verification: %v", errInstallConflict, err)
			}
			continue
		}
		candidate := installCandidate(staging, relative, file.Name)
		info, err := inspectToolFile(staging, candidate, false)
		if err != nil {
			return err
		}
		if !file.File.matches(info) {
			return fmt.Errorf("%w: verified executable metadata changed", errInstallConflict)
		}
		if err := tools.VerifySHA256(candidate, file.SHA256); err != nil {
			return fmt.Errorf("verified executable changed during publication: %w", err)
		}
		if file.Original != nil {
			if err := stageToolConflict(staging, target, backup, targetInfo, file.Original, file.Linking); err != nil {
				return fmt.Errorf("%w: %v", errInstallConflict, err)
			}
		} else if targetErr == nil {
			return fmt.Errorf("%w: unknown executable exists", errInstallConflict)
		}
		if !file.Linking || file.Linked {
			file.Linking, file.Linked = true, false
			if err := saveInstallPublication(staging, publication); err != nil {
				return err
			}
		}
		if err := os.Link(candidate, target); err != nil {
			if os.IsExist(err) {
				return fmt.Errorf("%w: executable appeared during publication", errInstallConflict)
			}
			return fmt.Errorf("%w: cannot link verified executable: %v", errInstallConflict, err)
		}
		published, err := inspectToolFile(publication.Root, target, false)
		if err != nil {
			return fmt.Errorf("inspect newly published executable: %w", err)
		}
		if !file.File.matches(published) {
			return fmt.Errorf("%w: published executable metadata changed", errInstallConflict)
		}
		file.Linked = true
		if err := saveInstallPublication(staging, publication); err != nil {
			return err
		}
	}
	return nil
}

func (worker *InstallationWorker) rollbackInstallPublication(ctx context.Context, operation *persistence.Operation, installation *persistence.ToolInstallation, root, staging string, publication *installPublication) error {
	return worker.rollbackInstallPublicationForFailure(ctx, operation, installation, root, staging, publication, nil)
}

func (worker *InstallationWorker) rollbackInstallPublicationForFailure(ctx context.Context, operation *persistence.Operation, installation *persistence.ToolInstallation, root, staging string, publication *installPublication, cause error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := worker.operations.RunningForDelivery(ctx, operation, "materialize"); err != nil {
		return err
	}
	if err := worker.rollbackInstallFiles(ctx, root, staging, publication); err != nil {
		return filedecision.WithKind(err, filedecision.RecoveryRequired)
	}
	if operation.RiverJobID == nil || operation.TargetInstallationID == nil || *operation.TargetInstallationID != installation.ID {
		return fmt.Errorf("rollback installation publication: delivery identity is unavailable")
	}
	facts := toolOperationFailureFacts(cause, deliverydiagnostic.ActionInstallTool, deliverydiagnostic.StageInstallingTool)
	changed, err := worker.failInstallationDelivery(ctx, operation, installation, "materialize", safeInstallationError("materialize"), facts)
	if err != nil {
		return err
	}
	if changed {
		worker.operations.Notify(operation.ID)
		installation.State = "failed"
	}
	return nil
}

// rollbackInstallFiles only restores backups into empty destinations. It
// deliberately makes no operation state transition so recovery and queued retry
// staging retirement can use it safely.
func (worker *InstallationWorker) rollbackInstallFiles(ctx context.Context, root, staging string, publication *installPublication) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	relative, err := tools.ManagedRelativePath(publication.PackageKind, publication.Release)
	if err != nil {
		return err
	}
	for index := len(publication.Files) - 1; index >= 0; index-- {
		file := &publication.Files[index]
		target := installTarget(root, relative, file.Name)
		backup := installBackup(staging, file.Name)
		backupInfo, backupErr := inspectToolFile(staging, backup, true)
		if backupErr == nil && !file.Original.matches(backupInfo) {
			return fmt.Errorf("confirmed installation backup changed")
		}
		if backupErr != nil && !os.IsNotExist(backupErr) {
			return backupErr
		}
		if backupInfo == nil && file.Original != nil && file.Linking && !file.Restored {
			return fmt.Errorf("confirmed installation backup %q is missing; recover the backup before retrying", backup)
		}
		if targetInfo, err := inspectToolFile(root, target, true); err == nil {
			if !file.Restored || !file.Original.matches(targetInfo) {
				if (file.Linking && file.File.matches(targetInfo)) || backupInfo != nil {
					return ambiguousToolTarget(target)
				}
				continue
			}
		} else if !os.IsNotExist(err) {
			return err
		} else if backupInfo != nil {
			if err := os.Link(backup, target); err != nil {
				if os.IsExist(err) {
					return ambiguousToolTarget(target)
				}
				return err
			}
			file.Restored = true
			if err := saveInstallPublication(staging, publication); err != nil {
				return err
			}
		}
		// Once restoration is journaled, consume only the private backup.
		// Terminal cleanup must not remove the journal ahead of a live backup.
		if backupInfo != nil {
			if err := os.Remove(backup); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
	}
	return nil
}
