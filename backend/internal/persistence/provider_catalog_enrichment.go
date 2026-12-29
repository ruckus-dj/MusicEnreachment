package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

const catalogEnrichmentPageSize = 64

var catalogEnrichmentMBID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

type catalogEnrichmentIntent struct {
	Kind       musicBrainzEnrichmentPredecessor `bun:"predecessor_kind"`
	MBID       uuid.UUID                        `bun:"predecessor_mbid"`
	Revision   int64                            `bun:"content_revision"`
	Offset     int                              `bun:"next_offset"`
	Deliveries map[string]int64                 `bun:"outstanding_deliveries,type:jsonb"`
	Settled    bool                             `bun:"settled"`
}

type catalogEnrichmentItem struct {
	Offset int    `bun:"item_offset"`
	Key    string `bun:"item_key"`
}

// DispatchMusicBrainzEnrichmentPage dispatches bounded pages of previously
// registered predecessor intents. It never discovers or registers new intents.
// limit is the active-job budget per entity kind, capped at 64.
func (repository *ProviderCacheRepository) DispatchMusicBrainzEnrichmentPage(ctx context.Context, client RiverInserter, source ProviderSource, limit int) (int, error) {
	if client == nil || limit <= 0 {
		return 0, errors.New("dispatch MusicBrainz enrichment: client and positive limit required")
	}
	if limit > catalogEnrichmentPageSize {
		limit = catalogEnrichmentPageSize
	}
	inserted := 0
	for _, kind := range []string{"release", "recording"} {
		n, err := repository.dispatchMusicBrainzEnrichmentKind(ctx, client, source, kind, limit)
		if err != nil {
			return inserted, fmt.Errorf("dispatch MusicBrainz enrichment %s: %w", kind, err)
		}
		inserted += n
	}
	return inserted, nil
}

func (repository *ProviderCacheRepository) dispatchMusicBrainzEnrichmentKind(ctx context.Context, client RiverInserter, source ProviderSource, kind string, limit int) (int, error) {
	predecessors := []musicBrainzEnrichmentPredecessor{musicBrainzEnrichmentRelease}
	if kind == "release" {
		predecessors = []musicBrainzEnrichmentPredecessor{musicBrainzEnrichmentDiscography, musicBrainzEnrichmentReleaseGroup}
	}
	var inserted int
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := CheckCatalogEnabled(ctx, tx, "musicbrainz"); err != nil {
			if errors.Is(err, ErrCatalogDisabled) {
				return nil
			}
			return err
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(?))`, "musicbrainz-config"); err != nil {
			return err
		}
		var valid bool
		if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM provider_source s JOIN provider p ON p.id=s.provider_id
   JOIN app_setting a ON a.setting_name='musicbrainz_config_identity' AND a.setting_value=s.configuration_identity
   WHERE s.id=? AND s.provider_id=? AND s.namespace=? AND s.endpoint=? AND s.configuration_identity=? AND p.code='musicbrainz')`,
			source.ID, source.ProviderID, source.Namespace, source.Endpoint, source.ConfigurationIdentity).Scan(ctx, &valid); err != nil {
			return err
		}
		if !valid {
			return errors.New("MusicBrainz source or configuration changed")
		}
		// Serialize only the producers sharing this source and queue budget.
		// Release and recording budgets are independent, as are other sources.
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext(?), hashtext(?))`,
			"musicbrainz-enrichment-budget:"+kind, source.ID.String()); err != nil {
			return err
		}
		n, progressed, capacity, err := dispatchMusicBrainzEnrichmentKind(ctx, tx, client, source, kind, predecessors, limit)
		if err != nil {
			return err
		}
		inserted = n
		if progressed && capacity {
			var pending bool
			if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM provider_musicbrainz_enrichment
				WHERE provider_source_id=? AND configuration_identity=? AND predecessor_kind IN (?)
				AND (settled_at IS NULL OR `+catalogEnrichmentRepairNeeded+`))`,
				source.ID, source.ConfigurationIdentity, bun.List(predecessors)).Scan(ctx, &pending); err != nil {
				return err
			}
			if pending {
				if _, err := tx.ExecContext(ctx, `SELECT pg_notify(?, '')`, MusicBrainzEnrichmentWakeChannel); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return inserted, nil
}

