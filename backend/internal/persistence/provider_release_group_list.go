package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type MusicBrainzGroupArgs struct {
	SourceID              uuid.UUID `json:"source_id" river:"unique"`
	ConfigurationIdentity string    `json:"configuration_identity" river:"unique"`
	GroupMBID             string    `json:"group_mbid" river:"unique"`
}

// Only accepted fields on the bound edition can qualify a compilation.
// A cached sibling or a display name alone is not evidence.
const compilationGroupsSQL = `WITH current_source AS (
	SELECT s.id,s.provider_id,s.configuration_identity FROM provider_source s
	JOIN provider p ON p.id=s.provider_id AND p.code='musicbrainz'
	JOIN app_setting a ON a.setting_name='musicbrainz_config_identity' AND a.setting_value=s.configuration_identity
	WHERE s.id=? AND s.configuration_identity=?
	AND NOT EXISTS (SELECT 1 FROM catalog_policy WHERE code=p.code AND NOT enabled)
), compilation_groups AS (
	SELECT DISTINCT s.id AS source_id,s.configuration_identity,lower(e.fields#>>'{release-group,id}') AS group_mbid
	FROM current_source s
	JOIN provider_local_release b ON b.provider_id=s.provider_id
	JOIN provider_source_entity e ON e.provider_source_id=s.id AND e.provider_id=b.provider_id
		AND e.entity_kind='release' AND e.provider_key=b.binding_provider_key
	WHERE jsonb_exists(e.field_evidence,'release-group')
	AND e.fields#>>'{release-group,id}' ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[1-5][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$'
	AND (e.fields#>'{release-group,secondary-types}' @> '["Compilation"]'::jsonb
		OR (jsonb_exists(e.field_evidence,'artist-credit') AND EXISTS (
			SELECT 1 FROM jsonb_array_elements(CASE WHEN jsonb_typeof(e.fields->'artist-credit')='array'
				THEN e.fields->'artist-credit' ELSE '[]'::jsonb END) credit
			WHERE lower(credit#>>'{artist,id}')='89ad4ac3-39f7-470e-963a-56509c546377')))
) `

const dueCompilationGroupsSQL = `
	FROM compilation_groups g
	LEFT JOIN provider_release_group_list l ON l.provider_source_id=g.source_id
		AND l.configuration_identity=g.configuration_identity AND l.group_mbid::text=g.group_mbid
	WHERE (l.last_verified_at IS NULL OR l.last_verified_at<=?)`

