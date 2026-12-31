package service

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/google/uuid"
	"github.com/riverqueue/river"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// SourceAnalysisArtifactCleanupDrainBatch bounds one automatic admission so a
// large backlog is drained through several fenced deliveries instead of one
// unbounded operation.
const SourceAnalysisArtifactCleanupDrainBatch = 500

// SourceAnalysisArtifactCleanupDrainOperations pages candidates and reserves
// exact artifacts for automatic cleanup without retrying failed removals.
type SourceAnalysisArtifactCleanupDrainOperations interface {
	RetireDetachedSourceAnalysis(context.Context, int) (int64, error)
	ListOperations(context.Context, ...string) ([]persistence.Operation, error)
	ListAutomaticSourceAnalysisArtifactCleanupCandidatesAfter(context.Context, uuid.UUID, int) ([]persistence.SourceAnalysisArtifactCleanupCandidate, error)
	AdmitAutomaticSourceAnalysisArtifactCleanup(context.Context, []uuid.UUID, persistence.RiverInserter, func(uuid.UUID) river.JobArgs) (int, error)
}

// SourceAnalysisArtifactCleanupDrain admits bounded automatic cleanup batches
// for staged artifacts that are already eligible for removal. It never touches
// the filesystem: admission rechecks eligibility under the output gate and the
// cleanup delivery worker performs every removal behind its own fence.
type SourceAnalysisArtifactCleanupDrain struct {
	cleanup    *SourceAnalysisArtifactCleanup
	operations SourceAnalysisArtifactCleanupDrainOperations
	mu         sync.Mutex
	after      uuid.UUID
}

func NewSourceAnalysisArtifactCleanupDrain(cleanup *SourceAnalysisArtifactCleanup, operations SourceAnalysisArtifactCleanupDrainOperations) *SourceAnalysisArtifactCleanupDrain {
	return &SourceAnalysisArtifactCleanupDrain{cleanup: cleanup, operations: operations}
}

// RecoverAtStartup admits eligible artifacts in bounded deliveries until a
// complete sweep makes no progress. Call after interrupted-operation recovery
// and before starting workers; it does not wait for deliveries to execute.
func (drain *SourceAnalysisArtifactCleanupDrain) RecoverAtStartup(ctx context.Context) (int, error) {
	total := 0
	var after uuid.UUID
	progress := false
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		page, err := drain.drainPage(ctx, after)
		if err != nil {
			return total, fmt.Errorf("recover source analysis artifact cleanup: %w", err)
		}
		total += page.admitted
		// Retirement can make lower IDs eligible after the cursor passed them.
		progress = progress || page.admitted > 0 || page.retired > 0
		after = page.after
		if after != uuid.Nil {
			continue
		}
		if !progress {
			return total, nil
		}
		progress = false
	}
}

// Drain admits at most one bounded batch and reports how many artifacts were
// admitted. Each pass advances the scan even if its entire page is reserved
// or raced, and wraps at the end so skipped IDs can be reconsidered.
func (drain *SourceAnalysisArtifactCleanupDrain) Drain(ctx context.Context) (int, error) {
	if drain == nil {
		return 0, fmt.Errorf("drain source analysis artifact cleanup: cleanup service is required")
	}
	drain.mu.Lock()
	defer drain.mu.Unlock()
	page, err := drain.drainPage(ctx, drain.after)
	if err != nil {
		return 0, err
	}
	drain.after = page.after
	return page.admitted, nil
}

type sourceAnalysisArtifactCleanupDrainPage struct {
	admitted int
	retired  int64
	after    uuid.UUID
}

func (drain *SourceAnalysisArtifactCleanupDrain) drainPage(ctx context.Context, after uuid.UUID) (sourceAnalysisArtifactCleanupDrainPage, error) {
	var page sourceAnalysisArtifactCleanupDrainPage
	if drain == nil || drain.cleanup == nil {
		return page, fmt.Errorf("drain source analysis artifact cleanup: cleanup service is required")
	}
	if drain.operations == nil {
		return page, fmt.Errorf("drain source analysis artifact cleanup: operation repository is required")
	}
	// Work can outlive its final artifact or operation. Run this even on
	// an empty artifact queue, and account for progress during startup.
	detached, err := drain.operations.RetireDetachedSourceAnalysis(ctx, SourceAnalysisArtifactCleanupDrainBatch)
	if err != nil {
		return page, err
	}
	page.retired = detached
	if retirement, ok := drain.operations.(interface {
		RetireIdleSourceAnalysisArtifacts(context.Context, int) (int64, error)
	}); ok {
		retired, err := retirement.RetireIdleSourceAnalysisArtifacts(ctx, SourceAnalysisArtifactCleanupDrainBatch)
		if err != nil {
			return page, err
		}
		page.retired += retired
	}
	reserved, err := drain.reservedArtifactIDs(ctx)
	if err != nil {
		return page, err
	}
	candidates, err := drain.operations.ListAutomaticSourceAnalysisArtifactCleanupCandidatesAfter(ctx, after, SourceAnalysisArtifactCleanupDrainBatch)
	if err != nil {
		return page, fmt.Errorf("drain source analysis artifact cleanup: %w", err)
	}
	if len(candidates) == SourceAnalysisArtifactCleanupDrainBatch {
		// Advance past every inspected row, not just those selected or admitted.
		page.after = candidates[len(candidates)-1].ArtifactID
	}
	selected := make([]uuid.UUID, 0, len(candidates))
	for _, candidate := range candidates {
		if candidate.State != persistence.SourceAnalysisArtifactCleanupEligible {
			continue
		}
		if _, isReserved := reserved[candidate.ArtifactID]; isReserved {
			continue
		}
		selected = append(selected, candidate.ArtifactID)
	}
	if len(selected) == 0 {
		return page, nil
	}
	if drain.cleanup.river == nil {
		return page, fmt.Errorf("drain source analysis artifact cleanup: River client is required")
	}
	page.admitted, err = drain.operations.AdmitAutomaticSourceAnalysisArtifactCleanup(ctx, selected, drain.cleanup.river, func(operationID uuid.UUID) river.JobArgs {
		return SourceAnalysisArtifactCleanupJobArgs{OperationID: operationID}
	})
	if err != nil {
		return page, fmt.Errorf("drain source analysis artifact cleanup: %w", err)
	}
	return page, nil
}

// reservedArtifactIDs reads the exact artifact set of every non-terminal cleanup
// operation. Decoding is strict: an unreadable snapshot fails the pass closed
// instead of risking a second admission for the same artifacts.
func (drain *SourceAnalysisArtifactCleanupDrain) reservedArtifactIDs(ctx context.Context) (map[uuid.UUID]struct{}, error) {
	operations, err := drain.operations.ListOperations(ctx, "queued", "running")
	if err != nil {
		return nil, fmt.Errorf("drain source analysis artifact cleanup: list active operations: %w", err)
	}
	reserved := make(map[uuid.UUID]struct{})
	for _, operation := range operations {
		if operation.Kind != SourceAnalysisArtifactCleanupOperationKind {
			continue
		}
		var snapshot persistence.SourceAnalysisArtifactCleanupSnapshot
		if err := json.Unmarshal(operation.InputSnapshot, &snapshot); err != nil {
			return nil, fmt.Errorf("drain source analysis artifact cleanup: decode operation %s snapshot: %w", operation.ID, err)
		}
		for _, artifactID := range snapshot.ArtifactIDs {
			reserved[artifactID] = struct{}{}
		}
	}
	return reserved, nil
}
