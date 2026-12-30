package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	appsettings "github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/uptrace/bun"
)

// MusicBrainzTTLAdmission distinguishes a cache miss from a fresh or cooling
// saved entity. Only admitted and reused carry an operation.
type MusicBrainzTTLAdmission struct {
	Status    string
	Operation *Operation
}

const (
	MusicBrainzTTLAdmitted = "admitted"
	MusicBrainzTTLReused   = "reused"
	MusicBrainzTTLFresh    = "fresh"
	MusicBrainzTTLCooling  = "cooling"
	MusicBrainzTTLMissing  = "missing"
	MusicBrainzTTLDeferred = "deferred"

	musicBrainzTTLFailurePause = time.Hour
)

// A published artist can need a first traversal even with a fresh artist card.
// A completed traversal, including an empty one, belongs to the regular TTL.
const initialDiscographySQL = `
	SELECT DISTINCT t.artist_mbid
	FROM (` + publishedArtistTargetsSQL + `) t
	JOIN provider_source s ON s.provider_id=t.provider_id
	JOIN provider p ON p.id=s.provider_id AND p.code='musicbrainz'
	JOIN app_setting cfg ON cfg.setting_name='musicbrainz_config_identity' AND cfg.setting_value=s.configuration_identity
	WHERE s.id=? AND s.configuration_identity=?
		AND NOT EXISTS (SELECT FROM catalog_policy WHERE code=p.code AND NOT enabled)
		AND NOT EXISTS (SELECT FROM musicbrainz_accepted_alias a
			WHERE a.provider_id=p.id AND a.entity_kind='artist' AND a.old_mbid::text=t.artist_mbid)
		AND NOT EXISTS (SELECT FROM provider_artist_discography d
			WHERE d.provider_source_id=s.id AND d.configuration_identity=s.configuration_identity
				AND d.artist_mbid::text=t.artist_mbid)`

// NeedsInitialDiscography rechecks the published target before provider I/O.
// The caller's own active delivery must not exclude it.
func (repository *ProviderCacheRepository) NeedsInitialDiscography(ctx context.Context, source uuid.UUID, identity, mbid string, now time.Time) (bool, error) {
	return needsInitialDiscography(ctx, repository.db, source, identity, mbid, now)
}

func needsInitialDiscography(ctx context.Context, db bun.IDB, source uuid.UUID, identity, mbid string, now time.Time) (bool, error) {
	var needed bool
	err := db.NewRaw(`SELECT EXISTS (SELECT FROM (`+initialDiscographySQL+`) target
		WHERE target.artist_mbid=? AND NOT EXISTS (
			SELECT FROM provider_musicbrainz_ttl_cooldown
			WHERE provider_source_id=? AND configuration_identity=? AND operation_kind='provider_artist_release_browse'
				AND provider_cache_key='artist-discography:' || target.artist_mbid AND cooldown_until>?
		))`, source, identity, mbid, source, identity, now).Scan(ctx, &needed)
	if err != nil {
		return false, fmt.Errorf("check initial MusicBrainz discography: %w", err)
	}
	return needed, nil
}

// A standard refresh cannot supply an independent TTL receipt. Always
// inspect it under active-provider-operation, before reading card evidence.
var errStandardRefreshActive = errors.New("standard catalog refresh active")

func guardStandardRefresh(ctx context.Context, tx bun.Tx, op *Operation) error {
	if op.Kind != "provider_release_lookup" {
		return nil
	}
	var active bool
	err := tx.NewRaw(`SELECT EXISTS (SELECT FROM operation
		WHERE kind='provider_release_lookup' AND provider_source_id=? AND provider_configuration_identity=?
		AND provider_cache_key=? AND state IN ('queued','running') AND provider_explicit_refresh
		AND input_snapshot#>>'{catalog_match_refresh,authority}'='standard')`,
		*op.ProviderSourceID, *op.ProviderConfigurationIdentity, *op.ProviderCacheKey).Scan(ctx, &active)
	if err != nil {
		return err
	}
	if active {
		return errStandardRefreshActive
	}
	return nil
}

func independentReleaseAcquisition(op *Operation) bool {
	if op == nil || op.Kind != "provider_release_lookup" || op.ProviderExplicitRefresh ||
		op.ProviderSourceID == nil || op.ProviderConfigurationIdentity == nil || op.ProviderCacheKey == nil {
		return false
	}
	var intent struct {
		TTL     bool `json:"ttl_refresh"`
		Initial bool `json:"initial_acquisition"`
	}
	return json.Unmarshal(op.InputSnapshot, &intent) == nil && (intent.TTL || intent.Initial)
}