func (repository *ProviderCacheRepository) EnqueueDueGroups(ctx context.Context, client RiverInserter, source uuid.UUID, identity string, now, cutoff time.Time) error {
	if client == nil {
		return errors.New("enqueue MusicBrainz group: missing River client")
	}
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext('musicbrainz-config'))`); err != nil {
			return err
		}
		args := MusicBrainzGroupArgs{SourceID: source, ConfigurationIdentity: identity}
		// River retains terminal deliveries. Measure cooldown from the last
		// failed attempt, independently of when the traversal was queued.
		err := tx.NewRaw(compilationGroupsSQL+"SELECT g.group_mbid"+dueCompilationGroupsSQL+`
			AND NOT EXISTS (SELECT 1 FROM river_job j WHERE j.kind=?
				AND j.state IN ('available','pending','running')
				AND j.args->>'source_id'=g.source_id::text
				AND j.args->>'configuration_identity'=g.configuration_identity)
			AND NOT EXISTS (SELECT 1 FROM river_job last_job WHERE last_job.id=l.last_job_id
				AND (last_job.state IN ('retryable','scheduled')
					OR (last_job.state IN ('discarded','cancelled') AND last_job.finalized_at>?)))
			ORDER BY l.last_job_id NULLS FIRST,g.group_mbid LIMIT 1`,
			source, identity, cutoff, args.Kind(), now.Add(-musicBrainzTTLFailurePause)).Scan(ctx, &args.GroupMBID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("select due MusicBrainz group: %w", err)
		}
		result, err := client.InsertTx(ctx, tx.Tx, args, nil)
		if err != nil {
			return fmt.Errorf("enqueue MusicBrainz group: %w", err)
		}
		if result == nil || result.Job == nil || result.Job.ID < 1 {
			return errors.New("enqueue MusicBrainz group: missing River job")
		}
		if result.UniqueSkippedAsDuplicate {
			return nil
		}
		// Rotate even failed walks to the back without extending freshness.
		_, err = tx.ExecContext(ctx, `INSERT INTO provider_release_group_list
			(provider_source_id,configuration_identity,group_mbid,last_job_id)
			VALUES (?,?,?,?) ON CONFLICT (provider_source_id,configuration_identity,group_mbid)
			DO UPDATE SET last_job_id=EXCLUDED.last_job_id`, source, identity, args.GroupMBID, result.Job.ID)
		return err
	})
}

func (repository *ProviderCacheRepository) GroupDue(ctx context.Context, args MusicBrainzGroupArgs, cutoff time.Time) (time.Time, bool, error) {
	var previous sql.NullTime
	err := repository.db.NewRaw(compilationGroupsSQL+"SELECT l.last_verified_at"+dueCompilationGroupsSQL+" AND g.group_mbid=?",
		args.SourceID, args.ConfigurationIdentity, cutoff, args.GroupMBID).Scan(ctx, &previous)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("read MusicBrainz group freshness: %w", err)
	}
	return previous.Time, true, nil
}

// SaveGroupList accepts only a complete traversal. A stale delivery is a no-op.
func (repository *ProviderCacheRepository) SaveGroupList(ctx context.Context, args MusicBrainzGroupArgs, previous, checked time.Time, keys []string) error {
	checked = checked.UTC().Truncate(time.Microsecond)
	if !checked.After(previous) {
		return nil
	}
	for _, key := range keys {
		if !providerValidMBID(key) {
			return fmt.Errorf("invalid MusicBrainz release group member")
		}
	}
	if keys == nil {
		keys = []string{}
	}
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext('musicbrainz-config'))`); err != nil {
			return err
		}
		var old struct {
			Checked sql.NullTime `bun:"last_verified_at"`
			Keys    []string     `bun:"release_mbids"`
			Pending []string     `bun:"pending_release_mbids"`
		}
		err := tx.NewRaw(`SELECT last_verified_at,release_mbids,pending_release_mbids FROM provider_release_group_list
			WHERE provider_source_id=? AND configuration_identity=? AND group_mbid=? FOR UPDATE`,
			args.SourceID, args.ConfigurationIdentity, args.GroupMBID).Scan(ctx, &old)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read previous MusicBrainz group: %w", err)
		}
		if !previous.Equal(old.Checked.Time) {
			return nil
		}
		changed := !old.Checked.Valid || !slices.Equal(old.Keys, keys)
		if !old.Checked.Valid && len(keys) > 0 {
			if err := tx.NewRaw(`SELECT b.binding_provider_key FROM provider_local_release b
				JOIN provider_source s ON s.provider_id=b.provider_id
				WHERE s.id=? AND s.configuration_identity=? AND b.binding_provider_key IN (?)`,
				args.SourceID, args.ConfigurationIdentity, bun.List(keys)).Scan(ctx, &old.Keys); err != nil {
				return fmt.Errorf("read bound MusicBrainz editions: %w", err)
			}
		}
		rawKeys, err := json.Marshal(keys)
		if err != nil {
			return err
		}
		rawPending, err := json.Marshal(pendingReleaseMBIDs(old.Keys, old.Pending, keys))
		if err != nil {
			return err
		}
		// The admission row stays locked through this eligibility check.
		var group uuid.UUID
		var revision int64
		var pending bool
		err = tx.NewRaw(compilationGroupsSQL+`
			UPDATE provider_release_group_list l SET
				last_verified_at=?,release_mbids=?::jsonb,pending_release_mbids=?::jsonb,
				content_revision=l.content_revision + CASE WHEN ? THEN 1 ELSE 0 END
			FROM compilation_groups g WHERE g.group_mbid=? AND l.group_mbid::text=g.group_mbid
			AND l.provider_source_id=g.source_id AND l.configuration_identity=g.configuration_identity
			RETURNING l.group_mbid,l.content_revision,jsonb_array_length(l.pending_release_mbids)>0`,
			args.SourceID, args.ConfigurationIdentity, checked, string(rawKeys), string(rawPending), changed, args.GroupMBID).
			Scan(ctx, &group, &revision, &pending)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("save MusicBrainz group: %w", err)
		}
		if !pending {
			if len(old.Pending) != 0 {
				return clearPendingScores(ctx, tx, args.SourceID, args.ConfigurationIdentity, "release_group:"+group.String())
			}
			return nil
		}
		accepted, err := upsertMusicBrainzEnrichmentIntentTx(ctx, tx, args.SourceID, args.ConfigurationIdentity,
			musicBrainzEnrichmentReleaseGroup, group, revision, true)
		if err != nil {
			return err
		}
		if !accepted {
			return errors.New("save MusicBrainz group: enrichment intent has a newer revision")
		}
		return nil
	})
}
