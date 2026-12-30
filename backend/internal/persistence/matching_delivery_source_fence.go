package persistence

import (
	"context"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/uptrace/bun"
)

type matchingDeliverySourceLocation struct {
	GroupID    uuid.UUID              `bun:"group_id"`
	RootID     uuid.UUID              `bun:"source_root_id"`
	LocationID uuid.UUID              `bun:"location_id"`
	WorkID     uuid.UUID              `bun:"work_id"`
	VariantID  *domain.MediaVariantID `bun:"media_variant_id"`
}

// Acquire source evidence before grouping state, then group and generation:
// source analysis can change a canonical result from a different location and
// invalidate grouping and matching generations in the same transaction.
func lockMatchingDeliverySourceEvidence(ctx context.Context, tx bun.Tx, runID uuid.UUID, withCapture bool) error {
	var readScope func() ([]matchingDeliverySourceLocation, error)
	if withCapture {
		readScope = func() ([]matchingDeliverySourceLocation, error) {
			var locations []matchingDeliverySourceLocation
			err := tx.NewRaw(`SELECT location.group_id,location.source_root_id,location.location_id,location.work_id
			FROM matching_run_target target
			JOIN incoming_group_location_execution location ON location.group_id=target.group_id
			WHERE target.run_id=? ORDER BY location.group_id,location.source_root_id,location.location_id,location.work_id`,
				runID).Scan(ctx, &locations)
			return locations, err
		}
	}
	return lockMatchingSourceEvidence(ctx, tx, readScope, false, false, false)
}

func lockMatchingGroupSourceEvidence(ctx context.Context, tx bun.Tx, groupID uuid.UUID) error {
	return lockMatchingGroupSources(ctx, tx, []uuid.UUID{groupID}, false, false)
}

func lockMatchingRunSources(ctx context.Context, tx bun.Tx, runID uuid.UUID) error {
	if err := lockSourceMutationCompatibility(ctx, tx); err != nil {
		return err
	}
	if err := lockMatchingDeliverySourceEvidence(ctx, tx, runID, true); err != nil {
		return err
	}
	return lockMatchingDeliveryTargetRows(ctx, tx, runID)
}

func lockMatchingEvaluationSources(ctx context.Context, tx bun.Tx, evaluation IncomingMatchEvaluation) error {
	ids := make([]uuid.UUID, 0, len(evaluation.Groups))
	for _, group := range evaluation.Groups {
		ids = append(ids, group.GroupID)
	}
	return lockMatchingGroupSources(ctx, tx, ids, false, false)
}

func lockMatchingGroupSources(ctx context.Context, tx bun.Tx, groupIDs []uuid.UUID, writeLinks, writeGrouping bool) error {
	if err := lockSourceMutationCompatibility(ctx, tx); err != nil {
		return err
	}
	if len(groupIDs) == 0 {
		return nil
	}
	err := lockMatchingSourceEvidence(ctx, tx, func() ([]matchingDeliverySourceLocation, error) {
		var locations []matchingDeliverySourceLocation
		err := tx.NewRaw(`SELECT group_id,source_root_id,location_id,work_id
			FROM incoming_group_location_execution WHERE group_id IN (?) ORDER BY group_id,source_root_id,location_id,work_id`,
			bun.List(groupIDs)).Scan(ctx, &locations)
		return locations, err
	}, writeLinks, false, writeGrouping)
	if err != nil {
		return err
	}
	return lockMatchingGroupRows(ctx, tx, groupIDs)
}

func lockMatchingGroupRows(ctx context.Context, tx bun.Tx, groupIDs []uuid.UUID) error {
	// All later authority/evaluation/generation work is ordered by the owned
	// group row. Keep different groups independent, including when both have
	// no authority/evaluation row yet.
	var ids []uuid.UUID
	if err := tx.NewRaw(`SELECT id FROM incoming_group WHERE id IN (?) ORDER BY id FOR NO KEY UPDATE`,
		bun.List(groupIDs)).Scan(ctx, &ids); err != nil {
		return fmt.Errorf("lock matching groups: %w", err)
	}
	return nil
}

func lockMatchingRecheckSources(ctx context.Context, tx bun.Tx, recheckID uuid.UUID, mayMovePublication bool) error {
	if err := lockSourceMutationCompatibility(ctx, tx); err != nil {
		return err
	}
	return lockMatchingSourceEvidence(ctx, tx, func() ([]matchingDeliverySourceLocation, error) {
		var locations []matchingDeliverySourceLocation
		err := tx.NewRaw(`SELECT source_root_id,source_location_id AS location_id,work_id,media_variant_id
			FROM matching_local_recheck_source WHERE recheck_id=?
			ORDER BY source_root_id,source_location_id,work_id,media_variant_id`, recheckID).Scan(ctx, &locations)
		return locations, err
	}, true, mayMovePublication, false)
}