func lockMusicBrainzAcquisition(ctx context.Context, tx bun.Tx, op *Operation) error {
	key := fmt.Sprintf("%s:%s:%s:%s", op.Kind, *op.ProviderSourceID, *op.ProviderConfigurationIdentity, *op.ProviderCacheKey)
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('active-provider-operation'),hashtext(?))`, key); err != nil {
		return err
	}
	return guardStandardRefresh(ctx, tx, op)
}

// AdmitMusicBrainzTTL atomically checks freshness and admits one eligible entity.
// Lock order matches ordinary operation admission: output gate, configuration,
// release binding, and finally the per-key admission lock. No provider entity
// row lock is held while a worker is doing provider I/O.
func (repository *SetupManagerRepository) AdmitMusicBrainzTTL(
	ctx context.Context, operation *Operation, client RiverInserter, args river.JobArgs,
	ttl time.Duration, now time.Time, priority int,
) (MusicBrainzTTLAdmission, error) {
	var result MusicBrainzTTLAdmission
	if operation == nil || client == nil || args == nil || ttl <= 0 || now.IsZero() ||
		operation.ProviderSourceID == nil || operation.ProviderConfigurationIdentity == nil ||
		operation.ProviderCacheKey == nil || operation.State != "queued" || priority < 1 || priority > 4 {
		return result, errors.New("invalid MusicBrainz TTL admission")
	}
	var kind, key string
	switch operation.Kind {
	case "provider_artist_lookup":
		kind, key = "artist", "artist-lookup:"
	case "provider_release_lookup":
		kind, key = "release", "release-lookup:"
	case "provider_recording_lookup":
		kind, key = "recording", "recording-lookup:"
	case "provider_artist_release_browse":
		kind, key = "artist_discography", "artist-discography:"
	default:
		return result, errors.New("unsupported MusicBrainz TTL operation")
	}
	mbid := strings.TrimPrefix(*operation.ProviderCacheKey, key)
	parsed, err := uuid.Parse(mbid)
	if err != nil || mbid != parsed.String() || *operation.ProviderCacheKey != key+mbid {
		return result, errors.New("invalid MusicBrainz TTL cache key")
	}
	var intent struct {
		TTLRefresh bool   `json:"ttl_refresh"`
		MBID       string `json:"mbid"`
	}
	if json.Unmarshal(operation.InputSnapshot, &intent) != nil || !intent.TTLRefresh || intent.MBID != mbid || operation.ProviderExplicitRefresh {
		return result, errors.New("invalid MusicBrainz TTL intent")
	}
	err = repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := CheckCatalogEnabled(ctx, tx, "musicbrainz"); err != nil {
			return err
		}
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("admit MusicBrainz TTL: lock output gate: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(?))`, "musicbrainz-config"); err != nil {
			return fmt.Errorf("admit MusicBrainz TTL: lock configuration: %w", err)
		}
		var current bool
		if err := tx.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM provider_source s JOIN provider p ON p.id=s.provider_id AND p.code='musicbrainz'
			JOIN app_setting a ON a.setting_name='musicbrainz_config_identity' AND a.setting_value=s.configuration_identity
			WHERE s.id=? AND s.configuration_identity=?
		)`, *operation.ProviderSourceID, *operation.ProviderConfigurationIdentity).Scan(ctx, &current); err != nil {
			return fmt.Errorf("admit MusicBrainz TTL: check configuration: %w", err)
		}
		if !current {
			return errors.New("admit MusicBrainz TTL: configuration changed")
		}
		// Settings writes use the exclusive configuration lock. Refresh the
		// cutoff here so a concurrent TTL edit cannot admit work based on an
		// obsolete interval; absent settings retain the caller's default.
		var savedTTL string
		err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name=?`,
			appsettings.MusicBrainzMetadataTTLHoursKey).Scan(ctx, &savedTTL)
		if err == nil {
			hours, parseErr := strconv.Atoi(savedTTL)
			if parseErr != nil || hours < appsettings.MinMusicBrainzMetadataTTLHours || hours > appsettings.MaxMusicBrainzMetadataTTLHours {
				return errors.New("admit MusicBrainz TTL: invalid configured TTL")
			}
			ttl = time.Duration(hours) * time.Hour
		} else if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("admit MusicBrainz TTL: read configured TTL: %w", err)
		}
		if operation.MusicBrainzReleaseBinding != nil {
			if kind != "release" || !strings.EqualFold(operation.MusicBrainzReleaseBinding.MBID, mbid) {
				return errors.New("admit MusicBrainz TTL: invalid release binding")
			}
			if err := repository.ValidateMusicBrainzReleaseBindingTx(ctx, tx, *operation.MusicBrainzReleaseBinding); err != nil {
				return fmt.Errorf("admit MusicBrainz TTL: %w", err)
			}
		}
		if err := lockMusicBrainzAcquisition(ctx, tx, operation); err != nil {
			if errors.Is(err, errStandardRefreshActive) {
				result.Status = MusicBrainzTTLDeferred
				return nil
			}
			return err
		}
		lookupKind := kind
		if kind == "artist_discography" {
			lookupKind = "artist"
		}
		pending, aliased, err := musicBrainzPendingTargetState(ctx, tx, *operation.ProviderSourceID, *operation.ProviderConfigurationIdentity, lookupKind, mbid)
		if err != nil {
			return err
		}
		if aliased {
			result.Status = MusicBrainzTTLFresh
			return nil
		}
		var checked time.Time
		if kind == "artist_discography" {
			err = tx.NewRaw(`SELECT last_verified_at FROM provider_artist_discography
				WHERE provider_source_id=? AND configuration_identity=? AND artist_mbid=? AND content_revision IS NOT NULL AND last_verified_at IS NOT NULL`,
				*operation.ProviderSourceID, *operation.ProviderConfigurationIdentity, parsed).Scan(ctx, &checked)
		} else {
			err = tx.NewRaw(`SELECT last_successful_check_at FROM provider_source_entity
				WHERE provider_source_id=? AND entity_kind=? AND provider_key=? AND content_revision IS NOT NULL AND last_successful_check_at IS NOT NULL`,
				*operation.ProviderSourceID, kind, mbid).Scan(ctx, &checked)
		}
		if errors.Is(err, sql.ErrNoRows) {
			// A missing projection must not let initial acquisition bypass a
			// still-active TTL delivery or a concurrently committed failure.
			cooling, err := musicBrainzTTLCooling(ctx, tx, operation, now)
			if err != nil {
				return err
			}
			if cooling {
				result.Status = MusicBrainzTTLCooling
				return nil
			}
			existing := new(Operation)
			err = tx.NewSelect().Model(existing).
				Where("kind = ?", operation.Kind).
				Where("provider_source_id = ?", *operation.ProviderSourceID).
				Where("provider_configuration_identity = ?", *operation.ProviderConfigurationIdentity).
				Where("provider_cache_key = ?", *operation.ProviderCacheKey).
				Where(musicBrainzTTLIntentSQL("")).
				Where("state IN ('queued','running')").Order("created_at DESC").Limit(1).Scan(ctx)
			if err == nil {
				result = MusicBrainzTTLAdmission{Status: MusicBrainzTTLReused, Operation: existing}
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("admit MusicBrainz TTL: read active operation for missing projection: %w", err)
			}
			cooling, err = musicBrainzTTLCooling(ctx, tx, operation, now)
			if err != nil {
				return err
			}
			if cooling {
				result.Status = MusicBrainzTTLCooling
				return nil
			}
			pending, aliased, err = musicBrainzPendingTargetState(ctx, tx, *operation.ProviderSourceID, *operation.ProviderConfigurationIdentity, lookupKind, mbid)
			if err != nil {
				return err
			}
			if aliased {
				result.Status = MusicBrainzTTLFresh
				return nil
			}
			if kind == "artist_discography" {
				pending, err = needsInitialDiscography(ctx, tx, *operation.ProviderSourceID, *operation.ProviderConfigurationIdentity, mbid, now)
				if err != nil {
					return err
				}
			}
			if pending {
				if err := repository.createOperationAndEnqueueTx(ctx, tx, operation, client, args, &river.InsertOpts{Priority: priority}); err != nil {
					return err
				}
				result = MusicBrainzTTLAdmission{Status: MusicBrainzTTLAdmitted, Operation: operation}
				return nil
			}
			if operation.MusicBrainzReleaseBinding != nil {
				// Keep the binding and key locked through initial insertion.
				// A second transaction could miss an entire explicit refresh.
				initial := *operation
				initial.InputSnapshot, err = json.Marshal(struct {
					SchemaVersion      int    `json:"schema_version"`
					MBID               string `json:"mbid"`
					InitialAcquisition bool   `json:"initial_acquisition"`
				}{1, mbid, true})
				if err != nil {
					return err
				}
				if err := repository.createOperationAndEnqueueTx(ctx, tx, &initial, client, args, nil); err != nil {
					return err
				}
				result = MusicBrainzTTLAdmission{Status: MusicBrainzTTLAdmitted, Operation: &initial}
				return nil
			}
			result.Status = MusicBrainzTTLMissing
			return nil
		}
		if err != nil {
			return fmt.Errorf("admit MusicBrainz TTL: read freshness: %w", err)
		}
		if checked.After(now.Add(-ttl)) && (!pending || kind == "artist_discography") {
			result.Status = MusicBrainzTTLFresh
			return nil
		}
		cooling, err := musicBrainzTTLCooling(ctx, tx, operation, now)
		if err != nil {
			return err
		}
		if cooling {
			result.Status = MusicBrainzTTLCooling
			return nil
		}
		existing := new(Operation)
		err = tx.NewSelect().Model(existing).
			Where("kind = ?", operation.Kind).
			Where("provider_source_id = ?", *operation.ProviderSourceID).
			Where("provider_configuration_identity = ?", *operation.ProviderConfigurationIdentity).
			Where("provider_cache_key = ?", *operation.ProviderCacheKey).
			Where(musicBrainzTTLIntentSQL("")).
			Where("state IN ('queued', 'running')").Order("created_at DESC").Limit(1).Scan(ctx)
		if err == nil {
			if priority < 4 && existing.RiverJobID != nil {
				if _, err := tx.ExecContext(ctx, `UPDATE river_job SET priority=LEAST(priority, ?),
					kind=CASE WHEN kind=? THEN ? ELSE kind END
					WHERE id=? AND state IN ('available', 'scheduled', 'retryable')`, priority, MusicBrainzTTLBackgroundJobKind, args.Kind(), *existing.RiverJobID); err != nil {
					return fmt.Errorf("admit MusicBrainz TTL: promote delivery: %w", err)
				}
			}
			result = MusicBrainzTTLAdmission{Status: MusicBrainzTTLReused, Operation: existing}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("admit MusicBrainz TTL: read active operation: %w", err)
		}
		// A delivery may have failed between the first cooldown read and the
		// active-operation read. Recheck after observing no active delivery.
		cooling, err = musicBrainzTTLCooling(ctx, tx, operation, now)
		if err != nil {
			return err
		}
		if cooling {
			result.Status = MusicBrainzTTLCooling
			return nil
		}
		pending, aliased, err = musicBrainzPendingTargetState(ctx, tx, *operation.ProviderSourceID, *operation.ProviderConfigurationIdentity, lookupKind, mbid)
		if err != nil {
			return err
		}
		if aliased || (checked.After(now.Add(-ttl)) && (!pending || kind == "artist_discography")) {
			result.Status = MusicBrainzTTLFresh
			return nil
		}
		if err := repository.createOperationAndEnqueueTx(ctx, tx, operation, client, args, &river.InsertOpts{Priority: priority}); err != nil {
			return err
		}
		result = MusicBrainzTTLAdmission{Status: MusicBrainzTTLAdmitted, Operation: operation}
		return nil
	})
	return result, err
}

