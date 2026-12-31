package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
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
	if scheduled, err := scheduledMusicBrainzRun(ctx, tx, operationID); err != nil {
		return err
	} else if scheduled {
		return deferScheduledOutageTx(ctx, tx, operationID, groupID)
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

// A failed browse or an expired wait is not a provider verdict. Only the
// terminal execution of a required direct lookup in the current manifest
// qualifies. Keep the same proof when reading the fallback after River cleanup.
const requiredRecordingOutageSQL = `child.kind='provider_recording_lookup'
	AND child.provider_cache_key=dependency.cache_key
	AND dependency.cache_key='recording-lookup:' || (child.input_snapshot->>'mbid')
	AND NOT dependency.current_calculation_recording_used
	AND NOT EXISTS (SELECT 1 FROM catalog_policy WHERE code='musicbrainz' AND NOT enabled)
	AND EXISTS (SELECT 1 FROM operation_delivery_diagnostic diagnostic
		WHERE diagnostic.operation_id=child.id AND diagnostic.operation_attempt=child.attempt
		AND diagnostic.river_job_id=child.river_job_id AND diagnostic.provider_execution_epoch=child.provider_execution_epoch
		AND diagnostic.business_failed AND diagnostic.terminal_failure AND diagnostic.musicbrainz_attempts>=?
		AND ((diagnostic.facts->>'delivery_reason' IN ('provider_unavailable','network_error')
				AND COALESCE(diagnostic.facts->>'delivery_http_status','0')='0')
			OR (diagnostic.facts->>'delivery_reason'='http_status'
				AND diagnostic.facts->>'delivery_http_status' IN ('500','502','503','504'))))
	AND EXISTS (SELECT 1 FROM matching_acquisition_phase phase
		JOIN matching_acquisition_phase cursor_phase ON cursor_phase.run_id=phase.run_id
		WHERE phase.run_id=run.id AND cursor_phase.revision=acquisition.revision AND cursor_phase.phase=acquisition.current_phase
		AND ((acquisition.intent_version=2 AND phase.phase='artist_recording_hydration'
				AND (phase.revision=acquisition.revision OR (cursor_phase.phase='artist_current_calculation'
					AND cursor_phase.output->'recording_wave'=to_jsonb(phase.revision)
					AND cursor_phase.output->'reconsider_until'=phase.output->'recording_hydration_deadline')))
			OR (acquisition.intent_version=3 AND phase.phase='fallback_current_wait' AND phase.revision=acquisition.revision
				-- At the final cursor the live read revisits every earlier stage.
				-- The output identifies the stage that actually required this lookup.
				AND phase.output->>'stage_index' ~ '^(0|[1-9][0-9]*)$'
				AND (phase.input->'stage_index'=phase.output->'stage_index'
					OR (phase.input->'stage_index'=to_jsonb(jsonb_array_length(acquisition.intent#>'{fallback_query_plan,stages}')-1)
						AND phase.output->'stage_index'<phase.input->'stage_index'))))
		AND phase.output->'recording_lookups' @> jsonb_build_array(
			jsonb_build_object('request_id',child.id,'recording_id',child.input_snapshot->>'mbid')))`

// Both callers hold the current source and target locks and have just re-read
// the missing cards. Attribute the failure and issue N+1 in the same commit.
func (owner *currentArtistRoute) failRequiredRecordingOutage(ctx context.Context, tx bun.Tx, client RiverInserter,
	groupID, sourceID uuid.UUID, missing []string, stage *int, deadline time.Time,
) (bool, error) {
	runID := owner.operation.ID
	var requestID uuid.UUID
	var recordingID string
	err := tx.NewRaw(`SELECT child.id,child.input_snapshot->>'mbid'
		FROM matching_run run JOIN matching_acquisition acquisition ON acquisition.run_id=run.id
		JOIN matching_provider_dependency dependency ON dependency.parent_run_id=run.id
		JOIN operation child ON child.id=dependency.request_id
		WHERE run.id=? AND run.provider_source_id=? AND acquisition.revision=? AND acquisition.current_phase=?
		AND child.provider_source_id=run.provider_source_id AND child.provider_configuration_identity=run.provider_configuration_identity
		AND child.state='failed' AND child.stage=? AND dependency.terminal_outcome='failed'
		AND dependency.parent_failure_at IS NULL AND dependency.settled_at<=?
		AND child.input_snapshot->>'mbid' IN (?) AND `+matchingUnreplacedProviderDependency+`
		AND `+requiredRecordingOutageSQL+`
		AND (?::int IS NULL OR EXISTS (SELECT 1 FROM matching_acquisition_phase phase
			WHERE phase.run_id=run.id AND phase.revision=acquisition.revision AND phase.output->'stage_index'=to_jsonb(?::int)))
		ORDER BY child.id LIMIT 1`, runID, sourceID, owner.cursor.revision, owner.cursor.phase,
		MusicBrainzUnavailableStage, deadline, bun.List(missing), MusicBrainzLookupAttemptLimit, stage, stage).Scan(ctx, &requestID, &recordingID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	generation, err := lockCurrentFallbackGeneration(ctx, tx, runID, groupID)
	if err != nil || !generation.Owned || !generation.CurrentRequest {
		return false, err
	}
	now := time.Now().UTC()
	next := currentArtistTransition{state: "failed", failure: matchingRecordingFailureMessage(recordingID, ""),
		facts: deliverydiagnostic.Facts{Reason: "provider_unavailable", Role: deliverydiagnostic.RoleProviderResponse,
			RetryCondition: deliverydiagnostic.RetryProviderAvailable, NextStep: deliverydiagnostic.NextWait}}
	if err := owner.transition(ctx, tx, client, next, now); err != nil {
		return false, err
	}
	if err := writeCurrentMatchingAuthorityRow(ctx, tx, artistSearchDependencyMutation, "attribute required recording outage",
		`UPDATE matching_provider_dependency SET parent_failure_at=? WHERE parent_run_id=? AND request_id=?
		AND terminal_outcome='failed' AND parent_failure_at IS NULL`, now, runID, requestID); err != nil {
		return false, err
	}
	return true, requestMatchingOutageFallback(ctx, tx, runID, groupID)
}

// currentMatchingMusicBrainzOutage identifies the failed automatic run that
// owns this group's request. Only terminal failures of registered MusicBrainz
// deliveries can establish an outage, not missing configuration or empty hits.
// Unlike ordinary input invalidation this also grants Local settlement.
// Keep the original composition guard even after a return to automatic:
// an unconsumable outage generation would reopen the same failed search.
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
			AND (EXISTS (
				SELECT 1 FROM matching_provider_dependency dependency
				JOIN operation child ON child.id=dependency.request_id
				WHERE dependency.parent_run_id=run.id
					AND dependency.terminal_outcome='failed'
					AND `+matchingUnreplacedProviderDependency+`
					AND child.state='failed' AND child.stage=?
					AND child.provider_source_id=run.provider_source_id
					AND child.provider_configuration_identity=run.provider_configuration_identity
					AND ((child.kind<>'provider_recording_lookup' AND acquisition.current_phase<>?
						AND (acquisition.current_phase<>'fallback_current_wait'
							OR (dependency.parent_failure_at IS NOT NULL AND child.kind IN ('provider_release_search','provider_recording_search','provider_release_lookup'))))
						OR (dependency.parent_failure_at=parent.finished_at AND parent.stage IN ('failed','local_fallback_pending')
							AND `+requiredRecordingOutageSQL+`))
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
			)`, groupID, MusicBrainzUnavailableStage, MatchingAcquisitionArtistRecordingHydration,
		MusicBrainzLookupAttemptLimit, MusicBrainzUnavailableStage).Scan(ctx, &runID)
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
