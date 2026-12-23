package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// IncomingMatchAutomaticHistory projects only the latest retained automatic
// run, using its evaluation revision or captured group revision when unevaluated.
type IncomingMatchAutomaticHistory struct {
	Revision string                        `json:"revision"`
	Status   string                        `json:"status" enum:"not_started,unknown,running,no_results,no_layout,ambiguous,provider_unavailable,failed,review,unique,applied,apply_conflict"`
	Stages   []IncomingMatchAutomaticStage `json:"stages" nullable:"false"`
}

type IncomingMatchAutomaticStage struct {
	Stage  string `json:"stage" enum:"artist,catalog,releases,album,track,layout,apply"`
	Query  string `json:"query,omitempty"`
	Count  *int   `json:"count,omitempty" minimum:"0"`
	Reason string `json:"reason,omitempty" enum:"artist_not_fit,artist_search_no_results,catalog_no_results,no_candidates,no_layout,ambiguous,provider_unavailable,failed,apply_conflict,unique,applied"`
}

type incomingMatchAutomaticRun struct {
	ID                   uuid.UUID
	Revision             string
	Intent               string
	State                string
	ParentStage          string
	FailedProviderKind   string
	FailedProviderStage  string
	Decision             string
	NoQuery              bool
	FallbackReleaseCount *int
	ApplyOutcome         string
	ApplyFailed          bool
	ApplyStarted         bool
	HasPriorGeneration   bool
}

func readIncomingMatchAutomaticHistory(ctx context.Context, tx bun.Tx, groupID uuid.UUID) (*IncomingMatchAutomaticHistory, error) {
	var run incomingMatchAutomaticRun
	// A manual lookup can take over current_run_id. In that case retain the
	// latest surviving automatic target, never the manual run or its evaluation.
	err := tx.NewRaw(`SELECT COALESCE(latest.id,'00000000-0000-0000-0000-000000000000') AS id,
		COALESCE(evaluation.evaluation_revision, apply.evaluation_revision, latest.captured_group_revision, '') AS revision,
		COALESCE(latest.intent,'') AS intent, COALESCE(latest.state,'') AS state,
		COALESCE(parent.stage,'') AS parent_stage,
		COALESCE(failure.kind,'') AS failed_provider_kind, COALESCE(failure.stage,'') AS failed_provider_stage,
		COALESCE(evaluation.evaluation_evidence->'evaluation_decision'->>'outcome','') AS decision,
		COALESCE(evaluation.current_fallback_input->>'completion'='no_query',false) AS no_query,
		(SELECT NULLIF(count(DISTINCT release.id),0)
			FROM jsonb_array_elements(CASE WHEN jsonb_typeof(evaluation.current_fallback_input->'scored_stages')='array'
				THEN evaluation.current_fallback_input->'scored_stages' END) scored(witness)
			CROSS JOIN LATERAL jsonb_array_elements_text(CASE WHEN jsonb_typeof(scored.witness->'ranked_release_ids')='array'
				THEN scored.witness->'ranked_release_ids' END) release(id)
		) AS fallback_release_count,
		COALESCE(apply.outcome,'') AS apply_outcome, COALESCE(apply.state='failed',false) AS apply_failed,
		COALESCE(apply.started_at IS NOT NULL AND apply.state='running',false) AS apply_started,
		COALESCE(generation.high_water > 0,false) OR EXISTS (
			SELECT 1 FROM incoming_match_evaluation old WHERE old.group_id=groups.id
		) AS has_prior_generation
		FROM incoming_group groups
		LEFT JOIN incoming_matching_generation generation ON generation.group_id=groups.id
		LEFT JOIN LATERAL (
			SELECT run.id, run.operation_id, run.state, target.captured_group_revision,
				run.immutable_plan->>'intent' AS intent
			FROM matching_run_target target JOIN matching_run run ON run.id=target.run_id
			WHERE target.group_id=groups.id AND run.immutable_plan->>'mode'='automatic'
			ORDER BY (run.id IS NOT DISTINCT FROM generation.current_run_id) DESC, target.target_generation DESC
			LIMIT 1
		) latest ON true
		LEFT JOIN operation parent ON parent.id=latest.operation_id
		LEFT JOIN LATERAL (
			SELECT child.kind, child.stage FROM matching_provider_dependency dependency
			JOIN operation child ON child.id=dependency.request_id
			WHERE dependency.parent_run_id=latest.id
				AND (dependency.parent_failure_at IS NOT NULL OR
					(parent.stage=? AND child.stage=? AND dependency.terminal_outcome='failed'))
				AND child.state='failed' AND `+matchingUnreplacedProviderDependency+`
			ORDER BY dependency.parent_failure_at DESC NULLS LAST, dependency.request_id LIMIT 1
		) failure ON latest.state='failed'
		LEFT JOIN incoming_match_evaluation evaluation ON evaluation.group_id=groups.id AND evaluation.target_run_id=latest.id
		LEFT JOIN LATERAL (
			SELECT request.evaluation_revision, receipt.outcome, op.state, op.started_at
			FROM matching_apply_request request
			LEFT JOIN operation op ON op.id=request.apply_operation_id
			LEFT JOIN matching_apply_receipt receipt ON receipt.apply_operation_id=request.apply_operation_id
				AND receipt.group_id=request.group_id
			WHERE request.group_id=groups.id AND request.parent_run_id=latest.id
				AND (evaluation.evaluation_revision IS NULL OR request.evaluation_revision=evaluation.evaluation_revision)
			ORDER BY request.created_at DESC, request.apply_operation_id DESC LIMIT 1
		) apply ON true
		WHERE groups.id=?`, matchingLocalFallbackPendingStage, MusicBrainzUnavailableStage, groupID).Scan(ctx, &run)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read automatic matching run: %w", err)
	}
	history := &IncomingMatchAutomaticHistory{
		Revision: run.Revision, Status: "unknown", Stages: []IncomingMatchAutomaticStage{},
	}
	if run.ID == uuid.Nil {
		if !run.HasPriorGeneration {
			history.Status = "not_started"
		}
		return history, nil
	}

	if run.Intent == "automatic_fallback_acquisition" {
		err = readAutomaticFallbackHistory(ctx, tx, run, history)
	} else {
		err = readAutomaticArtistHistory(ctx, tx, run, history)
	}
	if err != nil {
		return nil, err
	}
	history.finish(run)
	return history, nil
}

