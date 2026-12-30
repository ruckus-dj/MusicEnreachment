package persistence

import (
	"context"
	"encoding/json"
	"time"

	"github.com/riverqueue/river"
	"github.com/uptrace/bun"
)

// Completing the predecessor first frees River's active-only unique key.
// Nothing is visible until the journal, successor and owner have all committed.
func (d *musicBrainzDelivery) handoff(ctx context.Context, tx bun.Tx, at time.Time) (int64, error) {
	j := d.job
	var scope *mandatoryArtistSearchScope
	if d.owner.mandatory {
		fence, ok := ctx.Value(mandatoryReservationKey{}).(ProviderDeliveryFence)
		if !ok {
			return 0, ErrMandatoryArtistSearchStale
		}
		var err error
		scope, err = d.retry.observe(ctx, tx, d.owner.id)
		if err != nil {
			return 0, err
		}
		if scope == nil {
			return 0, ErrMandatoryArtistSearchStale
		}
		if err := scope.validateDelivery(fence); err != nil {
			return 0, err
		}
	}
	if err := writeCurrentMatchingRow(ctx, tx, "finish MusicBrainz delivery",
		`UPDATE river_job SET state='completed',finalized_at=clock_timestamp()
		WHERE id=? AND state='running' AND attempt=? AND attempted_at=?
		AND NOT jsonb_exists(metadata,'cancel_attempted_at')`, j.ID, j.Attempt, j.AttemptedAt); err != nil {
		return 0, err
	}
	opts := river.InsertOpts{Queue: j.Queue, ScheduledAt: at, MaxAttempts: j.MaxAttempts, Priority: j.Priority, Tags: j.Tags}
	if j.Kind == MatchingLocalRecheckFetchJobKind {
		opts.UniqueOpts = matchingLocalRecheckHandoffOptions(j.Queue).UniqueOpts
	}
	metadata, err := json.Marshal(map[string]any{"mb_root": d.owner.root, "mb_scope": d.owner.scope, "mb_application_attempt": d.owner.attempt})
	if err != nil {
		return 0, err
	}
	opts.Metadata = metadata
	result, err := d.client.InsertTx(ctx, tx.Tx, d.args, &opts)
	if err != nil {
		return 0, err
	}
	if result == nil || result.UniqueSkippedAsDuplicate || result.Job == nil || result.Job.ID <= 0 || result.Job.ID == j.ID {
		return 0, ErrMusicBrainzDeliveryJournal
	}
	next := result.Job.ID
	// Copy only the manual probe proof. Output, cancellation and ownership
	// stamps belong to the previous execution and must never be inherited.
	if err := writeCurrentMatchingRow(ctx, tx, "link MusicBrainz successor",
		`UPDATE river_job successor SET
			created_at=CASE WHEN old_job.args->>'manual'='true' THEN old_job.created_at ELSE successor.created_at END,
			metadata=successor.metadata || jsonb_strip_nulls(jsonb_build_object(
				'recording_probe_mbid',old_job.metadata->'recording_probe_mbid',
				'recording_probe_accepted',old_job.metadata->'recording_probe_accepted'))
		FROM river_job old_job WHERE old_job.id=? AND successor.id=? AND successor.kind=old_job.kind
			AND successor.queue=old_job.queue AND successor.args=old_job.args AND successor.state IN ('available','scheduled')
			AND successor.metadata->>'mb_scope'=?`, j.ID, next, d.owner.scope); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE river_job SET metadata=jsonb_set(metadata,'{mb_successor}',to_jsonb(?::bigint))
		WHERE id=?`, next, j.ID); err != nil {
		return 0, err
	}
	if err := d.transfer(ctx, tx, next, at); err != nil {
		return 0, err
	}
	// A continuation may start before the old worker's deferred cleanup.
	// Release just its lease, retaining the already accepted page prefix.
	if t := deliveryTickets(ctx); t != nil && t.claim != nil {
		key := t.claim.Key
		if err := writeCurrentMatchingRow(ctx, tx, "release discography delivery lease",
			`DELETE FROM provider_artist_discography_lease WHERE provider_source_id=?
			AND configuration_identity=? AND artist_mbid=? AND token=?`,
			key.ProviderSourceID, key.ConfigurationIdentity, key.ArtistMBID, t.claim.Token); err != nil {
			return 0, err
		}
	}
	if scope != nil {
		if err := scope.confirmDelivery(ctx, tx); err != nil {
			return 0, err
		}
	}
	return next, nil
}

func (d *musicBrainzDelivery) transfer(ctx context.Context, tx bun.Tx, next int64, at time.Time) error {
	old, o := d.job.ID, d.owner
	switch a := d.args.(type) {
	case *PublishedSearchArgs:
		// The schedule owns the logical delivery UUID. Its physical successor
		// is linked on the locked predecessor in this transaction.
		return writeCurrentMatchingRow(ctx, tx, "transfer published search",
			`UPDATE catalog_search_schedule SET mb_river_job_id=n.id,retry_after=GREATEST(retry_after,n.scheduled_at+interval '15 minutes')
			FROM river_job n
			WHERE release_id=? AND code='musicbrainz' AND delivery_id=? AND source_id=?
			AND configuration_identity=? AND retry_after>clock_timestamp() AND NOT edition_reserved AND mb_river_job_id=? AND n.id=?`,
			a.ReleaseID, o.id, a.SourceID, a.ConfigurationIdentity, old, next)
	case *FallbackArtistCatalogArgs:
		return writeCurrentMatchingAuthorityRow(ctx, tx, artistSearchRunChildMutation, "move fallback artist job",
			`UPDATE matching_acquisition_phase SET input=jsonb_set(input,'{artist_job_id}',to_jsonb(?::bigint))
			WHERE run_id=? AND revision=? AND input->>'artist_job_id'=?::text AND input->>'artist_operation_attempt'=?::text`,
			next, o.id, o.revision, old, o.attempt)
	case *MatchingLocalRecheckFetchArgs:
		// The exact (recheck_id,due) pair in active River args is the owner.
		return nil
	case *MusicBrainzGroupArgs:
		return writeCurrentMatchingRow(ctx, tx, "move group browse",
			`UPDATE provider_release_group_list SET last_job_id=? WHERE provider_source_id=?
			AND configuration_identity=? AND group_mbid=? AND last_job_id=?`,
			next, a.SourceID, a.ConfigurationIdentity, a.GroupMBID, old)
	case *MusicBrainzArtistCardArgs:
		// Explicit jobs can exist without an enrichment ledger.
		_, err := tx.ExecContext(ctx, `UPDATE provider_artist_card_delivery SET river_job_id=?
			WHERE river_job_id=? AND provider_source_id=? AND configuration_identity=? AND artist_mbid=?`,
			next, old, a.SourceID, a.ConfigurationIdentity, a.ArtistMBID)
		return err
	case *MusicBrainzCatalogEntityArgs:
		if a.TTL || a.Manual {
			return nil // These admissions use the active job's exact args.
		}
		_, err := tx.ExecContext(ctx, `UPDATE provider_musicbrainz_enrichment e SET outstanding_deliveries=(
			SELECT jsonb_object_agg(k,CASE WHEN v=to_jsonb(?::bigint) THEN to_jsonb(?::bigint) ELSE v END)
			FROM jsonb_each(e.outstanding_deliveries) AS refs(k,v))
			WHERE provider_source_id=? AND configuration_identity=? AND outstanding_deliveries<>'{}'::jsonb
			AND EXISTS (SELECT 1 FROM jsonb_each(e.outstanding_deliveries) AS refs(k,v) WHERE v=to_jsonb(?::bigint))`,
			old, next, a.SourceID, a.ConfigurationIdentity, old)
		return err
	case *GenreCatalogRefreshArgs:
		if err := writeCurrentMatchingRow(ctx, tx, "move genre refresh",
			`UPDATE genre_catalog SET refresh_job_id=? WHERE singleton AND refresh_job_id=? AND refresh_operation_id=?
			AND refresh_status='running'`, next, old, o.id); err != nil {
			return err
		}
		return writeCurrentMatchingRow(ctx, tx, "move genre operation", operationWriteSQL(
			`UPDATE operation SET river_job_id=?,updated_at=clock_timestamp() WHERE id=? AND attempt=? AND river_job_id=?`),
			next, o.id, o.attempt, old)
	}
	if d.job.Kind == (MatchingEvaluationWakeArgs{}).Kind() {
		if err := writeCurrentMatchingOperationBeforeRun(ctx, tx, "move matching operation",
			`UPDATE operation SET river_job_id=?,updated_at=clock_timestamp()
			WHERE id=? AND attempt=? AND river_job_id=? AND state='running'`, next, o.id, o.attempt, old); err != nil {
			return err
		}
		if err := writeCurrentMatchingAuthorityRow(ctx, tx, artistSearchRunMutation, "move matching owner",
			`UPDATE matching_run SET current_river_job_id=?,active_river_job_id=NULL,active_river_attempt=NULL,
				active_execution_epoch=NULL,updated_at=clock_timestamp()
			WHERE id=? AND current_river_job_id=? AND active_river_job_id=? AND active_river_attempt=?
				AND active_execution_epoch=? AND execution_epoch=? AND quiesced_at IS NULL`,
			next, o.id, old, old, d.job.Attempt, o.epoch, o.epoch); err != nil {
			return err
		}
		// Keep registered_at and the single-probe proof across pages.
		return writeCurrentMatchingAuthorityRow(ctx, tx, artistSearchRunChildMutation, "move matching registration",
			`UPDATE matching_delivery SET river_job_id=?,claimed_execution_epoch=NULL,claimed_attempted_at=NULL
			WHERE run_id=? AND operation_attempt=? AND river_job_id=? AND consumed_at IS NULL`, next, o.id, o.attempt, old)
	}
	return writeCurrentMatchingRow(ctx, tx, "move provider operation", operationWriteSQL(
		`UPDATE operation SET river_job_id=?,provider_delivery_claimed_at=NULL,provider_execution_epoch=provider_execution_epoch+1,
			mandatory_artist_search_retry_at=CASE WHEN mandatory_artist_search THEN GREATEST(mandatory_artist_search_retry_at,?::timestamptz) END,
			updated_at=clock_timestamp() WHERE id=? AND attempt=? AND river_job_id=? AND provider_execution_epoch=?
			AND provider_delivery_claimed_at>=clock_timestamp()-interval '5 minutes' AND state IN ('queued','running')`),
		next, at, o.id, o.attempt, old, o.epoch)
}
