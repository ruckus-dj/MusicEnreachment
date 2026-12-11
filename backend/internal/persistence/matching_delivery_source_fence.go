package persistence

import (
	"context"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type matchingDeliverySourceLocation struct {
	GroupID    uuid.UUID `bun:"group_id"`
	RootID     uuid.UUID `bun:"source_root_id"`
	LocationID uuid.UUID `bun:"location_id"`
	WorkID     uuid.UUID `bun:"work_id"`
}

// lockMatchingDeliverySourceEvidence is for delivery bookkeeping, not for
// materialization. The caller holds shared source compatibility, which still
// excludes wide association writers (including inserts into an empty set).
// Acquire source evidence before grouping state, then group and generation:
// source analysis can change a canonical result from a different location and
// invalidate grouping and matching generations in the same transaction.
func lockMatchingDeliverySourceEvidence(ctx context.Context, tx bun.Tx, runID uuid.UUID, withCapture bool) error {
	readScope := func() ([]matchingDeliverySourceLocation, error) {
		var locations []matchingDeliverySourceLocation
		err := tx.NewRaw(`SELECT location.group_id,location.source_root_id,location.location_id,location.work_id
			FROM matching_run_target target
			JOIN incoming_group_member_location location ON location.group_id=target.group_id
			WHERE target.run_id=? ORDER BY location.group_id,location.source_root_id,location.location_id,location.work_id`,
			runID).Scan(ctx, &locations)
		return locations, err
	}
	var scope []matchingDeliverySourceLocation
	if withCapture {
		var err error
		scope, err = readScope()
		if err != nil {
			return fmt.Errorf("discover matching delivery source evidence: %w", err)
		}
	}
	if len(scope) != 0 {
		rootIDs := make([]uuid.UUID, 0, len(scope))
		locationIDs := make([]uuid.UUID, 0, len(scope))
		savedWorkIDs := make([]uuid.UUID, 0, len(scope))
		for _, location := range scope {
			rootIDs = append(rootIDs, location.RootID)
			locationIDs = append(locationIDs, location.LocationID)
			savedWorkIDs = append(savedWorkIDs, location.WorkID)
		}
		var ids, workIDs []uuid.UUID
		if err := tx.NewRaw(`SELECT id FROM source_root WHERE id IN (?) ORDER BY id FOR SHARE`, bun.List(rootIDs)).Scan(ctx, &ids); err != nil {
			return fmt.Errorf("lock matching delivery roots: %w", err)
		}
		if err := tx.NewRaw(`SELECT id FROM source_location WHERE id IN (?) ORDER BY id FOR SHARE`, bun.List(locationIDs)).Scan(ctx, &ids); err != nil {
			return fmt.Errorf("lock matching delivery locations: %w", err)
		}
		// Activity uses the work saved in the group. Live recapture uses the
		// current attached work, which may have changed since that grouping.
		if err := tx.NewRaw(`SELECT id FROM source_analysis_work
			WHERE id IN (?) OR current_location_id IN (?) ORDER BY id FOR SHARE`,
			bun.List(savedWorkIDs), bun.List(locationIDs)).Scan(ctx, &workIDs); err != nil {
			return fmt.Errorf("lock matching delivery works: %w", err)
		}
		if len(workIDs) != 0 {
			if err := lockMatchingDeliveryAnalysisResults(ctx, tx, workIDs); err != nil {
				return err
			}
		}
	}
	var revision int64
	if err := tx.NewRaw(`SELECT revision FROM incoming_grouping_state WHERE singleton=true FOR SHARE`).Scan(ctx, &revision); err != nil {
		return fmt.Errorf("lock matching delivery grouping state: %w", err)
	}
	if withCapture {
		// Optimistic grouping publication can replace the projection without
		// locking source rows. Do not validate a membership we didn't fence.
		current, err := readScope()
		if err != nil {
			return fmt.Errorf("recheck matching delivery source scope: %w", err)
		}
		if !slices.Equal(scope, current) {
			return ErrMatchingTargetNeedsRefresh
		}
	}
	return nil
}

func lockMatchingDeliveryAnalysisResults(ctx context.Context, tx bun.Tx, workIDs []uuid.UUID) error {
	var ids []uuid.UUID
	// Lock canonical digest/probe rows before fingerprint and metadata. Use
	// digest order as in prepared scans, then ID for digest-less variants.
	if err := tx.NewRaw(`SELECT id FROM media_variant WHERE id IN (
		SELECT success_sha_variant_id FROM source_analysis_step WHERE work_id IN (?)
		UNION SELECT success_probe_variant_id FROM source_analysis_step WHERE work_id IN (?)
		UNION SELECT media_variant_id FROM source_work_variant_identity WHERE work_id IN (?)
	) ORDER BY source_sha256 NULLS LAST,id FOR SHARE`, bun.List(workIDs), bun.List(workIDs), bun.List(workIDs)).Scan(ctx, &ids); err != nil {
		return fmt.Errorf("lock matching delivery variants: %w", err)
	}
	if err := tx.NewRaw(`SELECT id FROM media_fingerprint_result WHERE id IN (
		SELECT success_fingerprint_result_id FROM source_analysis_step WHERE work_id IN (?)
	) ORDER BY id FOR SHARE`, bun.List(workIDs)).Scan(ctx, &ids); err != nil {
		return fmt.Errorf("lock matching delivery fingerprints: %w", err)
	}
	if err := tx.NewRaw(`SELECT id FROM media_metadata_result WHERE id IN (
		SELECT success_metadata_result_id FROM source_analysis_step WHERE work_id IN (?)
	) ORDER BY id FOR SHARE`, bun.List(workIDs)).Scan(ctx, &ids); err != nil {
		return fmt.Errorf("lock matching delivery metadata: %w", err)
	}
	return nil
}

func lockMatchingDeliveryTargetRows(ctx context.Context, tx bun.Tx, runID uuid.UUID) error {
	var ids []uuid.UUID
	// Generation requests can insert with an FK key share on the group. Do
	// not acquire a conflicting group key lock before waiting on a generation.
	if err := tx.NewRaw(`SELECT groups.id FROM incoming_group groups
		JOIN matching_run_target target ON target.group_id=groups.id
		WHERE target.run_id=? ORDER BY groups.id FOR NO KEY UPDATE OF groups`, runID).Scan(ctx, &ids); err != nil {
		return fmt.Errorf("lock matching delivery groups: %w", err)
	}
	if err := tx.NewRaw(`SELECT generation.group_id FROM incoming_matching_generation generation
		JOIN matching_run_target target ON target.group_id=generation.group_id
		WHERE target.run_id=? ORDER BY generation.group_id FOR NO KEY UPDATE OF generation`, runID).Scan(ctx, &ids); err != nil {
		return fmt.Errorf("lock matching delivery generations: %w", err)
	}
	return nil
}
