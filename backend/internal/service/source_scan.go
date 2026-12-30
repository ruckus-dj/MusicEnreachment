package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

const (
	// SourceScanStageQueued is the stage of a scan operation that was created but
	// whose worker has not started.
	SourceScanStageQueued = "queued"
	// SourceScanStageTraversing is the stage of a scan reading the source tree.
	SourceScanStageTraversing = "traversing"
	// SourceScanStageApplying is the stage of a scan finalizing its verified
	// enumeration.
	SourceScanStageApplying = "applying"

	sourceScanCandidateBatchSize = 500
)

const SourceScanDirectoryUnavailableReason = persistence.SourceEnumerationRootUnavailableReason

// SourceScanRepository is the persistence contract needed to stage a
// stat-only enumeration. Confirmed changes revoke live source identities;
// applying inventory facts remains a separate transactional step.
type SourceScanRepository interface {
	GetSourceRoot(context.Context, uuid.UUID) (*persistence.SourceRoot, error)
	ListSourceScanIdentityTargets(context.Context, persistence.SourceScanIdentityFence) ([]persistence.SourceScanIdentityTarget, error)
	ObserveChangedSourceFile(context.Context, persistence.SourceChangedFileObservation) error
	DeleteSourceScanCandidatesForRootDelivery(context.Context, uuid.UUID, uuid.UUID, string, int, int64) error
	AppendSourceScanCandidatesForDelivery(context.Context, uuid.UUID, int, int64, []persistence.SourceScanCandidateInput) error
}

// SourceScanRequest names one scan: the durable operation that owns the stored
// candidates, and the root the scan reads.
type SourceScanRequest struct {
	OperationID            uuid.UUID
	RootID                 uuid.UUID
	ExpectedConfiguredPath string
	ExpectedAttempt        int
	ExpectedJobID          int64
}

// SourceScan reads a registered source root and stages stat-only candidates.
// The source files belong to the operator; enumeration only reads them.
type SourceScan struct {
	repository SourceScanRepository
	opener     sourcefs.Opener
}

func NewSourceScan(repository SourceScanRepository) *SourceScan {
	return &SourceScan{repository: repository, opener: sourcefs.NewOpener()}
}