// Pending targets require an accepted direct response from this configuration,
// even when a prior configuration left a fresh shared source projection.
func musicBrainzPendingTargetState(ctx context.Context, tx bun.Tx, sourceID uuid.UUID, identity, kind, mbid string) (bool, bool, error) {
	var pending, aliased bool
	err := tx.NewRaw(`SELECT
		EXISTS (SELECT 1 FROM musicbrainz_lookup_issue i
			WHERE i.provider_source_id=s.id AND i.configuration_identity=? AND i.entity_kind=?
				AND i.status='replacement_pending' AND i.replacement_mbid=?::uuid
				AND (i.entity_kind<>'release' OR NOT EXISTS (SELECT 1 `+musicBrainzRetiredReleaseFrom+`
					AND previous.provider_id=s.provider_id AND previous.provider_key=i.mbid::text))
				AND NOT EXISTS (SELECT 1 FROM provider_response_cache c
					JOIN provider_source_entity e ON e.provider_source_id=c.provider_source_id AND e.provider_id=c.provider_id
						AND e.entity_kind=i.entity_kind AND e.provider_key=i.replacement_mbid::text
					WHERE c.provider_source_id=s.id AND c.provider_id=s.provider_id
						AND c.cache_key=? AND c.accepted_generation IS NOT NULL
						AND c.accepted_configuration_identity=? AND e.last_successful_check_at >= i.observed_at)),
		EXISTS (SELECT 1 FROM musicbrainz_accepted_alias a
			WHERE a.provider_id=s.provider_id AND a.entity_kind=? AND a.old_mbid=?::uuid)
		OR (?='release' AND EXISTS (SELECT 1 `+musicBrainzRetiredReleaseFrom+`
			AND previous.provider_id=s.provider_id AND previous.provider_key=?))
		FROM provider_source s WHERE s.id=?`,
		identity, kind, mbid, kind+"-lookup:"+mbid, identity, kind, mbid, kind, mbid, sourceID).Scan(ctx, &pending, &aliased)
	if err != nil {
		return false, false, fmt.Errorf("check MusicBrainz pending target: %w", err)
	}
	return pending, aliased, nil
}

