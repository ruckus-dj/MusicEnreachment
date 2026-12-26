package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

const MusicBrainzUnavailableStage = "provider_temporarily_unavailable"

// matchingLocalFallbackPendingStage is written on the exact failed parent
// operation that also issued the dedicated outage fallback generation. It is
// never a generic failure stage: consumers require it together with the exact
// original-generation-plus-one request.
const matchingLocalFallbackPendingStage = "local_fallback_pending"

// The caller holds the generation lock and has checked that no newer request
// supersedes the failed run's reconciliation generation.
func requestMatchingOutageFallback(ctx context.Context, tx bun.Tx, operationID, groupID uuid.UUID) error {
	// A lower-priority outage cannot start another publication generation.
	var applied bool
	if err := tx.NewRaw(`SELECT COALESCE(catalog_apply_receipt->>'generation'=requested_generation::text,false)
		FROM incoming_matching_generation WHERE group_id=? FOR UPDATE`, groupID).Scan(ctx, &applied); err != nil || applied {
		return err
	}
	outage, err := currentMatchingMusicBrainzOutage(ctx, tx, groupID)
	if err != nil || outage != operationID {
		return err
	}
	if err := RequestIncomingMatchingReconciliationWith(ctx, tx, []uuid.UUID{groupID}); err != nil {
		return fmt.Errorf("fail matching delivery: request local fallback: %w", err)
	}
	if err := recordScanPipelineMatchingFollowup(ctx, tx, operationID, groupID); err != nil {
		return err
	}
	if _, err := tx.NewRaw(operationWriteSQL(`UPDATE operation SET stage=? WHERE id=?`), matchingLocalFallbackPendingStage, operationID).Exec(ctx); err != nil {
		return fmt.Errorf("fail matching delivery: record local fallback obligation: %w", err)
	}
	return nil
}

// currentMatchingMusicBrainzOutage identifies the failed automatic run that
// owns this group's request. Only terminal failures of registered MusicBrainz
// deliveries can establish an outage, not missing configuration or empty hits.
func currentMatchingMusicBrainzOutage(ctx context.Context, db bun.IDB, groupID uuid.UUID) (uuid.UUID, error) {
	var runID uuid.UUID
	err := db.NewRaw(`SELECT run.id
		FROM incoming_matching_generation generation
		JOIN matching_run run ON run.id=generation.current_run_id
		JOIN matching_run_target target ON target.run_id=run.id AND target.group_id=generation.group_id
		JOIN matching_acquisition acquisition ON acquisition.run_id=run.id AND acquisition.intent_version IN (2,3)
		JOIN operation parent ON parent.id=run.operation_id
		JOIN incoming_group groups ON groups.id=generation.group_id
		JOIN app_setting config ON config.setting_name='musicbrainz_config_identity'
			AND config.setting_value=run.provider_configuration_identity
		LEFT JOIN incoming_group_matching_authority authority ON authority.group_id=groups.id
		WHERE groups.id=? AND NOT groups.manual
			AND COALESCE(authority.mode,'automatic')='automatic'
			AND COALESCE(authority.revision,0)=target.authority_revision
			AND groups.revision=target.captured_group_revision
			AND generation.high_water=target.target_generation
			AND run.immutable_plan->>'mode'='automatic'
			AND run.state='failed' AND parent.state='failed' AND run.quiesced_at IS NULL
			AND acquisition.current_phase <> ?
			AND (EXISTS (
				SELECT 1 FROM matching_provider_dependency dependency
				JOIN operation child ON child.id=dependency.request_id
				WHERE dependency.parent_run_id=run.id
					AND dependency.terminal_outcome='failed'
					AND `+matchingUnreplacedProviderDependency+`
					AND child.state='failed' AND child.stage=?
					AND child.provider_source_id=run.provider_source_id
					AND child.provider_configuration_identity=run.provider_configuration_identity
					AND (acquisition.current_phase<>'fallback_current_wait'
						OR (dependency.parent_failure_at IS NOT NULL AND child.kind IN ('provider_release_search','provider_recording_search','provider_release_lookup')))
			) OR EXISTS (
				SELECT 1 FROM matching_acquisition_phase phase
				WHERE phase.run_id=run.id AND phase.revision=acquisition.revision
					AND acquisition.intent_version=3 AND acquisition.current_phase='fallback_current_wait'
					AND phase.phase=acquisition.current_phase
					AND phase.output->>'reason'='provider_unavailable'
					AND phase.output->>'operation_attempt'=parent.attempt::text
					AND phase.input->>'artist_operation_attempt'=parent.attempt::text
					AND phase.output->>'execution_epoch'=run.execution_epoch::text
					AND phase.output->>'artist_job_id'=phase.input->>'artist_job_id'
					AND phase.output->>'attempt' IS NOT NULL AND phase.output->>'attempted_at' IS NOT NULL
					AND acquisition.intent->'fallback_query_plan'->'stages'->((phase.input->>'stage_index')::int)->>'kind'='artist_catalog'
			))
			AND NOT EXISTS (
				SELECT 1 FROM matching_provider_dependency dependency
				JOIN operation child ON child.id=dependency.request_id
				WHERE dependency.parent_run_id=run.id
					AND dependency.terminal_outcome='failed'
					AND `+matchingUnreplacedProviderDependency+`
					AND (child.stage IS DISTINCT FROM ? OR child.state IS DISTINCT FROM 'failed')
			)`, groupID, MatchingAcquisitionArtistRecordingHydration,
		MusicBrainzUnavailableStage, MusicBrainzUnavailableStage).Scan(ctx, &runID)
	if errors.Is(err, sql.ErrNoRows) {
		return uuid.Nil, nil
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("read current MusicBrainz matching outage: %w", err)
	}
	return runID, nil
}