// EnumerateObserved prepares stat-only candidates and returns unreadable scopes
// so the worker can reject an incomplete inventory transactionally. The
// optional observer sees each scope's cause without putting raw errors in the
// inventory apply.
func (s *SourceScan) EnumerateObserved(
	ctx context.Context, request SourceScanRequest, onUnreadable func(SourceEnumerationScope, error),
) ([]SourceEnumerationScope, error) {
	if request.ExpectedAttempt <= 0 || request.ExpectedJobID <= 0 {
		return nil, fmt.Errorf("enumerate source root: delivery identity is required")
	}
	root, err := s.repository.GetSourceRoot(ctx, request.RootID)
	if err != nil {
		return nil, fmt.Errorf("enumerate source root: %w", err)
	}
	if request.ExpectedConfiguredPath != "" && request.ExpectedConfiguredPath != root.ConfiguredPath {
		deliverydiagnostic.ReportInputDifference(ctx, "configured_path", true, root.ConfiguredPath != "", true)
		return nil, deliverydiagnostic.WithFacts(fmt.Errorf("enumerate source root: its configured path changed"), sourceScanInputsChangedFacts())
	}
	if err := sourcefs.ValidateRootPathSupport(root.ConfiguredPath); err != nil {
		return nil, fmt.Errorf("enumerate source root: %w", err)
	}
	fence := persistence.SourceScanIdentityFence{
		OperationID: request.OperationID, RootID: root.ID, ExpectedAttempt: request.ExpectedAttempt,
		ExpectedJobID: request.ExpectedJobID, ExpectedConfiguredPath: root.ConfiguredPath,
	}
	identityTargets, err := s.repository.ListSourceScanIdentityTargets(ctx, fence)
	if err != nil {
		return nil, fmt.Errorf("enumerate source root: load inventory identities: %w", err)
	}
	targetsByPath := make(map[string]persistence.SourceScanIdentityTarget, len(identityTargets))
	for _, target := range identityTargets {
		targetsByPath[target.RelativePath] = target
	}
	if err := s.repository.DeleteSourceScanCandidatesForRootDelivery(ctx, request.OperationID, root.ID, root.ConfiguredPath, request.ExpectedAttempt, request.ExpectedJobID); err != nil {
		return nil, fmt.Errorf("enumerate source root: clear earlier candidates: %w", err)
	}
	candidates := make([]persistence.SourceScanCandidateInput, 0)
	seen := make(map[string]bool, len(identityTargets))
	scopes, err := enumerateSourceTree(ctx, s.opener, root.ConfiguredPath, onUnreadable, func(entry SourceWalkEntry) error {
		relativePath := filepath.ToSlash(entry.RelativePath)
		if target, known := targetsByPath[relativePath]; known {
			seen[relativePath] = true
			if !fileversion.Same(target.SizeBytes, target.Mtime, entry.SizeBytes, entry.Mtime) {
				if err := sourceScanConfirmNamespace(ctx, s.opener, root.ConfiguredPath, []SourceWalkEntry{entry}); err != nil {
					return err
				}
				if err := s.repository.ObserveChangedSourceFile(ctx, persistence.SourceChangedFileObservation{
					Fence: fence, Target: target, SizeBytes: entry.SizeBytes, Mtime: entry.Mtime,
				}); err != nil {
					return fmt.Errorf("observe changed source file: %w", err)
				}
			}
		}
		candidates = append(candidates, persistence.SourceScanCandidateInput{
			RelativePath: relativePath, SizeBytes: entry.SizeBytes, Mtime: entry.Mtime,
		})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("enumerate source root: %w", err)
	}
	var missing []string
	for _, target := range identityTargets {
		if !seen[target.RelativePath] && !sourceEnumerationCandidateUnreadable(target.RelativePath, scopes) {
			missing = append(missing, target.RelativePath)
		}
	}
	if err := s.confirmMissingTargets(ctx, root.ConfiguredPath, missing); err != nil {
		return nil, fmt.Errorf("confirm missing source paths: %w", err)
	}
	filteredCandidates := candidates[:0]
	for _, candidate := range candidates {
		if !sourceEnumerationCandidateUnreadable(candidate.RelativePath, scopes) {
			filteredCandidates = append(filteredCandidates, candidate)
		}
	}
	candidates = filteredCandidates
	for start := 0; start < len(candidates); start += sourceScanCandidateBatchSize {
		end := min(start+sourceScanCandidateBatchSize, len(candidates))
		if err := s.repository.AppendSourceScanCandidatesForDelivery(ctx, request.OperationID, request.ExpectedAttempt, request.ExpectedJobID, candidates[start:end]); err != nil {
			return nil, fmt.Errorf("enumerate source root: persist candidates: %w", err)
		}
	}
	return scopes, nil
}

func sourceEnumerationCandidateUnreadable(path string, scopes []SourceEnumerationScope) bool {
	for _, scope := range scopes {
		if scope.Kind == "root" || path == scope.RelativePath ||
			(scope.Kind == "subtree" && strings.HasPrefix(path, scope.RelativePath+"/")) {
			return true
		}
	}
	return false
}

// sourceScanConfirmNamespace checks the observations through a fresh no-follow
// traversal from the configured root, not through the enumerator's old handles.
func sourceScanConfirmNamespace(ctx context.Context, opener sourcefs.Opener, rootPath string, observed []SourceWalkEntry) error {
	current, err := opener.OpenRoot(ctx, rootPath)
	if err != nil {
		return fmt.Errorf("open current source root namespace: %w", err)
	}
	defer func() { _ = current.Close() }()
	for _, entry := range observed {
		file, err := sourcefs.OpenRegularAt(ctx, current, filepath.ToSlash(entry.RelativePath))
		if err != nil {
			return fmt.Errorf("open observed source file in current namespace: %w", err)
		}
		info, statErr := file.Stat(ctx)
		if err := errors.Join(statErr, file.Close()); err != nil {
			return fmt.Errorf("stat observed source file in current namespace: %w", err)
		}
		version := fileversion.Stamp{SizeBytes: entry.SizeBytes, MTime: entry.Mtime}
		if !version.Matches(info) {
			if _, valid := fileversion.Observe(info); !valid || !version.Valid() {
				return deliverydiagnostic.WithFacts(fmt.Errorf("source file version changed while it was being scanned"),
					deliverydiagnostic.Facts{Reason: deliverydiagnostic.ReasonFileVersionUnavailable, NextStep: deliverydiagnostic.NextCheckInputs})
			}
			deliverydiagnostic.ReportInputDifference(ctx, "source_version", true, true, true)
			return deliverydiagnostic.WithFacts(fmt.Errorf("source file version changed while it was being scanned"), sourceScanInputsChangedFacts())
		}
	}
	return nil
}

// A stale enumeration must not turn a file that is still present in the
// configured namespace into a deletion from the existing inventory.
func (s *SourceScan) confirmMissingTargets(ctx context.Context, rootPath string, missing []string) error {
	if len(missing) == 0 {
		return nil
	}
	current, err := s.opener.OpenRoot(ctx, rootPath)
	if err != nil {
		return err
	}
	defer func() { _ = current.Close() }()
	for _, name := range missing {
		file, err := sourcefs.OpenRegularAt(ctx, current, name)
		switch {
		case errors.Is(err, fs.ErrNotExist), errors.Is(err, sourcefs.ErrLink),
			errors.Is(err, sourcefs.ErrNotDirectory), errors.Is(err, sourcefs.ErrNotRegular):
			continue
		case err != nil:
			return err
		}
		// Sidecars remain outside the approved inventory, even if an old
		// regular media file at this path was replaced by one.
		sidecar := strings.HasPrefix(filepath.Base(name), "._") && isAppleDoubleSourceFile(ctx, file)
		if err := file.Close(); err != nil {
			return err
		}
		if !sidecar {
			// A filesystem lookup may also match a differently spelled path.
			// Only names actually listed in the tree are inventory paths.
			exact, err := s.confirmExactPath(ctx, rootPath, name)
			if err != nil {
				return err
			}
			if exact {
				deliverydiagnostic.ReportInputDifference(ctx, "source_file", false, true, true)
				return deliverydiagnostic.WithFacts(fmt.Errorf("a missing source path reappeared during the scan"), sourceScanInputsChangedFacts())
			}
		}
	}
	return nil
}

func (s *SourceScan) confirmExactPath(ctx context.Context, rootPath, name string) (bool, error) {
	root, err := s.opener.OpenRoot(ctx, rootPath)
	if err != nil {
		return false, err
	}
	defer func() { _ = root.Close() }()
	return sourceScanListsExactPath(ctx, root, strings.Split(name, "/"))
}

func sourceScanListsExactPath(ctx context.Context, dir sourcefs.Directory, components []string) (bool, error) {
	for {
		entries, err := dir.ReadDir(ctx, sourceWalkReadBatch)
		if err != nil && !errors.Is(err, io.EOF) {
			return false, err
		}
		for _, entry := range entries {
			if entry.Name != components[0] {
				continue
			}
			if len(components) == 1 {
				return true, nil
			}
			child, err := dir.OpenDir(ctx, entry.Name)
			if err != nil {
				return false, err
			}
			defer func() { _ = child.Close() }()
			return sourceScanListsExactPath(ctx, child, components[1:])
		}
		if err != nil || len(entries) == 0 {
			return false, nil
		}
	}
}

func sourceScanInputsChangedFacts() deliverydiagnostic.Facts {
	return deliverydiagnostic.Facts{
		Reason: "inputs_changed", RetryCondition: deliverydiagnostic.RetryInputsRefreshed, NextStep: deliverydiagnostic.NextCheckInputs,
	}
}