func readAutomaticArtistHistory(ctx context.Context, tx bun.Tx, run incomingMatchAutomaticRun, history *IncomingMatchAutomaticHistory) error {
	var stages []IncomingMatchAutomaticStage
	// With multiple searches, only a uniquely attributed dependency can
	// supply both the query and the accepted result count.
	err := tx.NewRaw(`WITH phases AS (
		SELECT revision, phase, input, output, response_provenance FROM matching_acquisition_phase WHERE run_id=?
	), provider AS (
		SELECT dependency.request_id AS id, COALESCE(child.kind, dependency.accepted_artist_response->>'kind') AS kind,
			dependency.cache_key, COALESCE(child.input_snapshot->>'query',
				regexp_replace(dependency.cache_key,'^artist-search:[0-9]+:[0-9]+:','')) AS query,
			child.started_at IS NOT NULL OR dependency.terminal_outcome IS NOT NULL AS attempted,
			dependency.accepted_artist_response->'payload' AS payload
		FROM matching_provider_dependency dependency
		LEFT JOIN operation child ON child.id=dependency.request_id
		WHERE dependency.parent_run_id=?
	), artist_search AS (
		SELECT query, CASE WHEN jsonb_typeof(payload->'artists')='array'
			THEN jsonb_array_length(payload->'artists') END AS count
		FROM (
			SELECT search.*, count(*) OVER () AS searches,
				count(*) FILTER (WHERE confirmed) OVER () AS confirmed_searches
			FROM (
				SELECT provider.*, EXISTS (
					SELECT 1 FROM phases CROSS JOIN LATERAL jsonb_array_elements(response_provenance) AS proof(entry)
					WHERE proof.entry->>'request_id'=provider.id::text AND proof.entry->>'cache_key'=provider.cache_key
				) AS confirmed
				FROM provider WHERE kind='provider_artist_search'
			) search
		) ranked
		WHERE searches=1 OR (confirmed_searches=1 AND confirmed)
	)
	SELECT stage, query, count, reason FROM (
		SELECT 1 AS position, 'artist' AS stage,
			COALESCE(artist_search.query,'') AS query, artist_search.count,
			COALESCE(outcome.reason, '') AS reason
		FROM (SELECT (SELECT output->>'reason' FROM phases
			WHERE phase='waiting_policy' AND output->>'reason' IN ('artist_search_no_results','artist_not_fit')
			ORDER BY revision DESC LIMIT 1) AS reason) outcome
		LEFT JOIN artist_search ON true
		WHERE outcome.reason IS NOT NULL OR EXISTS (SELECT 1 FROM provider WHERE
			(kind='provider_artist_search' OR kind='provider_artist_lookup') AND attempted)
			OR EXISTS (SELECT 1 FROM phases WHERE phase='artist_card_lookup')
		UNION ALL
		SELECT 2, 'catalog', '',
			CASE WHEN outcome.reason='catalog_no_results' THEN 0 ELSE COALESCE(
				(SELECT jsonb_array_length(payload->'ReleaseKeys') FROM provider WHERE kind='provider_artist_release_browse'
					AND jsonb_typeof(payload->'ReleaseKeys')='array' LIMIT 1),
				(SELECT (doc->>'catalog_count')::int FROM (
					SELECT revision, CASE WHEN phase='artist_release_headers' THEN input ELSE output END AS doc
					FROM phases WHERE phase IN ('artist_release_headers','artist_catalog_page')
				) catalog WHERE doc->'complete'='true'::jsonb AND jsonb_typeof(doc->'catalog_count')='number'
				ORDER BY revision DESC LIMIT 1)) END,
			COALESCE(outcome.reason, '')
		FROM (SELECT (SELECT output->>'reason' FROM phases
			WHERE phase='waiting_policy' AND output->>'reason' IN ('catalog_no_results','no_candidates')
			ORDER BY revision DESC LIMIT 1) AS reason) outcome
		WHERE outcome.reason IS NOT NULL OR EXISTS (SELECT 1 FROM provider WHERE kind='provider_artist_release_browse' AND attempted)
			OR EXISTS (SELECT 1 FROM phases WHERE phase='artist_release_headers')
		UNION ALL
		SELECT 3, 'releases', '', (SELECT jsonb_array_length(input->'ranked_release_ids') FROM phases
			WHERE phase='release_hydration' AND jsonb_typeof(input->'ranked_release_ids')='array'
			ORDER BY revision DESC LIMIT 1), ''
		WHERE EXISTS (SELECT 1 FROM phases WHERE phase IN ('artist_release_headers','release_hydration'))
			OR EXISTS (SELECT 1 FROM provider WHERE kind IN ('provider_release_lookup','provider_recording_lookup') AND attempted)
		UNION ALL
		SELECT 3+receipt.ordinality,
			CASE split_part(entry->>'key',':',1)
				WHEN 'release-search' THEN 'album' WHEN 'artist-search' THEN 'artist' ELSE 'track' END,
			regexp_replace(entry->>'key','^[a-z]+-search:0:[0-9]+:',''),
			(entry->>'count')::int, ''
		FROM phases CROSS JOIN LATERAL jsonb_array_elements(output->'recovery'->'receipts')
			WITH ORDINALITY AS receipt(entry,ordinality)
		WHERE entry->>'stage'<>'initial' AND split_part(entry->>'key',':',1)
			IN ('artist-search','release-search','recording-search')
		UNION ALL
		SELECT 100, 'releases', '', jsonb_array_length(output->'recovery'->'shortlist'), ''
		FROM phases WHERE phase='artist_recovery'
	) stages ORDER BY position`, run.ID, run.ID).Scan(ctx, &stages)
	if err != nil {
		return fmt.Errorf("read automatic artist history: %w", err)
	}
	for i := range stages {
		if stages[i].Stage == "releases" && stages[i].Count != nil && *stages[i].Count == 0 {
			stages[i].Reason = "no_candidates"
		}
	}
	history.Stages = append(history.Stages, stages...)
	return nil
}

