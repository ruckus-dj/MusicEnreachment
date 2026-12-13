package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

type sourceAnalysisPendingRepository interface {
	ListPendingSourceAnalysisRoots(context.Context) ([]persistence.SourceRoot, error)
	ListPendingSourceAnalysisWork(context.Context, uuid.UUID) ([]persistence.SourceAnalysisPendingWork, error)
	ReadPendingSourceAnalysisWorkBatch(context.Context, uuid.UUID, []uuid.UUID) ([]persistence.SourceAnalysisPendingWork, error)
	FailPendingSourceAnalysisStep(context.Context, uuid.UUID, uuid.UUID, persistence.SourceStepName, string) (bool, error)
}

type sourceAnalysisPendingCacheRepository interface {
	SourceAnalysisCacheLookup
	ReusePendingSourceAnalysisCache(
		context.Context, uuid.UUID, uuid.UUID, persistence.SourceStepName, uuid.UUID, string, settings.Platform,
	) (bool, error)
}

// sourceAnalysisPendingBatchRepository is the optional batch counterpart of the
// single-operation admission path. Repositories and River clients that do not
// implement it keep the per-work fallback.
type sourceAnalysisPendingBatchRepository interface {
	CreateNormalizedSourceAnalysisOperationsAndEnqueue(context.Context, []*persistence.Operation, persistence.RiverBatchInserter) ([]*persistence.Operation, error)
}

