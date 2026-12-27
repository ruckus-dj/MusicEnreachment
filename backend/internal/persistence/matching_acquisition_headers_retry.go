package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// matchingUnreplacedProviderDependency distinguishes active failures from
// terminal evidence superseded by an explicit header-wave retry. The outer
// query must alias matching_provider_dependency as dependency.
const matchingUnreplacedProviderDependency = `NOT EXISTS (
	SELECT 1 FROM matching_acquisition_phase retry
	WHERE retry.run_id=dependency.parent_run_id AND retry.phase='artist_release_headers'
		AND jsonb_exists(retry.output->'retry_replaced_request_ids', dependency.request_id::text)
)`

type matchingHeaderRetryArgs struct {
	OperationID uuid.UUID `json:"operation_id"`
}

func (matchingHeaderRetryArgs) Kind() string { return "provider_fetch_v1" }

// retryMatchingArtistHeaders runs under the explicit parent retry's generation,
// configuration and delivery fences. Advance the wave without changing its
// discography proof, its successful request IDs, or its terminal evidence.
func (repository *SetupManagerRepository) retryMatchingArtistHeaders(ctx context.Context, tx bun.Tx, client RiverInserter, runID uuid.UUID) error {
	var phase MatchingAcquisitionPhase
	err := tx.NewRaw(`SELECT phase.revision, phase.phase, phase.input, phase.output, phase.response_provenance
		FROM matching_acquisition acquisition
		JOIN matching_acquisition_phase phase ON phase.run_id=acquisition.run_id AND phase.revision=acquisition.revision
		WHERE acquisition.run_id=? AND acquisition.intent_version=2
			AND acquisition.current_phase='artist_release_headers' AND phase.phase=acquisition.current_phase
			AND phase.output->>'canonical_mode'='canonical_artist_v1'
		FOR UPDATE OF acquisition`, runID).Scan(ctx, &phase)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("retry matching release headers: read wave: %w", err)
	}

	// Read the child's identity without locking it. Independently retrying a
	// child can change its state (or refill the cache), but cannot settle this
	// already-terminal dependency again.
	var failed []struct {
		Index         int
		RequestID     uuid.UUID
		ReleaseID     string
		CacheKey      string
		SourceID      uuid.UUID
		Configuration string
	}
	if err := tx.NewRaw(`SELECT lookup.position-1 AS index, child.id AS request_id,
			lookup.value->>'release_id' AS release_id, dependency.cache_key,
			run.provider_source_id AS source_id,
			run.provider_configuration_identity AS configuration
		FROM matching_run run
		CROSS JOIN LATERAL jsonb_array_elements(?::jsonb->'lookups') WITH ORDINALITY AS lookup(value, position)
		JOIN matching_provider_dependency dependency ON dependency.parent_run_id=run.id
			AND dependency.request_id::text=lookup.value->>'request_id'
			AND dependency.cache_key=lookup.value->>'cache_key'
		JOIN operation child ON child.id=dependency.request_id
		WHERE run.id=? AND dependency.terminal_outcome='failed'
			AND child.kind='provider_release_lookup'
			AND child.provider_source_id=run.provider_source_id
			AND child.provider_configuration_identity=run.provider_configuration_identity
			AND child.provider_cache_key=dependency.cache_key
			AND child.input_snapshot->>'mbid'=lookup.value->>'release_id'
		ORDER BY lookup.position`, string(phase.Output), runID).Scan(ctx, &failed); err != nil {
		return fmt.Errorf("retry matching release headers: read failed exact lookups: %w", err)
	}
	if len(failed) == 0 {
		return nil
	}

	var output map[string]json.RawMessage
	var lookups []map[string]json.RawMessage
	if err := json.Unmarshal(phase.Output, &output); err != nil {
		return fmt.Errorf("retry matching release headers: decode wave: %w", err)
	}
	if err := json.Unmarshal(output["lookups"], &lookups); err != nil {
		return fmt.Errorf("retry matching release headers: decode lookups: %w", err)
	}
	opts, err := scheduledMusicBrainzOpts(ctx, tx, runID, nil)
	if err != nil {
		return err
	}
	replaced := make([]uuid.UUID, 0, len(failed))
	for _, prior := range failed {
		if !validCanonicalID(prior.ReleaseID) || prior.CacheKey != "release-lookup:"+prior.ReleaseID {
			return fmt.Errorf("retry matching release headers: invalid lookup identity")
		}
		// A regular exact lookup reuses a currently accepted response when
		// available and otherwise fetches only this release. The provider
		// worker captures the receipt under the new request's own fence.
		id := uuid.New()
		operation := &Operation{
			ID: id, Kind: "provider_release_lookup", State: "queued", Stage: "queued",
			InputSnapshot:                 fmt.Appendf(nil, `{"schema_version":1,"mbid":%q}`, prior.ReleaseID),
			ProviderSourceID:              &prior.SourceID,
			ProviderConfigurationIdentity: &prior.Configuration, ProviderCacheKey: &prior.CacheKey,
		}
		if err := repository.createOperationAndEnqueueTx(ctx, tx, operation, client, matchingHeaderRetryArgs{OperationID: id}, opts); err != nil {
			return fmt.Errorf("retry matching release headers: enqueue exact lookup: %w", err)
		}
		if _, err := artistSearchWrite(tx, artistSearchDependencyMutation, `INSERT INTO matching_provider_dependency(parent_run_id,request_id,cache_key) VALUES (?,?,?)`,
			runID, id, prior.CacheKey).Exec(ctx); err != nil {
			return fmt.Errorf("retry matching release headers: register exact lookup: %w", err)
		}
		lookups[prior.Index]["request_id"] = fmt.Appendf(nil, "%q", id.String())
		replaced = append(replaced, prior.RequestID)
	}
	output["lookups"], err = json.Marshal(lookups)
	if err != nil {
		return err
	}
	output["retry_replaced_request_ids"], err = json.Marshal(replaced)
	if err != nil {
		return err
	}
	nextOutput, err := json.Marshal(output)
	if err != nil {
		return err
	}
	if _, err := artistSearchWrite(tx, artistSearchRunChildMutation, `INSERT INTO matching_acquisition_phase(run_id, revision, phase, input, output, response_provenance)
		VALUES (?, ?, ?, ?::jsonb, ?::jsonb, ?::jsonb)`, runID, phase.Revision+1, phase.Phase,
		string(phase.Input), string(nextOutput), string(phase.ResponseProvenance)).Exec(ctx); err != nil {
		return fmt.Errorf("retry matching release headers: append recovery wave: %w", err)
	}
	if _, err := artistSearchWrite(tx, artistSearchRunChildMutation, `UPDATE matching_acquisition SET revision=? WHERE run_id=?`,
		phase.Revision+1, runID).Exec(ctx); err != nil {
		return fmt.Errorf("retry matching release headers: advance wave: %w", err)
	}
	return nil
}
