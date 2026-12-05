package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

const catalogEnrichmentPageSize = 64

var catalogEnrichmentMBID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

type catalogEnrichmentIntent struct {
	Kind     string    `bun:"predecessor_kind"`
	MBID     uuid.UUID `bun:"predecessor_mbid"`
	Revision int64     `bun:"content_revision"`
	Offset   int       `bun:"next_offset"`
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
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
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
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext(?))`, "musicbrainz-enrichment-dispatch"); err != nil {
			return err
		}
		progressed := false
		capacity := make(map[string]bool, 2)
		for _, predecessorKind := range []string{"discography", "release"} {
			n, progress, hasCapacity, err := dispatchMusicBrainzEnrichmentKind(ctx, tx, client, source, predecessorKind, limit)
			if err != nil {
				return err
			}
			inserted += n
			progressed = progressed || progress
			capacity[predecessorKind] = hasCapacity
		}
		if progressed && (capacity["discography"] || capacity["release"]) {
			var pending bool
			if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM provider_musicbrainz_enrichment
				WHERE provider_source_id=? AND configuration_identity=? AND settled_at IS NULL
				AND ((predecessor_kind='discography' AND ?) OR (predecessor_kind='release' AND ?)))`,
				source.ID, source.ConfigurationIdentity, capacity["discography"], capacity["release"]).Scan(ctx, &pending); err != nil {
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
		return 0, fmt.Errorf("dispatch MusicBrainz enrichment: %w", err)
	}
	return inserted, nil
}

