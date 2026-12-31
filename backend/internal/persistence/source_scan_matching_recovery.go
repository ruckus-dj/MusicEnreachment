package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// requestScanMatching combines inventory changes and automatic runs made obsolete
// by a credential rotation. The caller holds the source mutation and grouping
// state locks. Lock all group rows before updating any generation row, and take
// both sets in group-ID order, matching the admission lock order.
func requestScanMatching(ctx context.Context, tx bun.Tx, scan *Operation, rootID uuid.UUID, generation int64, affected []uuid.UUID, inventoryChanged bool) error {
	var candidates []struct {
		GroupID  uuid.UUID `bun:"group_id"`
		Revision string    `bun:"captured_group_revision"`
		RunID    uuid.UUID `bun:"run_id"`
	}
	if err := tx.NewRaw(`WITH retained AS (`+scanPipelineRetainedMemberWitnessSQL+`)
		SELECT generation.group_id,target.captured_group_revision,run.id AS run_id
		FROM retained
		JOIN incoming_matching_generation generation ON generation.group_id=retained.group_id
		JOIN matching_run run ON run.id=generation.current_run_id
		JOIN matching_run_target target ON target.run_id=run.id AND target.group_id=generation.group_id
			AND target.target_generation=generation.high_water
		JOIN provider_source source ON source.id=run.provider_source_id
		JOIN provider ON provider.id=source.provider_id AND provider.code='musicbrainz'
		JOIN app_setting config ON config.setting_name='musicbrainz_config_identity'
			AND config.setting_value<>'' AND config.setting_value=source.configuration_identity
		LEFT JOIN incoming_group_matching_authority authority ON authority.group_id=generation.group_id
		WHERE run.immutable_plan->>'mode'='automatic'
			AND run.provider_configuration_identity<>source.configuration_identity
			AND COALESCE(authority.revision,0)=target.authority_revision
			AND (generation.requested_generation=generation.reconciled_generation
				OR generation.requested_generation=target.reconciliation_generation)
		ORDER BY generation.group_id`, rootID, generation).Scan(ctx, &candidates); err != nil {
		return fmt.Errorf("find rotated scan matching candidates: %w", err)
	}

	changed := make(map[uuid.UUID]bool, len(affected))
	for _, id := range affected {
		changed[id] = true
	}
	eligible := candidates[:0]
	for _, candidate := range candidates {
		if changed[candidate.GroupID] {
			// The inventory request already covers rotation, even for a shared group.
			continue
		}
		fence, err := readIncomingActiveGroupFence(ctx, tx, candidate.GroupID, false)
		if err != nil {
			return fmt.Errorf("read rotated scan matching group fence: %w", err)
		}
		if fence.ActiveRevision == candidate.Revision {
			eligible = append(eligible, candidate)
		}
	}

	// Even disjoint sets can interleave. Lock their union before the first
	// generation write, retaining the conditional owner check below.
	if len(eligible) != 0 && len(affected) != 0 {
		ids := make([]uuid.UUID, 0, len(affected)+len(eligible))
		ids = append(ids, affected...)
		for _, candidate := range eligible {
			ids = append(ids, candidate.GroupID)
		}
		if _, err := tx.NewRaw(`SELECT group_id FROM incoming_matching_generation
			WHERE group_id IN (?) ORDER BY group_id FOR UPDATE`, bun.List(ids)).Exec(ctx); err != nil {
			return fmt.Errorf("lock scan matching generations: %w", err)
		}
	}
	produced := false
	for _, candidate := range eligible {
		var requested int64
		err := artistSearchWriteReturning(tx, artistSearchGenerationMutation, `UPDATE incoming_matching_generation generation
			SET requested_generation=generation.requested_generation+1,updated_at=now()
			FROM matching_run_target target
			WHERE generation.group_id=? AND generation.current_run_id=?
				AND target.run_id=generation.current_run_id AND target.group_id=generation.group_id
				AND target.target_generation=generation.high_water
				AND (generation.requested_generation=generation.reconciled_generation
					OR generation.requested_generation=target.reconciliation_generation)`,
			"generation.requested_generation", "requested_generation", candidate.GroupID, candidate.RunID).Scan(ctx, &requested)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return fmt.Errorf("request rotated scan matching: %w", err)
		}
		if _, err := tx.NewRaw(`INSERT INTO scan_pipeline_match_request
			(scan_operation_id,scan_attempt,group_id,generation,manual)
			SELECT scan_operation_id,scan_attempt,?,?,false FROM scan_pipeline_run
			WHERE scan_operation_id=? AND scan_attempt=? ON CONFLICT DO NOTHING`,
			candidate.GroupID, requested, scan.ID, scan.Attempt).Exec(ctx); err != nil {
			return fmt.Errorf("attribute rotated matching request to scan pipeline: %w", err)
		}
		produced = true
	}
	if inventoryChanged {
		return requestInventoryMatching(ctx, tx, affected)
	}
	if produced {
		return wakeCurrentIncomingMatchingReconciliationWith(ctx, tx)
	}
	return nil
}
