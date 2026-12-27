package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

var ErrMandatoryArtistSearchParentRetry = errors.New("retry the parent matching evaluation instead of its required artist search")

const matchingArtistSearchRetryWaitStage = "waiting_required_artist_search_retry"

type mandatoryArtistSearchRetryArgs struct {
	OperationID uuid.UUID `json:"operation_id"`
}

func (mandatoryArtistSearchRetryArgs) Kind() string { return "provider_fetch_v1" }

// This is an unlocked routing read, not retry authority. A missing or
// mismatched dependency must not route a known failed child to generic retry.
func readMandatoryArtistSearchRetryCandidate(ctx context.Context, tx bun.Tx, parentID uuid.UUID) (uuid.UUID, bool, error) {
	var requestID string
	err := tx.NewRaw(`SELECT COALESCE(acquisition.intent->'initial_provider_inputs'->0->>'operation_id','')
		FROM matching_run run
		JOIN operation parent ON parent.id=run.operation_id
		JOIN matching_acquisition acquisition ON acquisition.run_id=run.id
		WHERE run.id=? AND parent.id=run.id AND parent.state='failed' AND run.state='failed'
		AND run.immutable_plan->>'intent'='automatic_artist_acquisition'
		AND acquisition.current_phase='admitted'
		AND (EXISTS (SELECT 1 FROM matching_provider_dependency edge
			WHERE edge.parent_run_id=run.id AND edge.terminal_outcome='failed')
			OR EXISTS (SELECT 1 FROM operation child
				WHERE child.id::text=acquisition.intent->'initial_provider_inputs'->0->>'operation_id'
				AND child.mandatory_artist_search AND child.state='failed'))`, parentID).Scan(ctx, &requestID)
	if errors.Is(err, sql.ErrNoRows) {
		return uuid.Nil, false, nil
	}
	if err != nil {
		return uuid.Nil, false, fmt.Errorf("route mandatory artist search retry: %w", err)
	}
	childID, err := uuid.Parse(requestID)
	if err != nil || childID.String() != requestID || childID == uuid.Nil {
		return uuid.Nil, false, ErrMandatoryArtistSearchStale
	}
	return childID, true, nil
}