func readAutomaticFallbackHistory(ctx context.Context, tx bun.Tx, run incomingMatchAutomaticRun, history *IncomingMatchAutomaticHistory) error {
	var stages []IncomingMatchAutomaticStage
	// Recording searches retain their full query under track rather than
	// reporting two requests.
	err := tx.NewRaw(`SELECT CASE COALESCE(fact.fact->'stage'->>'kind',registration.kind)
			WHEN 'album' THEN 'album' WHEN 'artist_releases' THEN 'album' WHEN 'provider_release_search' THEN 'album'
			WHEN 'release_id' THEN 'album' WHEN 'provider_release_lookup' THEN 'album' ELSE 'track' END AS stage,
		COALESCE(fact.fact->'stage'->>'query',registration.canonical_input->>'query',registration.canonical_input->>'mbid','') AS query,
		CASE WHEN jsonb_typeof(fact.fact->'result'->'hits')='array'
			THEN jsonb_array_length(fact.fact->'result'->'hits') END AS count,
		CASE WHEN child.state='failed' AND dependency.parent_failure_at IS NOT NULL THEN
			CASE WHEN child.stage=? THEN 'provider_unavailable' ELSE 'failed' END
			WHEN fact.fact->'result'->'release_ids'='[]'::jsonb THEN 'no_candidates' ELSE '' END AS reason
		FROM (SELECT * FROM matching_fallback_request_registration WHERE run_id=?) registration
		FULL JOIN (SELECT * FROM matching_fallback_stage_fact WHERE run_id=?) fact ON fact.stage_index=registration.stage_index
		LEFT JOIN operation child ON child.id=registration.request_id
		LEFT JOIN matching_provider_dependency dependency ON dependency.parent_run_id=registration.run_id
			AND dependency.request_id=registration.request_id
		WHERE child.started_at IS NOT NULL OR dependency.terminal_outcome IS NOT NULL OR fact.run_id IS NOT NULL
		ORDER BY COALESCE(fact.stage_index,registration.stage_index)`, MusicBrainzUnavailableStage, run.ID, run.ID).Scan(ctx, &stages)
	if err != nil {
		return fmt.Errorf("read automatic fallback history: %w", err)
	}
	history.Stages = append(history.Stages, stages...)
	if run.FallbackReleaseCount != nil {
		history.Stages = append(history.Stages, IncomingMatchAutomaticStage{Stage: "releases", Count: run.FallbackReleaseCount})
	}
	return nil
}

