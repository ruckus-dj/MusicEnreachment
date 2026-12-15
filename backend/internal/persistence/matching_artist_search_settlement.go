package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/uptrace/bun"
)

// FailMandatoryArtistSearchDelivery commits a live failure only while the
// same lease still owns the current frozen dependency. The transition only
// edits the supplied operation and may run again after a confirmed rollback.
func (repository *SetupManagerRepository) FailMandatoryArtistSearchDelivery(ctx context.Context, fence ProviderDeliveryFence, client RiverInserter, outcome deliverydiagnostic.Outcome, transition func(*Operation) error) (bool, error) {
	settled := false
	err := runLiveMandatoryArtistSearchTx(ctx, repository.db, func(ctx context.Context, tx bun.Tx, retry *mandatoryArtistSearchRetry) error {
		settled = false
		scope, err := retry.observe(ctx, tx, fence.OperationID)
		if err != nil {
			return err
		}
		if scope == nil {
			return ErrMandatoryArtistSearchStale
		}
		if err := scope.validateDelivery(fence); err != nil {
			return err
		}
		if receipt, err := acceptedMandatoryArtistSearch(scope); err != nil {
			return err
		} else if receipt != nil {
			return ErrMandatoryArtistSearchDeliveryChanged
		}
		child := scope.Operation
		observed := providerTransitionObservation(child)
		if err := transition(child); err != nil {
			return err
		}
		if child.State != "failed" {
			return errors.New("mandatory artist search operation must transition to failed")
		}
		child.UpdatedAt = scope.Now
		child.ProviderDeliveryClaimedAt = nil
		result, err := execOperationUpdate(ctx, tx, tx.NewUpdate().Model(child).
			Column("state", "stage", "safe_error", "finished_at", "updated_at", "provider_delivery_claimed_at").
			Where(mandatoryArtistSearchCAS, mandatoryArtistSearchCASArgs(&observed)...).
			Where("provider_delivery_claimed_at >= clock_timestamp() - interval '5 minutes'"))
		if err != nil {
			return fmt.Errorf("fail mandatory artist search operation: %w", err)
		}
		if err := requireRowsAffected(result, 1, "fail mandatory artist search"); err != nil {
			return errors.Join(ErrMandatoryArtistSearchDeliveryChanged, err)
		}
		if err := settleMandatoryArtistSearchDependency(ctx, tx, client, child, scope); err != nil {
			return err
		}
		if err := writeProviderFailureDiagnosticsTx(ctx, tx, child, outcome); err != nil {
			return fmt.Errorf("record mandatory artist search diagnostics: %w", err)
		}
		settled = true
		return nil
	})
	return settled && err == nil, err
}