// A terminal job has spent this request's retry budget. A missing job has
// not proved that it did. Keep its exact key until repaired or superseded.
const catalogEnrichmentRepairNeeded = `(outstanding_deliveries <> '{}'::jsonb AND EXISTS (
	SELECT 1 FROM jsonb_each_text(outstanding_deliveries) delivery(key,job_id)
	LEFT JOIN river_job job ON job.id=delivery.job_id::bigint
	WHERE job.id IS NULL OR job.state IN ('completed','cancelled','discarded')
))`

func dispatchMusicBrainzEnrichmentKind(ctx context.Context, tx bun.Tx, client RiverInserter, source ProviderSource, entityKind string, predecessors []musicBrainzEnrichmentPredecessor, limit int) (int, bool, bool, error) {
	var active int
	if err := tx.NewRaw(`SELECT count(*) FROM (SELECT 1 FROM river_job WHERE kind=? AND queue=? AND priority=4
  AND state IN ('available','pending','running','retryable','scheduled') AND args->>'entity_kind'=?
  AND args->>'source_id'=? AND args->>'configuration_identity'=? LIMIT ?) active`,
		(MusicBrainzCatalogEntityArgs{}).Kind(), MusicBrainzFetchQueue, entityKind, source.ID.String(), source.ConfigurationIdentity, limit).Scan(ctx, &active); err != nil {
		return 0, false, false, err
	}
	var intent catalogEnrichmentIntent
	err := tx.NewRaw(`SELECT predecessor_kind,predecessor_mbid,content_revision,next_offset FROM provider_musicbrainz_enrichment
  WHERE provider_source_id=? AND configuration_identity=? AND predecessor_kind IN (?)
  AND (settled_at IS NULL OR `+catalogEnrichmentRepairNeeded+`)
  ORDER BY predecessor_mbid,predecessor_kind LIMIT 1`, source.ID, source.ConfigurationIdentity, bun.List(predecessors)).Scan(ctx, &intent)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, active < limit, nil
	}
	if err != nil {
		return 0, false, false, err
	}

	// Lock the predecessor before the intent, matching the registration lock order.
	// JSON extraction is index-addressed and at most one page is returned.
	var length int
	var valid bool
	switch intent.Kind {
	case musicBrainzEnrichmentDiscography:
		err = tx.NewRaw(`SELECT CASE WHEN content_revision=? AND last_verified_at IS NOT NULL AND release_hints IS NOT NULL AND jsonb_typeof(release_mbids)='array' THEN jsonb_array_length(release_mbids) ELSE 0 END,
			COALESCE(content_revision=? AND last_verified_at IS NOT NULL AND release_hints IS NOT NULL AND jsonb_typeof(release_mbids)='array',false)
   FROM provider_artist_discography WHERE provider_source_id=? AND provider_id=? AND configuration_identity=? AND artist_mbid=? FOR SHARE`,
			intent.Revision, intent.Revision, source.ID, source.ProviderID, source.ConfigurationIdentity, intent.MBID).Scan(ctx, &length, &valid)
	case musicBrainzEnrichmentReleaseGroup:
		err = tx.NewRaw(compilationGroupsSQL+`
			SELECT jsonb_array_length(l.pending_release_mbids),l.pending_release_mbids <> '[]'::jsonb
			FROM provider_release_group_list l
			JOIN compilation_groups g ON g.source_id=l.provider_source_id AND g.configuration_identity=l.configuration_identity
				AND g.group_mbid=l.group_mbid::text
			WHERE l.group_mbid=? AND l.content_revision=? AND l.last_verified_at IS NOT NULL FOR SHARE OF l`,
			source.ID, source.ConfigurationIdentity, intent.MBID, intent.Revision).Scan(ctx, &length, &valid)
	case musicBrainzEnrichmentRelease:
		err = tx.NewRaw(`SELECT CASE WHEN content_revision=? AND `+directReleaseTracksSQL+`
   THEN jsonb_array_length(fields->'normalized_tracks') ELSE 0 END,
   COALESCE(content_revision=? AND `+directReleaseTracksSQL+`,false)
   FROM provider_source_entity WHERE provider_source_id=? AND provider_id=? AND entity_kind='release' AND provider_key=? FOR SHARE`,
			intent.Revision, intent.Revision, source.ID, source.ProviderID, intent.MBID.String()).Scan(ctx, &length, &valid)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, false, false, err
	}
	var current catalogEnrichmentIntent
	err = tx.NewRaw(`SELECT predecessor_kind,predecessor_mbid,content_revision,next_offset,
      outstanding_deliveries, settled_at IS NOT NULL AS settled FROM provider_musicbrainz_enrichment
  WHERE provider_source_id=? AND configuration_identity=? AND predecessor_kind=? AND predecessor_mbid=? FOR UPDATE`,
		source.ID, source.ConfigurationIdentity, intent.Kind, intent.MBID).Scan(ctx, &current)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, active < limit, nil
	}
	if err != nil {
		return 0, false, false, err
	}
	if current.Revision != intent.Revision || current.Offset != intent.Offset {
		return 0, true, active < limit, nil
	}
	if !valid {
		_, err := tx.ExecContext(ctx, `UPDATE provider_musicbrainz_enrichment SET settled_at=now(),outstanding_deliveries='{}'::jsonb WHERE provider_source_id=? AND configuration_identity=? AND predecessor_kind=? AND predecessor_mbid=?`, source.ID, source.ConfigurationIdentity, intent.Kind, intent.MBID)
		return 0, true, active < limit, err
	}
	if current.Deliveries == nil {
		current.Deliveries = make(map[string]int64)
	}
	inserted, repaired, err := repairCatalogEnrichmentDeliveries(ctx, tx, client, source, entityKind, current.Deliveries, active, limit)
	if err != nil {
		return 0, false, false, err
	}
	var items []catalogEnrichmentItem
	switch {
	case current.Settled:
		// Only the delivery ledger is outstanding, not the discovery cursor.
	case intent.Kind == musicBrainzEnrichmentDiscography:
		err = tx.NewRaw(`SELECT n AS item_offset, COALESCE(d.release_mbids->>n,'') AS item_key FROM provider_artist_discography d
   CROSS JOIN LATERAL generate_series(?,LEAST(? - 1, ? + ? - 1)) n
   WHERE d.provider_source_id=? AND d.configuration_identity=? AND d.artist_mbid=? ORDER BY n`, intent.Offset, length, intent.Offset, catalogEnrichmentPageSize, source.ID, source.ConfigurationIdentity, intent.MBID).Scan(ctx, &items)
	case intent.Kind == musicBrainzEnrichmentReleaseGroup:
		err = tx.NewRaw(`SELECT n AS item_offset, COALESCE(l.pending_release_mbids->>n,'') AS item_key FROM provider_release_group_list l
   CROSS JOIN LATERAL generate_series(?,LEAST(? - 1, ? + ? - 1)) n
   WHERE l.provider_source_id=? AND l.configuration_identity=? AND l.group_mbid=? ORDER BY n`, intent.Offset, length, intent.Offset, catalogEnrichmentPageSize, source.ID, source.ConfigurationIdentity, intent.MBID).Scan(ctx, &items)
	case intent.Kind == musicBrainzEnrichmentRelease:
		err = tx.NewRaw(`SELECT n AS item_offset, COALESCE(e.fields->'normalized_tracks'->n->>'recording_provider_key','') AS item_key FROM provider_source_entity e
   CROSS JOIN LATERAL generate_series(?,LEAST(? - 1, ? + ? - 1)) n
   WHERE e.provider_source_id=? AND e.entity_kind='release' AND e.provider_key=? ORDER BY n`, intent.Offset, length, intent.Offset, catalogEnrichmentPageSize, source.ID, intent.MBID.String()).Scan(ctx, &items)
	}
	if err != nil {
		return 0, false, false, err
	}
	offset := intent.Offset
	awaitingTerminal := false
	if intent.Kind == musicBrainzEnrichmentRelease && !current.Settled && intent.Offset == 0 && length > 1 {
		var targets []string
		err := tx.NewRaw(`SELECT DISTINCT track->>'recording_provider_key' AS id
			FROM provider_source_entity e CROSS JOIN LATERAL jsonb_array_elements(e.fields->'normalized_tracks') track
			WHERE e.provider_source_id=? AND e.entity_kind='release' AND e.provider_key=?
			AND NOT EXISTS (SELECT 1 FROM provider_source_entity WHERE provider_source_id=e.provider_source_id
				AND entity_kind='recording' AND provider_key=track->>'recording_provider_key'
				AND content_revision>0 AND `+storedRecordingMarkerSQL+`)
			ORDER BY id`, source.ID, intent.MBID.String()).Scan(ctx, &targets)
		if err != nil {
			return 0, false, false, err
		}
		if recordingBrowseSavesRequests(length, len(targets)) {
			var pending []string
			for _, id := range targets {
				if !validCanonicalID(id) {
					continue
				}
				args := MusicBrainzCatalogEntityArgs{SourceID: source.ID, ConfigurationIdentity: source.ConfigurationIdentity, EntityKind: entityKind, MBID: id}
				job, final, err := activeCatalogEnrichmentJob(ctx, tx, args)
				if err != nil {
					return 0, false, false, err
				}
				if final {
					return inserted, repaired, false, nil
				}
				if job != 0 {
					current.Deliveries[id] = job
				} else {
					pending = append(pending, id)
				}
			}
			browse := recordingBrowseSavesRequests(length, len(pending))
			if browse && active+inserted >= limit {
				// Keep the full layout eligible once the budget frees up.
				items = nil
			} else if browse {
				args := MusicBrainzCatalogEntityArgs{SourceID: source.ID, ConfigurationIdentity: source.ConfigurationIdentity,
					EntityKind: entityKind, MBID: intent.MBID.String(), RecordingIDs: pending}
				job, enqueued, final, err := enqueueCatalogEnrichmentTx(ctx, tx, client, args)
				if err != nil || final {
					return inserted, repaired, false, err
				}
				if enqueued {
					inserted++
				}
				for _, id := range pending {
					current.Deliveries[id] = job
				}
				offset, items = length, nil
			}
		}
	}
	for _, item := range items {
		key := strings.ToLower(item.Key)
		if !catalogEnrichmentMBID.MatchString(key) {
			offset++
			continue
		}
		ready, err := catalogEntityReady(ctx, tx, source.ID, entityKind, key)
		if err != nil {
			return 0, false, false, err
		}
		if ready {
			offset++
			continue
		}
		args := MusicBrainzCatalogEntityArgs{SourceID: source.ID, ConfigurationIdentity: source.ConfigurationIdentity, EntityKind: entityKind, MBID: key}
		jobID, finalAttemptRunning, err := activeCatalogEnrichmentJob(ctx, tx, args)
		if err != nil {
			return 0, false, false, err
		}
		if finalAttemptRunning {
			// A new request cannot be consumed by an old delivery which
			// might fail without another attempt. Reconsider the item on
			// the terminal wake; a successful cache write will satisfy it.
			awaitingTerminal = true
			break
		}
		if jobID == 0 {
			if active+inserted >= limit {
				break
			}
			var enqueued bool
			jobID, enqueued, finalAttemptRunning, err = enqueueCatalogEnrichmentTx(ctx, tx, client, args)
			if err != nil {
				return 0, false, false, err
			}
			if finalAttemptRunning {
				awaitingTerminal = true
				break
			}
			if enqueued {
				inserted++
			}
		}
		current.Deliveries[key] = jobID
		offset++
	}
	// A long-running final Recording attempt can outlive the discovery
	// cursor. Start the retry pause when its delivery ledger drains.
	drained := intent.Kind == musicBrainzEnrichmentRelease && repaired && len(current.Deliveries) == 0
	_, err = tx.ExecContext(ctx, `UPDATE provider_musicbrainz_enrichment
    SET next_offset=?,settled_at=CASE WHEN ?<? THEN NULL WHEN ? THEN now() ELSE COALESCE(settled_at,now()) END,outstanding_deliveries=?::jsonb
    WHERE provider_source_id=? AND configuration_identity=? AND predecessor_kind=? AND predecessor_mbid=?`,
		offset, offset, length, drained, current.Deliveries, source.ID, source.ConfigurationIdentity, intent.Kind, intent.MBID)
	return inserted, repaired || offset != intent.Offset, !awaitingTerminal && active+inserted < limit, err
}