func (repository *SetupManagerRepository) retryMandatoryArtistSearch(
	ctx context.Context, tx bun.Tx, client RiverInserter, parentID, childID uuid.UUID,
) (*Operation, error) {
	scope, err := observeMandatoryArtistSearchCapture(ctx, tx, childID)
	if err != nil {
		return nil, err
	}
	if scope == nil || scope.RunID != parentID || scope.ParentID != parentID || scope.Outcome.String != "failed" {
		return nil, ErrMandatoryArtistSearchStale
	}
	child := scope.Operation
	parent := new(Operation)
	if err := tx.NewSelect().Model(parent).ColumnExpr("operation.*").Where("id=?", parentID).Scan(ctx); err != nil {
		return nil, fmt.Errorf("observe failed matching parent: %w", err)
	}
	if child.State != "failed" || child.FinishedAt == nil || child.RiverJobID == nil ||
		parent.State != "failed" || parent.FinishedAt == nil || parent.RiverJobID == nil {
		return nil, ErrMandatoryArtistSearchStale
	}
	var witnessed bool
	if err := tx.NewRaw(`SELECT NOT EXISTS (
			SELECT 1 FROM incoming_grouping_state WHERE singleton AND needs_refresh
		) AND EXISTS (
			SELECT 1 FROM matching_run run
			JOIN matching_provider_dependency edge ON edge.parent_run_id=run.id
			JOIN matching_delivery delivery ON delivery.run_id=run.id AND delivery.river_job_id=run.current_river_job_id
			WHERE run.id=? AND run.fence_version=2 AND run.state='failed'
			AND run.active_river_job_id IS NULL AND run.active_river_attempt IS NULL AND run.active_execution_epoch IS NULL
			AND delivery.river_job_id=? AND delivery.operation_attempt=? AND delivery.consumed_at IS NOT NULL
			AND edge.request_id=? AND edge.terminal_outcome='failed' AND edge.parent_failure_at=?
		) AND NOT EXISTS (
			SELECT 1 FROM matching_provider_dependency other
			WHERE other.parent_run_id=? AND other.request_id<>?
		)`, parent.ID, *parent.RiverJobID, parent.Attempt, child.ID, *parent.FinishedAt,
		parent.ID, child.ID).Scan(ctx, &witnessed); err != nil {
		return nil, fmt.Errorf("validate mandatory artist search parent failure: %w", err)
	}
	if !witnessed {
		return nil, ErrMandatoryArtistSearchStale
	}
	for _, operation := range []*Operation{parent, child} {
		if err := preserveScanPipelineOperationEnd(ctx, tx, operation); err != nil {
			return nil, err
		}
	}
	if err := CheckCatalogEnabled(ctx, tx, "musicbrainz"); err != nil {
		return nil, err
	}
	opts, err := scheduledMusicBrainzOpts(ctx, tx, parentID, MusicBrainzFetchOpts(scope.Source.Endpoint, nil))
	if err != nil {
		return nil, err
	}
	inserted, err := client.InsertTx(ctx, tx.Tx, mandatoryArtistSearchRetryArgs{OperationID: child.ID}, opts)
	if err != nil {
		return nil, fmt.Errorf("enqueue mandatory artist search retry: %w", err)
	}
	if inserted == nil || inserted.Job == nil || inserted.Job.ID < 1 || inserted.Job.ID == *child.RiverJobID {
		return nil, errors.New("enqueue mandatory artist search retry: River returned an invalid delivery")
	}
	result, err := tx.NewRaw(operationWriteSQL(`UPDATE operation SET state='queued', stage='queued', attempt=attempt+1,
		river_job_id=?, safe_error=NULL, started_at=NULL, finished_at=NULL, bytes_completed=0, bytes_total=NULL,
		provider_delivery_claimed_at=NULL, provider_execution_epoch=provider_execution_epoch+1,
		mandatory_artist_search_attempts=0, mandatory_artist_search_retry_at=NULL,
		mandatory_artist_search_last_charged_epoch=NULL, updated_at=clock_timestamp()
		`+mandatoryArtistSearchCASWhere+` AND finished_at=?`),
		append(append([]any{inserted.Job.ID}, mandatoryArtistSearchCASArgs(child)...), child.FinishedAt)...).Exec(ctx)
	if err != nil {
		return nil, fmt.Errorf("advance mandatory artist search attempt: %w", err)
	}
	if err := requireRowsAffected(result, 1, "advance mandatory artist search attempt"); err != nil {
		return nil, err
	}
	// Retain the previous receipt as evidence. Its attempt cannot authorize
	// this child, and only a fresh accepted response may replace it.
	result, err = artistSearchWrite(tx, artistSearchDependencyMutation, `UPDATE matching_provider_dependency SET terminal_outcome=NULL, settled_at=NULL,
		parent_failure_at=NULL
		WHERE parent_run_id=? AND request_id=? AND terminal_outcome='failed' AND parent_failure_at=?
		AND cache_key=? AND accepted_artist_response IS NOT DISTINCT FROM ?::jsonb`,
		parent.ID, child.ID, *parent.FinishedAt, child.ProviderCacheKey, scope.Receipt).Exec(ctx)
	if err != nil {
		return nil, fmt.Errorf("reopen mandatory artist search dependency: %w", err)
	}
	if err := requireRowsAffected(result, 1, "reopen mandatory artist search dependency"); err != nil {
		return nil, err
	}

	// Do not queue a matching job that can only rediscover a pending search.
	// The exact child settlement is the sole producer of the next parent wake.
	result, err = artistSearchWrite(tx, artistSearchRunMutation, `UPDATE matching_run SET state='waiting_provider', execution_epoch=execution_epoch+1,
		current_river_job_id=NULL, updated_at=clock_timestamp() WHERE id=? AND state='failed'
		AND current_river_job_id=? AND active_river_job_id IS NULL AND active_river_attempt IS NULL
		AND active_execution_epoch IS NULL AND quiesced_at IS NULL`, parent.ID, parent.RiverJobID).Exec(ctx)
	if err != nil {
		return nil, fmt.Errorf("park matching parent for mandatory artist search retry: %w", err)
	}
	if err := requireRowsAffected(result, 1, "park matching parent"); err != nil {
		return nil, err
	}
	previous := *parent
	parent.State, parent.Stage = "queued", matchingArtistSearchRetryWaitStage
	parent.SafeError, parent.StartedAt, parent.FinishedAt = nil, nil, nil
	parent.BytesCompleted, parent.BytesTotal = 0, nil
	parent.Attempt++
	parent.RiverJobID, parent.UpdatedAt = nil, scope.Now
	result, err = execOperationUpdate(ctx, tx, tx.NewUpdate().Model(parent).Column("state", "stage", "attempt", "river_job_id", "safe_error",
		"started_at", "finished_at", "bytes_completed", "bytes_total", "updated_at").WherePK().
		Where("state='failed' AND attempt=? AND river_job_id=? AND finished_at=?", previous.Attempt, previous.RiverJobID, previous.FinishedAt))
	if err != nil {
		return nil, fmt.Errorf("advance matching parent for mandatory artist search retry: %w", err)
	}
	if err := requireRowsAffected(result, 1, "advance matching parent"); err != nil {
		return nil, err
	}
	return parent, scope.confirm(ctx, tx)
}

// bindMandatoryArtistSearchRetryWake makes the already registered wake the
// recoverable owner of the parked retry. Ordinary parent deliveries are
// unchanged. The caller confirms and advances the observed run revision after
// both writes.
func bindMandatoryArtistSearchRetryWake(
	ctx context.Context, tx bun.Tx, runID, parentID uuid.UUID, jobID int64,
) error {
	result, err := tx.NewRaw(`WITH parent AS (
		UPDATE operation SET river_job_id=?,updated_at=clock_timestamp()
		WHERE id=? AND state='queued' AND stage=? AND river_job_id IS NULL
		RETURNING id, pg_notify('`+OperationChangeChannel+`', id::text)
	) UPDATE matching_run SET current_river_job_id=?,updated_at=clock_timestamp()
		FROM parent WHERE matching_run.id=? AND matching_run.operation_id=parent.id
		AND matching_run.current_river_job_id IS NULL AND matching_run.state='waiting_provider'`,
		jobID, parentID, matchingArtistSearchRetryWaitStage, jobID, runID).Exec(ctx)
	if err != nil {
		return fmt.Errorf("assign matching parent mandatory artist search retry wake: %w", err)
	}
	return requireRowsAffected(result, 1, "bind retry wake to parked matching parent")
}