// settleMandatoryArtistSearchDependency never fans out by request ID. The
// current scope authorizes a wake; frozen identity alone only permits retiring
// the original edge. The caller holds the child row lock in either case.
func settleMandatoryArtistSearchDependency(ctx context.Context, tx bun.Tx, client RiverInserter, child *Operation, scope *mandatoryArtistSearchScope) error {
	if child.ProviderCacheKey == nil {
		return nil
	}
	var frozen mandatoryArtistSearchScope
	var runID uuid.UUID
	if scope != nil {
		runID = scope.RunID
	} else {
		var err error
		runID, err = readFrozenMandatoryArtistSearchOwner(ctx, tx, child, &frozen.Revision)
		if err != nil || runID == uuid.Nil {
			return err
		}
		frozen.RunID = runID
	}
	query := `UPDATE matching_provider_dependency SET terminal_outcome=?, settled_at=now()
		WHERE parent_run_id=? AND request_id=? AND cache_key=? AND terminal_outcome IS NULL`
	args := []any{child.State, runID, child.ID, *child.ProviderCacheKey}
	if scope != nil {
		query += ` AND accepted_artist_response IS NOT DISTINCT FROM ?::jsonb`
		args = append(args, scope.Receipt)
	}
	result, err := artistSearchWrite(tx, artistSearchDependencyMutation, query, args...).Exec(ctx)
	if err != nil {
		return fmt.Errorf("settle mandatory artist search dependency: %w", err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read mandatory artist search settlement result: %w", err)
	}
	if scope == nil {
		if changed == 0 {
			return nil
		}
		return frozen.confirm(ctx, tx)
	}
	if !scope.parentActive() {
		return scope.confirmDelivery(ctx, tx)
	}
	if changed != 1 {
		return ErrMandatoryArtistSearchDeliveryChanged
	}
	if client == nil {
		return errors.New("mandatory artist search settlement requires a River client")
	}
	inserted, err := client.InsertTx(ctx, tx.Tx, MatchingEvaluationWakeArgs{OperationID: scope.ParentID}, nil)
	if err != nil {
		return fmt.Errorf("enqueue mandatory artist search wake: %w", err)
	}
	if inserted == nil || inserted.Job == nil || inserted.Job.ID < 1 {
		return errors.New("enqueue mandatory artist search wake: River returned an invalid delivery")
	}
	result, err = artistSearchWrite(tx, artistSearchRunChildMutation, `INSERT INTO matching_delivery(run_id,river_job_id,operation_attempt)
		SELECT ?, ?, attempt FROM operation WHERE id=? AND attempt=? AND state=? AND stage=?`,
		runID, inserted.Job.ID, scope.ParentID, scope.ParentAttempt, scope.ParentState, scope.ParentStage).Exec(ctx)
	if err != nil {
		return fmt.Errorf("register mandatory artist search wake: %w", err)
	}
	if err := requireRowsAffected(result, 1, "register mandatory artist search wake"); err != nil {
		// If dispatch moved the observed parent stage, the registration
		// guard can miss before the final confirmation. Retry only when
		// confirmation also proves dispatch-only revision churn.
		if scope.retryDelivery {
			confirmErr := scope.confirmDelivery(ctx, tx)
			if errors.Is(confirmErr, errMandatoryArtistSearchDispatchRace) || isMatchingWriteContention(confirmErr) {
				return confirmErr
			}
		}
		return err
	}
	if scope.ParentStage == matchingArtistSearchRetryWaitStage {
		if err := bindMandatoryArtistSearchRetryWake(ctx, tx, runID, scope.ParentID, inserted.Job.ID); err != nil {
			return err
		}
	}
	return scope.confirmDelivery(ctx, tx)
}

// Stale configuration, target or parent state do not erase the saved owner.
// If the immutable registration itself is ambiguous or has drifted, don't
// mutate an edge based on the child ID alone.
func readFrozenMandatoryArtistSearchOwner(ctx context.Context, tx bun.Tx, child *Operation, revision *int64) (uuid.UUID, error) {
	var runID uuid.UUID
	var plan, planDigest, intent, intentDigest []byte
	err := tx.NewRaw(`WITH owners AS (
		SELECT run_id FROM matching_acquisition
		WHERE intent_version=2 AND intent->'initial_provider_inputs'->0->>'kind'='provider_artist_search'
		AND intent->'initial_provider_inputs'->0->>'operation_id'=?::text
	)
	SELECT run.id,run.immutable_plan,run.plan_digest,acquisition.intent,acquisition.intent_digest,v.revision FROM matching_run run
	JOIN artist_search_revision v ON v.run_id=run.id
	JOIN matching_acquisition acquisition ON acquisition.run_id=run.id
	WHERE run.id=(SELECT run_id FROM owners LIMIT 1) AND (SELECT count(*) FROM owners)=1
		AND run.immutable_plan->>'intent'='automatic_artist_acquisition'
		AND run.immutable_plan->>'mode'='automatic'
		AND run.provider_source_id=? AND run.provider_configuration_identity=?
		AND run.immutable_plan->'query_descriptor'=?::jsonb
		AND acquisition.intent_version=2 AND jsonb_typeof(acquisition.intent->'layout_target')='object'
		AND acquisition.intent->'query_descriptor'=?::jsonb
		AND acquisition.intent->'initial_provider_inputs'=jsonb_build_array(jsonb_build_object(
			'operation_id',?::text,'kind',?::text,'cache_key',?::text,'input',?::jsonb))
		AND EXISTS (SELECT 1 FROM matching_acquisition_phase phase
			WHERE phase.run_id=run.id AND phase.revision=0 AND phase.phase='admitted'
				AND phase.output->>'canonical_mode'='canonical_artist_v1')
	`, child.ID.String(), child.ProviderSourceID, child.ProviderConfigurationIdentity,
		string(child.InputSnapshot), string(child.InputSnapshot), child.ID.String(), child.Kind,
		child.ProviderCacheKey, string(child.InputSnapshot)).Scan(ctx, &runID, &plan, &planDigest, &intent, &intentDigest, revision)
	if errors.Is(err, sql.ErrNoRows) {
		return uuid.Nil, nil
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("read frozen mandatory artist search owner: %w", err)
	}
	var frozen MatchingAcquisitionIntent
	if json.Unmarshal(intent, &frozen) != nil || validateCanonicalMatchingAcquisitionIntent(frozen, intentDigest, planDigest, plan) != nil {
		return uuid.Nil, nil
	}
	return runID, nil
}
