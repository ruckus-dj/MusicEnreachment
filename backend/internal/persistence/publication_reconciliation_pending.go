package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// PendingPublicationUpdate identifies one observed pending
// generation. It does not authorize file changes or publication execution.
type PendingPublicationUpdate struct {
	OutputEpoch        uuid.UUID
	PositionID         uuid.UUID
	ObservedGeneration int64
	// A scheduling hint only. The resolver must prove the old delivery
	// quiescent and its filesystem stage unstarted before retiring it.
	SupersededRefreshID uuid.UUID
}

// Retained attempts block new admission. Compare a failed unprepared refresh
// against the generation it actually started, not just its admitted hint.
const publicationRefreshObservedGeneration = `GREATEST(
	a.frozen_inputs #> '{provider_tags,refresh,observed_generation}',
	a.execution_start #> '{inputs,provider_tags,refresh,observed_generation}')`

// Only these scopes authorize considering a different source. In particular,
// recognizing a new scope must not implicitly grant it audio authority.
const publicationAudioReconciliationScopes = `('source_selection','automatic_matching','local_confirmation','manual_confirmation','audio')`

const publicationRefreshSupersedingDemand = `EXISTS (
	SELECT 1 FROM publication_reconciliation_dirty_scope d
	WHERE d.output_epoch=r.output_epoch AND d.position_id=r.position_id
	AND to_jsonb(d.generation) > ` + publicationRefreshObservedGeneration + `
	AND d.generation <= r.requested_generation
	AND (d.scope IN ` + publicationAudioReconciliationScopes + `
		OR d.scope IN ('` + localReviewScope + `','` + musicbrainzMetadataReconciliationScope + `','` + providerRefreshReconciliationScope + `')))`

// Latent-only demand can run once this epoch has CURRENT. Ordinary demand can
// still be acknowledged if its visible first attempt was abandoned.
const publicationReconciliationCurrentSatisfied = `(NOT r.requires_current OR EXISTS (
	SELECT 1 FROM track_publication p WHERE p.position_id=r.position_id AND p.epoch=r.output_epoch))`

const selectPendingPublicationUpdates = `
	SELECT r.output_epoch,r.position_id,r.requested_generation AS observed_generation,
		COALESCE(a.operation_id,'00000000-0000-0000-0000-000000000000'::uuid) AS superseded_refresh_id
	FROM publication_reconciliation_request r
	JOIN publication_namespace_state ns ON ns.singleton=true AND ns.output_epoch=r.output_epoch
	LEFT JOIN track_publication_attempt a ON a.position_id=r.position_id
	LEFT JOIN operation o ON o.id=a.operation_id
	LEFT JOIN river_job j ON j.id=o.river_job_id
	WHERE r.requested_generation>r.reconciled_generation
	  AND ` + publicationReconciliationCurrentSatisfied + `
	  AND (a.operation_id IS NULL OR (
		a.epoch=r.output_epoch AND a.expected_generation IS NOT NULL AND a.prepared_candidate IS NULL
		AND a.execution_start->'native_result' IS NULL
		AND o.kind='publish_track_v1' AND o.state='failed'
		AND (j.id IS NULL OR j.state IN ('cancelled','discarded','completed'))
		AND a.frozen_inputs #> '{provider_tags,refresh,observed_generation}' > '0'::jsonb
		AND ` + publicationRefreshSupersedingDemand + `
		AND NOT EXISTS (SELECT 1 FROM publication_execution_claim claim
			WHERE claim.operation_id=a.operation_id AND claim.state<>'quiescent')
	  ))`

// ReadPendingPublicationUpdate returns the currently actionable generation for
// this position, or nil if it is absent, waiting for CURRENT, or blocked by an attempt.
func (repository *SetupManagerRepository) ReadPendingPublicationUpdate(
	ctx context.Context, epoch, position uuid.UUID,
) (*PendingPublicationUpdate, error) {
	if epoch == uuid.Nil || position == uuid.Nil {
		return nil, errors.New("read pending publication update: epoch and position are required")
	}
	var guard PendingPublicationUpdate
	err := repository.db.NewRaw(selectPendingPublicationUpdates+` AND r.output_epoch=? AND r.position_id=?`,
		epoch, position).Scan(ctx, &guard)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read pending publication update: %w", err)
	}
	return &guard, nil
}

// ListPendingPublicationUpdates catches up actionable work in the current epoch.
func (repository *SetupManagerRepository) ListPendingPublicationUpdates(ctx context.Context) ([]PendingPublicationUpdate, error) {
	var guards []PendingPublicationUpdate
	if err := repository.db.NewRaw(selectPendingPublicationUpdates+` ORDER BY r.position_id`).Scan(ctx, &guards); err != nil {
		return nil, fmt.Errorf("list pending publication updates: %w", err)
	}
	return guards, nil
}

func (guard PendingPublicationUpdate) validPendingUpdate() bool {
	return guard.OutputEpoch != uuid.Nil && guard.PositionID != uuid.Nil && guard.ObservedGeneration > 0
}

func pendingPublicationUpdateCurrent(ctx context.Context, tx bun.Tx, guard PendingPublicationUpdate) (bool, error) {
	if !guard.validPendingUpdate() {
		return false, errors.New("publication reconciliation requires a valid pending generation fence")
	}
	var actionable bool
	err := tx.NewRaw(`SELECT r.requested_generation=? AND r.reconciled_generation<r.requested_generation
		AND r.output_epoch=(SELECT output_epoch FROM publication_namespace_state WHERE singleton)
		AND `+publicationReconciliationCurrentSatisfied+`
		AND NOT EXISTS (SELECT 1 FROM track_publication_attempt a WHERE a.position_id=r.position_id)
		FROM publication_reconciliation_request r WHERE r.output_epoch=? AND r.position_id=?`,
		guard.ObservedGeneration, guard.OutputEpoch, guard.PositionID).Scan(ctx, &actionable)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return actionable, err
}