// MusicBrainzTTLCandidate identifies a due object, pending replacement or first traversal.
type MusicBrainzTTLCandidate struct {
	Kind      string    `bun:"kind"`
	MBID      string    `bun:"mbid"`
	CheckedAt time.Time `bun:"checked_at"`
}

// ListMusicBrainzTTLDue filters active and recently failed keys before applying
// the budget, so a busy or failing oldest key cannot starve the next one.
// Each eligible component is ordered by the later of expiry and its last
// failure's cooldown deadline. Due artist card and discography components share
// the earliest of their eligibility times as one logical cycle, while retaining
// independent budget slots, freshness and cooldown.
// The same budget caps outstanding TTL work for this source and configuration;
// manual admissions do not depend on this sweep limit.
func (repository *SetupManagerRepository) ListMusicBrainzTTLDue(
	ctx context.Context, sourceID uuid.UUID, configurationIdentity string, ttl time.Duration, now time.Time, limit int,
) ([]MusicBrainzTTLCandidate, error) {
	if sourceID == uuid.Nil || configurationIdentity == "" || ttl <= 0 || now.IsZero() || limit < 1 {
		return nil, errors.New("invalid MusicBrainz TTL sweep")
	}
	if err := CheckCatalogEnabled(ctx, repository.db, "musicbrainz"); err != nil {
		return nil, err
	}
	var candidates []MusicBrainzTTLCandidate
	err := repository.db.NewRaw(`WITH candidates AS (
		SELECT e.entity_kind AS kind, e.provider_key AS mbid, GREATEST(e.last_successful_check_at, i.observed_at) AS checked_at,
			'provider_' || e.entity_kind || '_lookup' AS operation_kind,
			e.entity_kind || '-lookup:' || e.provider_key AS cache_key, false AS initial
		FROM provider_source_entity e
		LEFT JOIN musicbrainz_lookup_issue i ON i.provider_source_id=e.provider_source_id AND i.configuration_identity=?
			AND i.entity_kind=e.entity_kind AND i.mbid::text=e.provider_key AND i.status='replacement_pending'
		WHERE e.provider_source_id=? AND e.content_revision IS NOT NULL AND e.last_successful_check_at IS NOT NULL
			AND e.entity_kind IN ('artist', 'release', 'recording')
			AND e.provider_key ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
			AND (e.entity_kind<>'release' OR NOT EXISTS (SELECT 1 `+musicBrainzRetiredReleaseFrom+`
				AND previous.provider_id=e.provider_id AND previous.provider_key=e.provider_key))
		UNION ALL
		SELECT 'artist_discography', artist_mbid::text, last_verified_at,
			'provider_artist_release_browse', 'artist-discography:' || artist_mbid::text, false
		FROM provider_artist_discography
		WHERE provider_source_id=? AND configuration_identity=? AND content_revision IS NOT NULL AND last_verified_at IS NOT NULL
		UNION ALL
		SELECT i.entity_kind, i.replacement_mbid::text,
			LEAST(min(i.observed_at), ?) - (? * interval '1 microsecond'),
			'provider_' || i.entity_kind || '_lookup',
			i.entity_kind || '-lookup:' || i.replacement_mbid::text, false
		FROM musicbrainz_lookup_issue i
		JOIN provider_source source ON source.id=i.provider_source_id AND source.configuration_identity=i.configuration_identity
		WHERE i.provider_source_id=? AND i.configuration_identity=? AND i.status='replacement_pending'
			AND (i.entity_kind<>'release' OR NOT EXISTS (SELECT 1 `+musicBrainzRetiredReleaseFrom+`
				AND previous.provider_id=source.provider_id AND previous.provider_key IN (i.mbid::text,i.replacement_mbid::text)))
			AND NOT EXISTS (
				SELECT 1 FROM provider_response_cache response
				JOIN provider_source_entity checked ON checked.provider_source_id=response.provider_source_id
					AND checked.provider_id=response.provider_id AND checked.entity_kind=i.entity_kind
					AND checked.provider_key=i.replacement_mbid::text
				WHERE response.provider_source_id=i.provider_source_id
					AND response.cache_key=i.entity_kind || '-lookup:' || i.replacement_mbid::text
					AND response.accepted_generation IS NOT NULL AND response.accepted_configuration_identity=i.configuration_identity
					AND checked.last_successful_check_at >= i.observed_at
			)
			AND NOT EXISTS (
				SELECT 1 FROM provider_source_entity e
				WHERE e.provider_source_id=i.provider_source_id AND e.entity_kind=i.entity_kind
					AND e.provider_key=i.replacement_mbid::text
					AND e.content_revision IS NOT NULL AND e.last_successful_check_at IS NOT NULL
					AND e.last_successful_check_at <= ?
			)
		GROUP BY i.entity_kind, i.replacement_mbid
		UNION ALL
		SELECT 'artist_discography', artist_mbid, ?::timestamptz,
			'provider_artist_release_browse', 'artist-discography:' || artist_mbid, true
		FROM (`+initialDiscographySQL+`) target
	), active_browse AS (
		SELECT DISTINCT 'recording-lookup:' || jsonb_array_elements_text(args->'recording_ids') AS cache_key
		FROM river_job
		WHERE kind=? AND queue=? AND args->>'source_id'=? AND args->>'configuration_identity'=?
			AND args->>'ttl'='true' AND state IN ('available','pending','running','retryable','scheduled')
	), eligible AS (
	SELECT c.kind, c.mbid, c.checked_at, c.initial, cd.cooldown_until
	FROM candidates c
	LEFT JOIN provider_musicbrainz_ttl_cooldown cd ON cd.provider_source_id=?
		AND cd.configuration_identity=? AND cd.operation_kind=c.operation_kind AND cd.provider_cache_key=c.cache_key
	WHERE checked_at <= ? AND NOT EXISTS (
		SELECT 1 FROM operation o WHERE o.kind=c.operation_kind AND o.provider_source_id=?
		AND o.provider_configuration_identity=? AND o.provider_cache_key=c.cache_key
		AND o.state IN ('queued','running') AND (`+musicBrainzTTLIntentSQL("o")+`
			OR (o.provider_explicit_refresh AND o.input_snapshot#>>'{catalog_match_refresh,authority}'='standard'))
	)
		AND NOT EXISTS (SELECT 1 FROM active_browse b WHERE b.cache_key=c.cache_key)
		AND (cd.cooldown_until IS NULL OR cd.cooldown_until <= ?)
		AND NOT EXISTS (
			SELECT 1 FROM provider_source s JOIN musicbrainz_accepted_alias a ON a.provider_id=s.provider_id
			WHERE s.id=? AND a.entity_kind=CASE WHEN c.kind='artist_discography' THEN 'artist' ELSE c.kind END
				AND a.old_mbid::text=c.mbid
		)
	), ordered AS (
	SELECT kind, mbid, checked_at, initial,
		CASE WHEN kind IN ('artist', 'artist_discography') THEN 'artist' ELSE kind END AS cycle_kind,
		GREATEST(checked_at, COALESCE(cooldown_until - (? * interval '1 microsecond'), checked_at)) AS eligible_at
	FROM eligible
	)
	SELECT kind, mbid, checked_at FROM ordered
	-- Every fifth minute let one missing list compete ahead of ordinary
	-- expirations, still within the same outstanding-work limit.
	ORDER BY (initial AND ? AND row_number() OVER (PARTITION BY initial ORDER BY mbid)=1) DESC, initial, min(eligible_at) OVER (PARTITION BY initial, cycle_kind, mbid), cycle_kind, mbid, kind
	-- Reserve each browse target once, including during handoff to a direct lookup.
	LIMIT GREATEST(0, ? - (SELECT count(*) FROM active_browse) - (
		SELECT count(*) FROM operation active
		WHERE active.provider_source_id=? AND active.provider_configuration_identity=?
		AND active.state IN ('queued','running')
		AND `+musicBrainzTTLIntentSQL("active")+`
		AND active.kind IN ('provider_artist_lookup','provider_release_lookup',
			'provider_recording_lookup','provider_artist_release_browse')
		AND (active.kind<>'provider_recording_lookup' OR NOT EXISTS (
			SELECT 1 FROM active_browse b WHERE b.cache_key=active.provider_cache_key))
	))`,
		configurationIdentity, sourceID, sourceID, configurationIdentity, now, ttl.Microseconds(), sourceID, configurationIdentity, now.Add(-ttl),
		now.Add(-ttl), sourceID, configurationIdentity,
		(MusicBrainzCatalogEntityArgs{}).Kind(), MusicBrainzFetchQueue, sourceID.String(), configurationIdentity,
		sourceID, configurationIdentity, now.Add(-ttl), sourceID, configurationIdentity,
		now, sourceID, ttl.Microseconds(), now.Unix()/60%5 == 0, limit, sourceID, configurationIdentity).Scan(ctx, &candidates)
	if err != nil {
		return nil, fmt.Errorf("list due MusicBrainz TTL candidates: %w", err)
	}
	return candidates, nil
}