func (history *IncomingMatchAutomaticHistory) finish(run incomingMatchAutomaticRun) {
	switch run.State {
	case "queued", "running", "waiting_provider":
		history.Status = "running"
	case "waiting_policy":
		history.Status = "review"
	}
	fallback := run.Intent == "automatic_fallback_acquisition"
	allNoCandidates := fallback && len(history.Stages) > 0
	allEmpty := allNoCandidates
	var noShortlist bool
	for _, stage := range history.Stages {
		allNoCandidates = allNoCandidates && stage.Reason == "no_candidates"
		allEmpty = allEmpty && stage.Count != nil && *stage.Count == 0
		noShortlist = noShortlist || (stage.Stage == "releases" && stage.Reason == "no_candidates")
		switch stage.Reason {
		case "artist_not_fit":
			history.Status = "review"
		case "artist_search_no_results", "catalog_no_results", "no_candidates":
			if run.State == "waiting_policy" && !fallback {
				history.Status = "no_results"
			}
		}
	}
	switch run.Decision {
	case "unique":
		history.addOutcome("layout", "unique")
	case "tie":
		history.addOutcome("layout", "ambiguous")
	case "infeasible":
		switch {
		case run.NoQuery:
			history.Status = "review"
		case (allNoCandidates && allEmpty) || noShortlist:
			history.Status = "no_results"
		case allNoCandidates:
			// A recording search can return hits without associated releases.
			history.Status = "review"
		default:
			history.addOutcome("layout", "no_layout")
		}
	case "review":
		if history.Status != "no_results" {
			history.Status = "review"
		}
	}
	if run.State == "failed" {
		history.Status = "failed"
		if run.FailedProviderStage == MusicBrainzUnavailableStage ||
			run.ParentStage == matchingLocalFallbackPendingStage || run.ParentStage == MusicBrainzUnavailableStage {
			history.Status = "provider_unavailable"
		}
		switch run.FailedProviderKind {
		case "provider_artist_search", "provider_artist_lookup":
			history.markProviderFailure("artist")
		case "provider_artist_release_browse":
			history.markProviderFailure("catalog")
		case "provider_release_lookup", "provider_recording_lookup":
			history.markProviderFailure("releases")
		}
	}
	switch {
	case run.ApplyOutcome == "applied":
		history.addOutcome("apply", "applied")
	case run.ApplyOutcome == "review_required" || run.ApplyOutcome == "stale":
		history.addOutcome("apply", "apply_conflict")
	case run.ApplyFailed:
		history.addOutcome("apply", "failed")
	case run.ApplyStarted:
		history.Stages = append(history.Stages, IncomingMatchAutomaticStage{Stage: "apply"})
		history.Status = "running"
	}
}

func (history *IncomingMatchAutomaticHistory) markProviderFailure(stage string) {
	for i := range history.Stages {
		if history.Stages[i].Stage == stage {
			history.Stages[i].Reason = history.Status
			return
		}
	}
	history.Stages = append(history.Stages, IncomingMatchAutomaticStage{Stage: stage, Reason: history.Status})
}

func (history *IncomingMatchAutomaticHistory) addOutcome(stage, reason string) {
	history.Stages = append(history.Stages, IncomingMatchAutomaticStage{Stage: stage, Reason: reason})
	history.Status = reason
}