// AdmitPending admits current, unreserved pending work for one source root.
// Admission rechecks the exact version, including work reserved after this
// snapshot or a scan that started in the meantime.
func (s *SourceAnalysisOperations) AdmitPending(ctx context.Context, rootID uuid.UUID) (*persistence.Operation, error) {
	if rootID == uuid.Nil {
		return nil, fmt.Errorf("admit pending source analysis: source root is required")
	}
	repository, ok := s.repository.(sourceAnalysisPendingRepository)
	if !ok {
		return nil, fmt.Errorf("admit pending source analysis: pending-work repository is unavailable")
	}
	var firstOperation *persistence.Operation
	works, err := repository.ListPendingSourceAnalysisWork(ctx, rootID)
	if err != nil {
		return nil, fmt.Errorf("admit pending source analysis: %w", err)
	}
	if len(works) == 0 {
		return nil, nil
	}
	if err := s.ready(ctx); err != nil {
		return nil, err
	}
	root := works[0].Root
	if root.Stale() || root.InventoryPath == nil || *root.InventoryPath != root.ConfiguredPath {
		return nil, nil
	}
	// Snapshot source identities once; siblings created after this point are left
	// for the next wake or periodic dispatch.
	current := currentPendingSourceAnalysisCohorts(ctx, works)
	if len(current) == 0 {
		return nil, nil
	}
	ordinary, retained, malformed := separateRetainedSourceAnalysisSteps(current)
	for _, pending := range malformed {
		applied, failErr := repository.FailPendingSourceAnalysisStep(ctx, rootID, pending.Pending.Work.ID, persistence.SourceStepName(pending.Step.Step), "The retained analysis request is invalid; retry this step manually.")
		if failErr != nil {
			if errors.Is(failErr, persistence.ErrToolsRootMoveActive) {
				return nil, nil
			}
			return nil, fmt.Errorf("record invalid retained source analysis input: %w", failErr)
		}
		_ = applied
	}
	// Try cache reuse before failing any retained steps for unavailable tools.
	// Fingerprints need no tool; probes need the currently active version.
	owners := make(map[uuid.UUID]struct{})
	cacheCandidates := make(map[persistence.SourceStepName][]persistence.SourceAnalysisPendingWork)
	for _, intent := range retained {
		if owner := retainedRecoveryOwner(intent); owner != uuid.Nil {
			owners[owner] = struct{}{}
		}
		if *intent.Snapshot.RerunTarget {
			continue
		}
		step := persistence.SourceStepName(intent.Step.Step)
		if step == persistence.SourceStepFingerprint || step == persistence.SourceStepProbe {
			cacheCandidates[step] = append(cacheCandidates[step], intent.Pending)
		}
	}
	if candidates := cacheCandidates[persistence.SourceStepFingerprint]; len(candidates) != 0 {
		if _, err := s.reusePendingCache(ctx, candidates, persistence.SourceStepFingerprint, ""); err != nil {
			return nil, err
		}
	}
	var deferredRetainedProbes map[uuid.UUID]bool
	if candidates := cacheCandidates[persistence.SourceStepProbe]; len(candidates) != 0 {
		selections, err := s.selectedTools(ctx, persistence.SourceStepProbe)
		if err != nil && !errors.Is(err, ErrSourceAnalysisToolUnavailable) {
			return nil, err
		}
		if err == nil {
			deferredRetainedProbes, err = s.reusePendingCache(ctx, candidates, persistence.SourceStepProbe, selections[0].VersionBanner)
			if err != nil {
				return nil, err
			}
		}
	}
	retainedIDs := uniquePendingWorkIDs(retained)
	latest, err := repository.ReadPendingSourceAnalysisWorkBatch(ctx, rootID, retainedIDs)
	if err != nil {
		return nil, fmt.Errorf("reread retained pending source analysis: %w", err)
	}
	_, latestRetained, _ := separateRetainedSourceAnalysisSteps(latest)
	// Index the fresh retained tuples once by durable owner so every owner group
	// is checked in a single linear pass instead of rescanning per owner.
	recoveryGroups := make(map[uuid.UUID][]retainedSourceAnalysisIntent)
	indexed := make(map[string]struct{})
	for _, intent := range latestRetained {
		if intent.Step.Step == string(persistence.SourceStepProbe) && deferredRetainedProbes[intent.Pending.Work.ID] {
			continue
		}
		owner := retainedRecoveryOwner(intent)
		if owner == uuid.Nil {
			continue
		}
		key := intent.Pending.Work.ID.String() + ":" + intent.Step.Step
		if _, exists := indexed[key]; exists {
			continue
		}
		indexed[key] = struct{}{}
		recoveryGroups[owner] = append(recoveryGroups[owner], intent)
	}
	for owner := range owners {
		for _, intent := range recoveryGroups[owner] {
			if *intent.Snapshot.CacheOnlyReuse || intent.Step.Step == string(persistence.SourceStepSHA256) {
				continue
			}
			available, checkErr := s.retainedToolAvailable(ctx, persistence.SourceStepName(intent.Step.Step))
			if checkErr != nil {
				return nil, checkErr
			}
			if !available {
				if _, failErr := repository.FailPendingSourceAnalysisStep(ctx, rootID, intent.Pending.Work.ID, persistence.SourceStepName(intent.Step.Step), "The retained analysis tool is unavailable; retry this step manually."); failErr != nil {
					if errors.Is(failErr, persistence.ErrToolsRootMoveActive) {
						return firstOperation, nil
					}
					return nil, fmt.Errorf("record unavailable retained analysis tool: %w", failErr)
				}
			}
		}
	}
	for _, intent := range latestRetained {
		if intent.Step.Step == string(persistence.SourceStepProbe) && deferredRetainedProbes[intent.Pending.Work.ID] {
			continue
		}
		if retainedRecoveryOwner(intent) != uuid.Nil || *intent.Snapshot.CacheOnlyReuse || intent.Step.Step == string(persistence.SourceStepSHA256) {
			continue
		}
		available, checkErr := s.retainedToolAvailable(ctx, persistence.SourceStepName(intent.Step.Step))
		if checkErr != nil {
			return nil, checkErr
		}
		if !available {
			if _, failErr := repository.FailPendingSourceAnalysisStep(ctx, rootID, intent.Pending.Work.ID, persistence.SourceStepName(intent.Step.Step), "The retained analysis tool is unavailable; retry this step manually."); failErr != nil {
				if errors.Is(failErr, persistence.ErrToolsRootMoveActive) {
					return firstOperation, nil
				}
				return nil, fmt.Errorf("record unavailable retained analysis tool: %w", failErr)
			}
		}
	}
	// Refresh identities after cache/prerequisite updates and admit retained steps
	// independently, without importing historical owner configuration.
	latest, err = repository.ReadPendingSourceAnalysisWorkBatch(ctx, rootID, retainedIDs)
	if err != nil {
		return nil, fmt.Errorf("reread retained pending source analysis: %w", err)
	}
	latestByID := pendingWorkMap(latest)
	for _, intent := range retained {
		if intent.Step.Step == string(persistence.SourceStepProbe) && deferredRetainedProbes[intent.Pending.Work.ID] {
			continue
		}
		fresh, exists := latestByID[intent.Pending.Work.ID]
		if !exists || !hasPendingStep(fresh, intent.Step.Step) {
			continue
		}
		// Revalidate the exact current work identity and file at the admission
		// boundary, same as ordinary work: the retained snapshot may predate a
		// long cache preflight or a scan that replaced this work version. Stale
		// work stays out of the queue until inventory/dispatch re-admits it.
		if fresh.Work.SHA256Enabled != intent.Pending.Work.SHA256Enabled || !samePendingSourceIdentity(intent.Pending, fresh) || !pendingSourceFileCurrent(ctx, fresh) {
			continue
		}
		operation, enqueueErr := s.enqueueFromSnapshot(ctx, intent.Snapshot, intent.Step.Step, *intent.Snapshot.RerunTarget, fresh.Root.ID, fresh.Location.ID)
		if errors.Is(enqueueErr, ErrSourceAnalysisMoveActive) {
			return firstOperation, nil
		}
		// Busy is work-specific: another retained step of this same work already
		// holds admission. Skip only this tuple and keep admitting independent
		// works and ordinary steps.
		if errors.Is(enqueueErr, ErrSourceAnalysisBusy) {
			continue
		}
		if enqueueErr != nil {
			return firstOperation, enqueueErr
		}
		if operation != nil && firstOperation == nil {
			firstOperation = operation
		}
	}
	// Run ordinary prerequisites and cache checks once per SHA-policy cohort.
	for _, cohort := range [][]persistence.SourceAnalysisPendingWork{filterPendingPolicy(ordinary, false), filterPendingPolicy(ordinary, true)} {
		if len(cohort) == 0 {
			continue
		}
		steps := pendingSteps(cohort)
		selections := make(map[persistence.SourceStepName][]persistence.SourceAnalysisToolSelection)
		var deferredProbes map[uuid.UUID]bool
		for _, step := range []persistence.SourceStepName{persistence.SourceStepProbe, persistence.SourceStepFingerprint} {
			if !steps[step] {
				continue
			}
			selection, selectErr := s.selectedTools(ctx, step)
			if selectErr == nil {
				selections[step] = selection
				deferred, cacheErr := s.reusePendingCache(ctx, cohort, step, selection[0].VersionBanner)
				if cacheErr != nil {
					return firstOperation, cacheErr
				}
				if step == persistence.SourceStepProbe {
					deferredProbes = deferred
				}
				continue
			}
			if !errors.Is(selectErr, ErrSourceAnalysisToolUnavailable) {
				return firstOperation, selectErr
			}
			for _, pending := range cohort {
				for _, row := range pending.Steps {
					if row.Step == string(step) {
						if _, failErr := repository.FailPendingSourceAnalysisStep(ctx, rootID, pending.Work.ID, step, "The selected analysis tool is unavailable."); failErr != nil {
							if errors.Is(failErr, persistence.ErrToolsRootMoveActive) {
								return firstOperation, nil
							}
							return nil, fmt.Errorf("record pending source analysis prerequisite failure: %w", failErr)
						}
					}
				}
			}
		}
		workIDs := make([]uuid.UUID, 0, len(cohort))
		for _, candidate := range cohort {
			workIDs = append(workIDs, candidate.Work.ID)
		}
		freshRows, readErr := repository.ReadPendingSourceAnalysisWorkBatch(ctx, rootID, workIDs)
		if readErr != nil {
			return firstOperation, fmt.Errorf("reread pending source analysis work: %w", readErr)
		}
		freshOrdinary, _, _ := separateRetainedSourceAnalysisSteps(freshRows)
		freshByID := pendingWorkMap(freshOrdinary)
		ordinaryOperations := make([]*persistence.Operation, 0, len(freshOrdinary))
		for _, candidate := range cohort {
			fresh, exists := freshByID[candidate.Work.ID]
			if !exists {
				continue
			}
			// Revalidate the exact current size+mtime at the admission boundary:
			// the initial population snapshot may predate a long cache preflight.
			if fresh.Work.SHA256Enabled != candidate.Work.SHA256Enabled || !samePendingSourceIdentity(candidate, fresh) || !pendingSourceFileCurrent(ctx, fresh) {
				continue
			}
			// The selected operation contains only the fresh ordinary steps of this
			// original work identity.
			cacheOnly, rerun := false, false
			snapshot := persistence.SourceAnalysisOperationSnapshot{SchemaVersion: persistence.SourceAnalysisOperationSnapshotVersion, Mode: persistence.SourceAnalysisModeBatch, WorkIDs: []uuid.UUID{fresh.Work.ID}, RerunTarget: &rerun, SHA256Enabled: &fresh.Work.SHA256Enabled, CacheOnlyReuse: &cacheOnly}
			for _, row := range fresh.Steps {
				if row.Step == string(persistence.SourceStepProbe) && deferredProbes[fresh.Work.ID] {
					continue
				}
				snapshot.SelectedSteps = append(snapshot.SelectedSteps, persistence.SourceAnalysisStepSelection{WorkID: fresh.Work.ID, Step: persistence.SourceStepName(row.Step)})
			}
			if len(snapshot.SelectedSteps) == 0 {
				continue
			}
			for step, selection := range selections {
				if step == persistence.SourceStepProbe && deferredProbes[fresh.Work.ID] {
					continue
				}
				if hasPendingStep(fresh, string(step)) {
					snapshot.Tools = append(snapshot.Tools, selection...)
				}
			}
			snapshot.ToolsReadRequired = len(snapshot.Tools) > 0
			raw, marshalErr := json.Marshal(snapshot)
			if marshalErr != nil {
				return firstOperation, fmt.Errorf("encode pending source analysis snapshot: %w", marshalErr)
			}
			ordinaryOperations = append(ordinaryOperations, &persistence.Operation{ID: uuid.New(), Kind: SourceAnalysisOperationKind, State: "queued", Stage: SourceAnalysisStageQueued, InputSnapshot: raw, Attempt: 1, SourceAnalysisMode: snapshot.Mode, TargetSourceRootID: &rootID, ToolsReadRequired: snapshot.ToolsReadRequired, SourceAnalysisTools: snapshot.Tools})
		}
		admitted, admitErr := s.admitOrdinaryPendingBatches(ctx, ordinaryOperations)
		if firstOperation == nil && len(admitted) != 0 {
			firstOperation = admitted[0]
		}
		if errors.Is(admitErr, ErrSourceAnalysisMoveActive) {
			return firstOperation, nil
		}
		if admitErr != nil {
			return firstOperation, admitErr
		}
	}
	return firstOperation, nil
}