func dispatchMusicBrainzEnrichmentKind(ctx context.Context, tx bun.Tx, client RiverInserter, source ProviderSource, predecessorKind string, limit int) (int, bool, bool, error) {
	entityKind := "release"
	if predecessorKind == "release" {
		entityKind = "recording"
	}
	var active int
	if err := tx.NewRaw(`SELECT count(*) FROM (SELECT 1 FROM river_job WHERE kind=? AND queue=? AND priority=4
  AND state IN ('available','pending','running','retryable','scheduled') AND args->>'entity_kind'=? LIMIT ?) active`,
		(MusicBrainzCatalogEntityArgs{}).Kind(), MusicBrainzFetchQueue, entityKind, limit).Scan(ctx, &active); err != nil {
		return 0, false, false, err
	}
	var intent catalogEnrichmentIntent
	err := tx.NewRaw(`SELECT predecessor_kind,predecessor_mbid,content_revision,next_offset FROM provider_musicbrainz_enrichment
  WHERE provider_source_id=? AND configuration_identity=? AND predecessor_kind=? AND settled_at IS NULL
  ORDER BY predecessor_mbid LIMIT 1`, source.ID, source.ConfigurationIdentity, predecessorKind).Scan(ctx, &intent)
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
	if predecessorKind == "discography" {
		err = tx.NewRaw(`SELECT CASE WHEN content_revision=? AND last_verified_at IS NOT NULL AND release_hints IS NOT NULL AND jsonb_typeof(release_mbids)='array' THEN jsonb_array_length(release_mbids) ELSE 0 END,
			COALESCE(content_revision=? AND last_verified_at IS NOT NULL AND release_hints IS NOT NULL AND jsonb_typeof(release_mbids)='array',false)
   FROM provider_artist_discography WHERE provider_source_id=? AND provider_id=? AND configuration_identity=? AND artist_mbid=? FOR SHARE`,
			intent.Revision, intent.Revision, source.ID, source.ProviderID, source.ConfigurationIdentity, intent.MBID).Scan(ctx, &length, &valid)
	} else {
		err = tx.NewRaw(`SELECT CASE WHEN complete AND content_revision=? AND field_evidence->'__tracks'->>'authority'='3'
   AND field_evidence->'normalized_tracks'=field_evidence->'__tracks' AND jsonb_typeof(fields->'normalized_tracks')='array'
   THEN jsonb_array_length(fields->'normalized_tracks') ELSE 0 END,
   COALESCE(complete AND content_revision=? AND field_evidence->'__tracks'->>'authority'='3'
   AND field_evidence->'normalized_tracks'=field_evidence->'__tracks' AND jsonb_typeof(fields->'normalized_tracks')='array',false)
   FROM provider_source_entity WHERE provider_source_id=? AND provider_id=? AND entity_kind='release' AND provider_key=? FOR SHARE`,
			intent.Revision, intent.Revision, source.ID, source.ProviderID, intent.MBID.String()).Scan(ctx, &length, &valid)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, false, false, err
	}
	var current catalogEnrichmentIntent
	err = tx.NewRaw(`SELECT predecessor_kind,predecessor_mbid,content_revision,next_offset FROM provider_musicbrainz_enrichment
  WHERE provider_source_id=? AND configuration_identity=? AND predecessor_kind=? AND predecessor_mbid=? AND settled_at IS NULL FOR UPDATE`,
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
	if !valid || intent.Offset >= length {
		_, err := tx.ExecContext(ctx, `UPDATE provider_musicbrainz_enrichment SET settled_at=now() WHERE provider_source_id=? AND configuration_identity=? AND predecessor_kind=? AND predecessor_mbid=?`, source.ID, source.ConfigurationIdentity, intent.Kind, intent.MBID)
		return 0, true, active < limit, err
	}
	var items []catalogEnrichmentItem
	if predecessorKind == "discography" {
		err = tx.NewRaw(`SELECT n AS item_offset, COALESCE(d.release_mbids->>n,'') AS item_key FROM provider_artist_discography d
   CROSS JOIN LATERAL generate_series(?,LEAST(? - 1, ? + ? - 1)) n
   WHERE d.provider_source_id=? AND d.configuration_identity=? AND d.artist_mbid=? ORDER BY n`, intent.Offset, length, intent.Offset, catalogEnrichmentPageSize, source.ID, source.ConfigurationIdentity, intent.MBID).Scan(ctx, &items)
	} else {
		err = tx.NewRaw(`SELECT n AS item_offset, COALESCE(e.fields->'normalized_tracks'->n->>'recording_provider_key','') AS item_key FROM provider_source_entity e
   CROSS JOIN LATERAL generate_series(?,LEAST(? - 1, ? + ? - 1)) n
   WHERE e.provider_source_id=? AND e.entity_kind='release' AND e.provider_key=? ORDER BY n`, intent.Offset, length, intent.Offset, catalogEnrichmentPageSize, source.ID, intent.MBID.String()).Scan(ctx, &items)
	}
	if err != nil {
		return 0, false, false, err
	}
	inserted := 0
	offset := intent.Offset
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
		var noJob bool
		if err := tx.NewRaw(`SELECT NOT EXISTS (SELECT 1 FROM river_job WHERE kind=? AND args->>'source_id'=? AND args->>'configuration_identity'=? AND args->>'entity_kind'=? AND args->>'mbid'=?
   AND state IN ('available','pending','running','retryable','scheduled','discarded'))`, (MusicBrainzCatalogEntityArgs{}).Kind(), source.ID.String(), source.ConfigurationIdentity, entityKind, key).Scan(ctx, &noJob); err != nil {
			return 0, false, false, err
		}
		if !ready && noJob {
			if active+inserted >= limit {
				break
			}
			args := MusicBrainzCatalogEntityArgs{SourceID: source.ID, ConfigurationIdentity: source.ConfigurationIdentity, EntityKind: entityKind, MBID: key}
			opts := args.InsertOpts()
			result, err := client.InsertTx(ctx, tx.Tx, args, &opts)
			if err != nil {
				return 0, false, false, err
			}
			if !result.UniqueSkippedAsDuplicate {
				inserted++
			}
		}
		offset++
	}
	_, err = tx.ExecContext(ctx, `UPDATE provider_musicbrainz_enrichment SET next_offset=?,settled_at=CASE WHEN ?>=? THEN now() ELSE NULL END
  WHERE provider_source_id=? AND configuration_identity=? AND predecessor_kind=? AND predecessor_mbid=?`, offset, offset, length, source.ID, source.ConfigurationIdentity, intent.Kind, intent.MBID)
	return inserted, offset != intent.Offset, active+inserted < limit, err
}
