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

	musicBrainzTTLFailurePause = time.Hour
)

// AdmitMusicBrainzTTL atomically checks freshness and admits one saved entity.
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
	lockKey := fmt.Sprintf("%s:%s:%s:%s", operation.Kind, *operation.ProviderSourceID, *operation.ProviderConfigurationIdentity, *operation.ProviderCacheKey)
	err = repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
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
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext(?), hashtext(?))`, "active-provider-operation", lockKey); err != nil {
			return fmt.Errorf("admit MusicBrainz TTL: lock key: %w", err)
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
			result.Status = MusicBrainzTTLMissing
			return nil
		}
		if err != nil {
			return fmt.Errorf("admit MusicBrainz TTL: read freshness: %w", err)
		}
		if checked.After(now.Add(-ttl)) {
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
		if err := repository.createOperationAndEnqueueTx(ctx, tx, operation, client, args, &river.InsertOpts{Priority: priority}); err != nil {
			return err
		}
		result = MusicBrainzTTLAdmission{Status: MusicBrainzTTLAdmitted, Operation: operation}
		return nil
	})
	return result, err
}

// MusicBrainzTTLCandidate identifies a saved, verified provider object.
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
	var candidates []MusicBrainzTTLCandidate
	err := repository.db.NewRaw(`WITH candidates AS (
		SELECT entity_kind AS kind, provider_key AS mbid, last_successful_check_at AS checked_at,
			'provider_' || entity_kind || '_lookup' AS operation_kind,
			entity_kind || '-lookup:' || provider_key AS cache_key
		FROM provider_source_entity
		WHERE provider_source_id=? AND content_revision IS NOT NULL AND last_successful_check_at IS NOT NULL
			AND entity_kind IN ('artist', 'release', 'recording')
			AND provider_key ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
		UNION ALL
		SELECT 'artist_discography', artist_mbid::text, last_verified_at,
			'provider_artist_release_browse', 'artist-discography:' || artist_mbid::text
		FROM provider_artist_discography
		WHERE provider_source_id=? AND configuration_identity=? AND content_revision IS NOT NULL AND last_verified_at IS NOT NULL
	), eligible AS (
	SELECT c.kind, c.mbid, c.checked_at, cd.cooldown_until
	FROM candidates c
	LEFT JOIN provider_musicbrainz_ttl_cooldown cd ON cd.provider_source_id=?
		AND cd.configuration_identity=? AND cd.operation_kind=c.operation_kind AND cd.provider_cache_key=c.cache_key
	WHERE checked_at <= ? AND NOT EXISTS (
		SELECT 1 FROM operation o WHERE o.kind=c.operation_kind AND o.provider_source_id=?
		AND o.provider_configuration_identity=? AND o.provider_cache_key=c.cache_key
		AND o.state IN ('queued','running') AND `+musicBrainzTTLIntentSQL("o")+`
	)
	AND (cd.cooldown_until IS NULL OR cd.cooldown_until <= ?)
	), ordered AS (
	SELECT kind, mbid, checked_at,
		CASE WHEN kind IN ('artist', 'artist_discography') THEN 'artist' ELSE kind END AS cycle_kind,
		GREATEST(checked_at, COALESCE(cooldown_until - (? * interval '1 microsecond'), checked_at)) AS eligible_at
	FROM eligible
	)
	SELECT kind, mbid, checked_at FROM ordered
	ORDER BY min(eligible_at) OVER (PARTITION BY cycle_kind, mbid), cycle_kind, mbid, kind
	LIMIT GREATEST(0, ? - (
		SELECT count(*) FROM operation active
		WHERE active.provider_source_id=? AND active.provider_configuration_identity=?
		AND active.state IN ('queued','running')
		AND `+musicBrainzTTLIntentSQL("active")+`
		AND active.kind IN ('provider_artist_lookup','provider_release_lookup',
			'provider_recording_lookup','provider_artist_release_browse')
	))`,
		sourceID, sourceID, configurationIdentity, sourceID, configurationIdentity, now.Add(-ttl), sourceID, configurationIdentity,
		now, ttl.Microseconds(), limit, sourceID, configurationIdentity).Scan(ctx, &candidates)
	if err != nil {
		return nil, fmt.Errorf("list due MusicBrainz TTL candidates: %w", err)
	}
	return candidates, nil
}