// admitOrdinaryPendingBatches uses the repository's batch admission when both
// the repository and River client support it. Each ordinary work version still
// becomes its own operation and job; a busy or stale work is skipped inside the
// batch without suppressing independent work. Older fixtures fall back to one
// admission per operation.
func (s *SourceAnalysisOperations) admitOrdinaryPendingBatches(ctx context.Context, operations []*persistence.Operation) ([]*persistence.Operation, error) {
	if len(operations) == 0 {
		return nil, nil
	}
	batchRepository, repositoryOK := s.repository.(sourceAnalysisPendingBatchRepository)
	batchRiver, riverOK := s.river.(persistence.RiverBatchInserter)
	if repositoryOK && riverOK {
		admitted, err := batchRepository.CreateNormalizedSourceAnalysisOperationsAndEnqueue(ctx, operations, batchRiver)
		if err != nil {
			return admitted, sourceAnalysisStartRefusal(err)
		}
		return admitted, nil
	}
	admitted := make([]*persistence.Operation, 0, len(operations))
	for _, operation := range operations {
		admittedOperation, err := s.admit(ctx, operation)
		if errors.Is(err, ErrSourceAnalysisBusy) {
			continue
		}
		if errors.Is(err, ErrSourceAnalysisMoveActive) {
			return admitted, nil
		}
		if err != nil {
			return admitted, err
		}
		if admittedOperation != nil {
			admitted = append(admitted, admittedOperation)
		}
	}
	return admitted, nil
}

