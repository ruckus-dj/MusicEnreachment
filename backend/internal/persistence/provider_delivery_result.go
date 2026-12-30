package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type providerDeliveryObservation struct {
	fence          ProviderDeliveryFence
	kind           string
	input          string
	revision       int64
	mandatory      *Operation
	replayedCharge int64
}

func observeProviderDelivery(ctx context.Context, tx bun.Tx, ticket ProviderRefreshTicket, fence ProviderDeliveryFence) (providerDeliveryObservation, error) {
	observation := providerDeliveryObservation{fence: fence}
	if fence.OperationID == uuid.Nil || fence.Attempt < 1 || fence.RiverJobID < 1 || fence.ExecutionEpoch < 1 {
		return observation, errors.New("invalid operation delivery fence")
	}
	err := tx.NewRaw(`SELECT kind,input_snapshot::text,provider_result_revision FROM operation
		WHERE id=? AND state='running' AND attempt=? AND river_job_id=? AND provider_execution_epoch=?
		AND provider_source_id=? AND provider_configuration_identity=? AND provider_cache_key=?`,
		fence.OperationID, fence.Attempt, fence.RiverJobID, fence.ExecutionEpoch,
		ticket.ProviderSourceID, ticket.ConfigurationIdentity, ticket.CacheKey).
		Scan(ctx, &observation.kind, &observation.input, &observation.revision)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !isProviderOperationKind(observation.kind)) {
		return observation, errors.New("operation delivery is stale")
	}
	return observation, err
}

// Save the result, not a terminal transition. The worker can finish separately
// and the delivery may be revoked while preparing this result. A losing CAS
// must roll back the cache, graph and any operation-specific receipts together.
func (o providerDeliveryObservation) save(ctx context.Context, tx bun.Tx, ticket ProviderRefreshTicket, outcome string, payload []byte) error {
	f := o.fence
	where := ` WHERE id=? AND kind=? AND state='running' AND NOT mandatory_artist_search
		AND attempt=? AND river_job_id=? AND provider_execution_epoch=?
		AND provider_source_id=? AND provider_configuration_identity=? AND provider_cache_key=?
		AND input_snapshot=?::jsonb`
	owner := []any{f.OperationID, o.kind, f.Attempt, f.RiverJobID, f.ExecutionEpoch,
		ticket.ProviderSourceID, ticket.ConfigurationIdentity, ticket.CacheKey, o.input}
	if o.mandatory != nil {
		where = mandatoryArtistSearchCASWhere
		owner = mandatoryArtistSearchCASArgs(o.mandatory)
	}
	args := append([]any{ticket.FetchOrder, ticket.Generation, outcome, string(payload)}, owner...)
	result, err := tx.ExecContext(ctx, operationWriteSQL(`WITH receipt AS (
			SELECT ?::bigint AS ord, ?::bigint AS gen, ?::text AS outcome,
				sha256(convert_to(?::jsonb::text,'UTF8')) AS digest
		)
		UPDATE operation
		SET provider_result_revision=provider_result_revision+CASE WHEN provider_result_epoch=provider_execution_epoch
				AND provider_result_order=r.ord THEN 0 ELSE 1 END, provider_result_epoch=provider_execution_epoch,
			provider_result_order=r.ord,provider_result_generation=r.gen,provider_result_kind=r.outcome,
			provider_result_digest=r.digest
		FROM receipt r`+where+`
			AND ((provider_result_revision=? AND
				(provider_result_epoch IS DISTINCT FROM provider_execution_epoch OR provider_result_order<r.ord))
				OR (provider_result_epoch=provider_execution_epoch AND provider_result_order=r.ord
				AND provider_result_generation=r.gen AND provider_result_kind=r.outcome AND provider_result_digest=r.digest))
			AND (NOT mandatory_artist_search OR (mandatory_artist_search_last_charged_epoch=COALESCE(NULLIF(?::bigint,0),provider_execution_epoch)
				AND provider_delivery_claimed_at>=clock_timestamp()-interval '5 minutes'))`),
		append(args, o.revision, o.replayedCharge)...)
	if err != nil {
		return fmt.Errorf("save provider delivery result: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("count provider delivery results: %w", err)
	}
	if n != 1 {
		return errors.New("save provider result: operation delivery is stale")
	}
	return nil
}