func activeCatalogEnrichmentJob(ctx context.Context, tx bun.Tx, args MusicBrainzCatalogEntityArgs) (int64, bool, error) {
	var id int64
	var final bool
	err := tx.NewRaw(`SELECT id, state='running' AND attempt>=max_attempts
		FROM river_job WHERE kind=? AND queue=? AND args->>'source_id'=? AND args->>'configuration_identity'=?
		AND args->>'entity_kind'=? AND (CASE WHEN args->'recording_ids' IS NULL THEN args->>'mbid'=? ELSE jsonb_exists(args->'recording_ids',?) END) AND state IN ('available','pending','running','retryable','scheduled')
		ORDER BY id DESC LIMIT 1 FOR SHARE`, args.Kind(), MusicBrainzFetchQueue, args.SourceID.String(), args.ConfigurationIdentity, args.EntityKind, args.MBID, args.MBID).
		Scan(ctx, &id, &final)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return id, final, err
}

func repairCatalogEnrichmentDeliveries(ctx context.Context, tx bun.Tx, client RiverInserter, source ProviderSource, entityKind string, deliveries map[string]int64, active, limit int) (int, bool, error) {
	inserted, changed := 0, false
	for _, key := range slices.Sorted(maps.Keys(deliveries)) {
		var state string
		var finishedBrowse bool
		err := tx.NewRaw(`SELECT state,jsonb_exists(args,'recording_ids')
			AND NOT jsonb_exists(args,'manual') AND NOT jsonb_exists(args,'ttl')
			AND (state='completed' OR (state='cancelled' AND NOT jsonb_exists(metadata,'cancel_attempted_at')
				AND COALESCE(`+currentDeliveryCancelledByWorker+` AND metadata#>>'{output,delivery_reason}'
					IN ('http_status','http_deadline','network_error','invalid_response','empty_response'),false))
				OR (state='discarded' AND attempt>=max_attempts
				AND COALESCE(errors[array_upper(errors,1)]->>'error','') NOT IN ('delivery:cancelled','delivery:deadline_exceeded')
				AND NOT COALESCE(`+currentDeliveryOutputMatches+` AND metadata#>>'{output,delivery_reason}' IN ('cancelled','deadline_exceeded'),false)))
			FROM river_job job WHERE id=?`, deliveries[key]).Scan(ctx, &state, &finishedBrowse)
		switch {
		// A browse spends no direct retry budget. Transfer only
		// unresolved obligations to independent jobs under the same limit.
		case errors.Is(err, sql.ErrNoRows), err == nil && finishedBrowse:
			ready, err := catalogEntityReady(ctx, tx, source.ID, entityKind, key)
			if err != nil {
				return 0, false, err
			}
			if ready {
				delete(deliveries, key)
				changed = true
				continue
			}
			args := MusicBrainzCatalogEntityArgs{SourceID: source.ID, ConfigurationIdentity: source.ConfigurationIdentity, EntityKind: entityKind, MBID: key}
			var id int64
			var final, enqueued bool
			if finishedBrowse {
				id, final, err = activeCatalogEnrichmentJob(ctx, tx, args)
				if err != nil {
					return 0, false, err
				}
			}
			if id == 0 {
				// Probe serially after a failed browse. A provider outage
				// must not immediately fill every free slot with direct requests.
				if active+inserted >= limit || (state == "discarded" || state == "cancelled") && active+inserted > 0 {
					continue
				}
				id, enqueued, final, err = enqueueCatalogEnrichmentTx(ctx, tx, client, args)
				if err != nil {
					return 0, false, err
				}
			}
			if final {
				// Do not consume a lost obligation by adopting somebody
				// else's already-running final attempt.
				continue
			}
			if finishedBrowse {
				// Releases sharing this browse must share the direct retry budget
				// even if the new job finishes before the next dispatch.
				if _, err := tx.ExecContext(ctx, `UPDATE provider_musicbrainz_enrichment
					SET outstanding_deliveries=jsonb_set(outstanding_deliveries,ARRAY[?::text],to_jsonb(?::bigint))
					WHERE provider_source_id=? AND configuration_identity=? AND predecessor_kind='release'
					AND outstanding_deliveries <> '{}'::jsonb AND outstanding_deliveries ->> (?::text) = ?::text`,
					key, id, source.ID, source.ConfigurationIdentity, key, deliveries[key]); err != nil {
					return 0, false, err
				}
			}
			deliveries[key] = id
			if enqueued {
				inserted++
			}
			changed = true
		case err != nil:
			return 0, false, err
		case state == "completed" || state == "discarded" || state == "cancelled":
			delete(deliveries, key)
			changed = true
		}
	}
	return inserted, changed, nil
}

func enqueueCatalogEnrichmentTx(ctx context.Context, tx bun.Tx, client RiverInserter, args MusicBrainzCatalogEntityArgs) (id int64, inserted, finalAttemptRunning bool, err error) {
	opts := args.InsertOpts()
	result, err := client.InsertTx(ctx, tx.Tx, args, &opts)
	if err != nil {
		return 0, false, false, err
	}
	if result == nil || result.Job == nil || result.Job.ID < 1 {
		return 0, false, false, errors.New("enqueue catalog enrichment: River job identity is missing")
	}
	return result.Job.ID, !result.UniqueSkippedAsDuplicate, duplicatesFinalProviderAttempt(result), nil
}