func retainedRecoveryOwner(intent retainedSourceAnalysisIntent) uuid.UUID {
	if intent.Step.LastOperationID == nil || *intent.Step.LastOperationID == uuid.Nil ||
		intent.Snapshot.RerunTarget == nil || *intent.Snapshot.RerunTarget {
		return uuid.Nil
	}
	return *intent.Step.LastOperationID
}

func (s *SourceAnalysisOperations) retainedToolAvailable(ctx context.Context, step persistence.SourceStepName) (bool, error) {
	_, err := s.selectedTools(ctx, step)
	if errors.Is(err, ErrSourceAnalysisToolUnavailable) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func separateRetainedSourceAnalysisSteps(works []persistence.SourceAnalysisPendingWork) ([]persistence.SourceAnalysisPendingWork, []retainedSourceAnalysisIntent, []retainedSourceAnalysisIntent) {
	ordinary := make([]persistence.SourceAnalysisPendingWork, 0, len(works))
	var retained, malformed []retainedSourceAnalysisIntent
	for _, pending := range works {
		copyPending := pending
		copyPending.Steps = nil
		for _, step := range pending.Steps {
			if len(step.InputSnapshot) == 0 || string(step.InputSnapshot) == "null" {
				copyPending.Steps = append(copyPending.Steps, step)
				continue
			}
			intent, err := retainedSourceAnalysisStepIntent(pending, step)
			if err != nil {
				malformed = append(malformed, retainedSourceAnalysisIntent{Pending: pending, Step: step})
				continue
			}
			retained = append(retained, intent)
		}
		if len(copyPending.Steps) > 0 {
			ordinary = append(ordinary, copyPending)
		}
	}
	return ordinary, retained, malformed
}

func currentPendingSourceAnalysisCohorts(ctx context.Context, works []persistence.SourceAnalysisPendingWork) []persistence.SourceAnalysisPendingWork {
	current := make([]persistence.SourceAnalysisPendingWork, 0, len(works))
	for _, pending := range works {
		if pendingSourceFileCurrent(ctx, pending) {
			current = append(current, pending)
		}
	}
	return current
}

func uniquePendingWorkIDs(intents []retainedSourceAnalysisIntent) []uuid.UUID {
	seen := make(map[uuid.UUID]struct{}, len(intents))
	ids := make([]uuid.UUID, 0, len(intents))
	for _, intent := range intents {
		id := intent.Pending.Work.ID
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	return ids
}

func pendingWorkMap(works []persistence.SourceAnalysisPendingWork) map[uuid.UUID]persistence.SourceAnalysisPendingWork {
	byID := make(map[uuid.UUID]persistence.SourceAnalysisPendingWork, len(works))
	for _, work := range works {
		byID[work.Work.ID] = work
	}
	return byID
}

func hasPendingStep(work persistence.SourceAnalysisPendingWork, step string) bool {
	for _, row := range work.Steps {
		if row.Step == step {
			return true
		}
	}
	return false
}

func samePendingSourceIdentity(expected, actual persistence.SourceAnalysisPendingWork) bool {
	return expected.Work.ID == actual.Work.ID && expected.Work.LocationID == actual.Work.LocationID &&
		expected.Work.ConfiguredPath == actual.Work.ConfiguredPath && expected.Work.InventoryPath == actual.Work.InventoryPath &&
		expected.Work.RelativePath == actual.Work.RelativePath &&
		fileversion.Same(expected.Work.SizeBytes, expected.Work.Mtime, actual.Work.SizeBytes, actual.Work.Mtime) &&
		expected.Location.ID == actual.Location.ID && expected.Location.RelativePath == actual.Location.RelativePath &&
		fileversion.Same(expected.Location.SizeBytes, expected.Location.Mtime, actual.Location.SizeBytes, actual.Location.Mtime)
}

func filterPendingPolicy(works []persistence.SourceAnalysisPendingWork, enabled bool) []persistence.SourceAnalysisPendingWork {
	filtered := make([]persistence.SourceAnalysisPendingWork, 0, len(works))
	for _, work := range works {
		if work.Work.SHA256Enabled == enabled {
			filtered = append(filtered, work)
		}
	}
	return filtered
}

// DispatchPending sweeps roots independently: a stale root or transient tools
// move does not prevent another root from being admitted.
func (s *SourceAnalysisOperations) DispatchPending(ctx context.Context) error {
	repository, ok := s.repository.(sourceAnalysisPendingRepository)
	if !ok {
		return fmt.Errorf("dispatch pending source analysis: pending-work repository is unavailable")
	}
	roots, err := repository.ListPendingSourceAnalysisRoots(ctx)
	if err != nil {
		return err
	}
	var failures []error
	for _, root := range roots {
		if _, err := s.AdmitPending(ctx, root.ID); err != nil {
			if errors.Is(err, ErrSourceAnalysisMoveActive) || errors.Is(err, ErrSourceAnalysisBusy) || errors.Is(err, ErrSourceAnalysisStale) || errors.Is(err, ErrSourceAnalysisNotReady) {
				continue
			}
			failures = append(failures, fmt.Errorf("dispatch pending source analysis for root %s: %w", root.ID, err))
		}
	}
	return errors.Join(failures...)
}

// reusePendingCache returns the work IDs whose probe needs a new dispatch pass
// because the active version changed between cache lookup and application.
func (s *SourceAnalysisOperations) reusePendingCache(
	ctx context.Context,
	works []persistence.SourceAnalysisPendingWork,
	step persistence.SourceStepName,
	probeVersion string,
) (map[uuid.UUID]bool, error) {
	repository, ok := s.repository.(sourceAnalysisPendingCacheRepository)
	if !ok {
		return nil, fmt.Errorf("reuse pending source analysis: cache repository is unavailable")
	}
	var deferred map[uuid.UUID]bool
	for _, pending := range works {
		requested := false
		for _, row := range pending.Steps {
			requested = requested || row.Step == string(step)
		}
		if !requested {
			continue
		}
		detail, err := s.repository.ReadSourceLocationDetail(ctx, pending.Root.ID, pending.Location.ID)
		if err != nil {
			return nil, fmt.Errorf("read pending cache identity: %w", err)
		}
		if detail == nil || detail.Work == nil || detail.Work.ID != pending.Work.ID ||
			detail.SHAVariant == nil || len(detail.SHAVariant.SourceSHA256) != sha256.Size {
			continue
		}
		var digest [sha256.Size]byte
		copy(digest[:], detail.SHAVariant.SourceSHA256)
		var resultID uuid.UUID
		if step == persistence.SourceStepProbe {
			result, hit, err := repository.LookupSourceProbe(ctx, digest, probeVersion, persistence.SourceAnalysisPolicyVersion)
			if err != nil {
				return nil, fmt.Errorf("lookup pending probe cache: %w", err)
			}
			if hit && result != nil {
				resultID = result.ID
			}
		} else {
			result, hit, err := repository.LookupSourceFingerprint(ctx, digest)
			if err != nil {
				return nil, fmt.Errorf("lookup pending fingerprint cache: %w", err)
			}
			if hit && result != nil {
				resultID = result.ID
			}
		}
		if resultID == uuid.Nil || !pendingSourceFileCurrent(ctx, pending) {
			continue
		}
		_, err = repository.ReusePendingSourceAnalysisCache(
			ctx,
			pending.Root.ID,
			pending.Work.ID,
			step,
			resultID,
			probeVersion,
			s.platform.Platform,
		)
		if errors.Is(err, persistence.ErrPendingSourceProbeVersionChanged) {
			if deferred == nil {
				deferred = make(map[uuid.UUID]bool)
			}
			deferred[pending.Work.ID] = true
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("reuse pending analysis cache: %w", err)
		}
	}
	return deferred, nil
}

func pendingSteps(works []persistence.SourceAnalysisPendingWork) map[persistence.SourceStepName]bool {
	steps := make(map[persistence.SourceStepName]bool)
	for _, work := range works {
		for _, step := range work.Steps {
			steps[persistence.SourceStepName(step.Step)] = true
		}
	}
	return steps
}

func pendingSourceFileCurrent(ctx context.Context, pending persistence.SourceAnalysisPendingWork) bool {
	if pending.Root.InventoryPath == nil || pending.Root.Stale() ||
		pending.Work.ConfiguredPath != pending.Root.ConfiguredPath || pending.Work.InventoryPath != *pending.Root.InventoryPath ||
		pending.Work.RelativePath != pending.Location.RelativePath {
		return false
	}
	opener := sourcefs.NewOpener()
	root, err := opener.OpenRoot(ctx, pending.Work.InventoryPath)
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()
	file, err := sourcefs.OpenRegularAt(ctx, root, pending.Work.RelativePath)
	if err != nil {
		return false
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat(ctx)
	if err != nil || info == nil || !info.Mode().IsRegular() {
		return false
	}
	mtime := fileversion.NormalizeMTime(info.ModTime())
	return fileversion.Same(info.Size(), mtime, pending.Work.SizeBytes, pending.Work.Mtime) &&
		fileversion.Same(info.Size(), mtime, pending.Location.SizeBytes, pending.Location.Mtime)
}