func (repository *IncomingMatchCandidateRepository) CurrentMatchingMusicBrainzOutage(ctx context.Context, groupID uuid.UUID) (uuid.UUID, error) {
	return currentMatchingMusicBrainzOutage(ctx, repository.db, groupID)
}

// currentMatchingMusicBrainzOutageFallback identifies the failed automatic run
// that owns one outage-specific pending generation. The parent must carry the
// explicit local_fallback_pending marker written with the dedicated generation
// bump, and requestedGeneration must be exactly the run target's admission
// generation plus one. A later independent request therefore cannot consume the
// stale outage: its generation no longer matches, and ordinary reconciliation
// runs when it is requested.
func currentMatchingMusicBrainzOutageFallback(ctx context.Context, db bun.IDB, groupID uuid.UUID, requestedGeneration int64) (uuid.UUID, error) {
	if requestedGeneration < 1 {
		return uuid.Nil, nil
	}
	runID, err := currentMatchingMusicBrainzOutage(ctx, db, groupID)
	if err != nil || runID == uuid.Nil {
		return uuid.Nil, err
	}
	var evidence struct {
		Stage                    string `bun:"stage"`
		ReconciliationGeneration *int64 `bun:"reconciliation_generation"`
	}
	if err := db.NewRaw(`SELECT parent.stage, target.reconciliation_generation
		FROM matching_run run
		JOIN operation parent ON parent.id=run.operation_id
		JOIN matching_run_target target ON target.run_id=run.id AND target.group_id=?
		WHERE run.id=?`, groupID, runID).Scan(ctx, &evidence); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return uuid.Nil, nil
		}
		return uuid.Nil, fmt.Errorf("read MusicBrainz matching outage fallback evidence: %w", err)
	}
	if evidence.Stage != matchingLocalFallbackPendingStage || evidence.ReconciliationGeneration == nil ||
		*evidence.ReconciliationGeneration < 1 || *evidence.ReconciliationGeneration == math.MaxInt64 ||
		*evidence.ReconciliationGeneration+1 != requestedGeneration {
		return uuid.Nil, nil
	}
	return runID, nil
}

// CurrentMatchingMusicBrainzOutageFallback returns the failed automatic run that
// owns this exact outage-specific request generation, or uuid.Nil when the
// group's pending generation is not the dedicated fallback generation.
func (repository *IncomingMatchCandidateRepository) CurrentMatchingMusicBrainzOutageFallback(ctx context.Context, groupID uuid.UUID, requestedGeneration int64) (uuid.UUID, error) {
	if repository == nil || repository.db == nil {
		return uuid.Nil, errors.New("matching outage fallback evidence is unavailable")
	}
	return currentMatchingMusicBrainzOutageFallback(ctx, repository.db, groupID, requestedGeneration)
}