func lockMatchingSourceEvidence(ctx context.Context, tx bun.Tx, readScope func() ([]matchingDeliverySourceLocation, error), writeLinks, writeFiles, writeGrouping bool) error {
	var scope []matchingDeliverySourceLocation
	if readScope != nil {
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
		variantIDs := make([]domain.MediaVariantID, 0, len(scope))
		for _, location := range scope {
			rootIDs = append(rootIDs, location.RootID)
			locationIDs = append(locationIDs, location.LocationID)
			savedWorkIDs = append(savedWorkIDs, location.WorkID)
			if location.VariantID != nil {
				variantIDs = append(variantIDs, *location.VariantID)
			}
		}
		var ids, workIDs []uuid.UUID
		if err := tx.NewRaw(`SELECT id FROM source_root WHERE id IN (?) ORDER BY id FOR SHARE`, bun.List(rootIDs)).Scan(ctx, &ids); err != nil {
			return fmt.Errorf("lock matching delivery roots: %w", err)
		}
		strength := ` FOR SHARE`
		if writeFiles {
			// A move can admit a publication from one of these files and
			// needs its write-strength location/work fence. Acquire it now,
			// without upgrading after taking the shared-variant result locks.
			strength = ` FOR UPDATE`
		}
		if err := tx.NewRaw(`SELECT id FROM source_location WHERE id IN (?) ORDER BY id`+strength, bun.List(locationIDs)).Scan(ctx, &ids); err != nil {
			return fmt.Errorf("lock matching delivery locations: %w", err)
		}
		// Activity uses the work saved in the group. Live recapture uses the
		// current attached work, which may have changed since that grouping.
		if err := tx.NewRaw(`SELECT id FROM source_analysis_work
			WHERE id IN (?) OR current_location_id IN (?) ORDER BY id`+strength,
			bun.List(savedWorkIDs), bun.List(locationIDs)).Scan(ctx, &workIDs); err != nil {
			return fmt.Errorf("lock matching delivery works: %w", err)
		}
		if len(workIDs) == 0 && len(variantIDs) != 0 {
			// A recheck can still own an association to an incumbent variant
			// after the current work or location disappeared.
			workIDs = savedWorkIDs
		}
		if len(workIDs) != 0 {
			if err := lockMatchingDeliveryAnalysisResults(ctx, tx, workIDs, variantIDs, writeLinks); err != nil {
				return err
			}
		}
	}
	var revision int64
	strength := ` FOR SHARE`
	if writeGrouping {
		strength = ` FOR UPDATE`
	}
	if err := tx.NewRaw(`SELECT revision FROM incoming_grouping_state WHERE singleton=true`+strength).Scan(ctx, &revision); err != nil {
		return fmt.Errorf("lock matching delivery grouping state: %w", err)
	}
	if readScope != nil {
		// Optimistic grouping publication can replace the projection without
		// locking source rows. Do not validate a membership we didn't fence.
		current, err := readScope()
		if err != nil {
			return fmt.Errorf("recheck matching delivery source scope: %w", err)
		}
		if !slices.EqualFunc(scope, current, func(a, b matchingDeliverySourceLocation) bool {
			return a.GroupID == b.GroupID && a.RootID == b.RootID && a.LocationID == b.LocationID &&
				a.WorkID == b.WorkID && a.VariantID.Equal(b.VariantID)
		}) {
			return ErrMatchingTargetNeedsRefresh
		}
	}
	return nil
}

func lockMatchingDeliveryAnalysisResults(ctx context.Context, tx bun.Tx, workIDs []uuid.UUID, variantIDs []domain.MediaVariantID, writeLinks bool) error {
	var variants []domain.MediaVariantID
	// Lock variants before probe, fingerprint and metadata. Use
	// digest order as in prepared scans. A
	// variant row is also the lock on the entire set of its track_source links,
	// including when no link exists yet.
	sql := `SELECT source_sha256 FROM media_variant WHERE source_sha256 IN (
		SELECT success_sha_variant_id FROM source_analysis_step WHERE work_id IN (?)
		UNION SELECT media_variant_id FROM source_work_variant_identity WHERE work_id IN (?)
	)`
	args := []any{bun.List(workIDs), bun.List(workIDs)}
	if len(variantIDs) != 0 {
		sql += ` OR source_sha256 IN (?)`
		args = append(args, bun.List(variantIDs))
	}
	sql += ` ORDER BY source_sha256`
	if writeLinks {
		sql += ` FOR NO KEY UPDATE`
	} else {
		sql += ` FOR SHARE`
	}
	if err := tx.NewRaw(sql, args...).Scan(ctx, &variants); err != nil {
		return fmt.Errorf("lock matching delivery variants: %w", err)
	}
	var ids []uuid.UUID
	if err := tx.NewRaw(`SELECT id FROM media_probe_result WHERE id IN (
		SELECT success_probe_result_id FROM source_analysis_step WHERE work_id IN (?)
	) ORDER BY id FOR SHARE`, bun.List(workIDs)).Scan(ctx, &ids); err != nil {
		return fmt.Errorf("lock matching delivery probes: %w", err)
	}
	if err := tx.NewRaw(`SELECT id FROM media_fingerprint_result WHERE id IN (
		SELECT success_fingerprint_result_id FROM source_analysis_step WHERE work_id IN (?)
	) ORDER BY id FOR SHARE`, bun.List(workIDs)).Scan(ctx, &ids); err != nil {
		return fmt.Errorf("lock matching delivery fingerprints: %w", err)
	}
	sql = `SELECT id FROM media_metadata_result WHERE id IN (
		SELECT success_metadata_result_id FROM source_analysis_step WHERE work_id IN (?)
	) ORDER BY id`
	if writeLinks {
		sql += ` FOR NO KEY UPDATE`
	} else {
		sql += ` FOR SHARE`
	}
	if err := tx.NewRaw(sql, bun.List(workIDs)).Scan(ctx, &ids); err != nil {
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