// This key survives River cleanup. Ticket allocation and page handoffs must
// not change it. A later successful direct check starts a new TTL cycle.
const ttlRecordingBrowseObligations = `SELECT r.provider_source_id, s.configuration_identity,
	c.provider_key::uuid AS recording_mbid, r.provider_key::uuid AS release_mbid,
	concat_ws(':', r.content_revision, c.content_revision, extract(epoch FROM c.last_successful_check_at)) AS obligation
	FROM provider_source_entity r
	JOIN provider_source s ON s.id=r.provider_source_id AND s.configuration_identity=?
	JOIN provider_source_entity c ON c.provider_source_id=r.provider_source_id AND c.entity_kind='recording'
	WHERE r.provider_source_id=? AND r.entity_kind='release' AND r.provider_key=? AND r.content_revision>0
	AND c.provider_key IN (?) AND c.content_revision>0 AND c.last_successful_check_at IS NOT NULL
	AND NOT EXISTS (SELECT 1 FROM musicbrainz_accepted_alias a WHERE a.provider_id=s.provider_id
		AND a.entity_kind='recording' AND a.old_mbid::text=c.provider_key)
	AND NOT EXISTS (SELECT 1 FROM musicbrainz_lookup_issue i
		WHERE i.provider_source_id=s.id AND i.configuration_identity=s.configuration_identity
		AND i.entity_kind='recording' AND i.status='replacement_pending'
		AND c.provider_key IN (i.mbid::text,i.replacement_mbid::text))`

// TTLRecordingBrowseTargets leaves pending replacements and previously
// attempted release/recording pairs to the ordinary direct admission checks.
func (repository *ProviderCacheRepository) TTLRecordingBrowseTargets(ctx context.Context, scope MatchingCanonicalScope, release string, targets []string) ([]string, error) {
	var eligible []string
	err := repository.db.NewRaw(`SELECT t.recording_mbid::text FROM (`+ttlRecordingBrowseObligations+`) t
		WHERE NOT EXISTS (SELECT 1 FROM provider_recording_ttl_browse b
			WHERE b.provider_source_id=t.provider_source_id AND b.configuration_identity=t.configuration_identity
			AND b.release_mbid=t.release_mbid AND b.recording_mbid=t.recording_mbid AND b.obligation=t.obligation)
		ORDER BY t.recording_mbid`, scope.ConfigurationIdentity, scope.ProviderSourceID, release, bun.List(targets)).Scan(ctx, &eligible)
	return eligible, err
}
