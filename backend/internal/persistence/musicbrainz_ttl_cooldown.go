package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/uptrace/bun"
)

var ErrMusicBrainzTTLCooling = errors.New("MusicBrainz metadata refresh is cooling")

func musicBrainzTTLCooling(ctx context.Context, tx bun.Tx, operation *Operation, now time.Time) (bool, error) {
	var cooling bool
	err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM provider_musicbrainz_ttl_cooldown
		WHERE provider_source_id=? AND configuration_identity=? AND operation_kind=? AND provider_cache_key=?
		AND cooldown_until>?)`, *operation.ProviderSourceID, *operation.ProviderConfigurationIdentity,
		operation.Kind, *operation.ProviderCacheKey, now).Scan(ctx, &cooling)
	if err != nil {
		return false, fmt.Errorf("read MusicBrainz TTL cooldown: %w", err)
	}
	return cooling, nil
}

func IsMusicBrainzTTLOperation(operation *Operation) bool {
	if operation == nil || operation.ProviderSourceID == nil || operation.ProviderConfigurationIdentity == nil || operation.ProviderCacheKey == nil {
		return false
	}
	switch operation.Kind {
	case "provider_artist_lookup", "provider_release_lookup", "provider_recording_lookup", "provider_artist_release_browse":
	default:
		return false
	}
	var intent struct {
		TTLRefresh bool `json:"ttl_refresh"`
	}
	if json.Unmarshal(operation.InputSnapshot, &intent) != nil {
		return false
	}
	return intent.TTLRefresh
}

// IsRecoverableMusicBrainzTerminalOperation identifies operations owned by
// the fenced terminal-delivery recovery workflow.
func IsRecoverableMusicBrainzTerminalOperation(operation *Operation) bool {
	if IsMusicBrainzTTLOperation(operation) {
		return true
	}
	if operation == nil || operation.ProviderSourceID == nil || operation.ProviderConfigurationIdentity == nil || operation.ProviderCacheKey == nil {
		return false
	}
	switch operation.Kind {
	case "provider_artist_lookup", "provider_release_lookup", "provider_recording_lookup":
		return true
	default:
		return false
	}
}

// musicBrainzTTLIntentSQL mirrors IsMusicBrainzTTLOperation for operation
// queries. alias is a fixed caller-supplied SQL identifier, never user input.
func musicBrainzTTLIntentSQL(alias string) string {
	if alias != "" {
		alias += "."
	}
	return fmt.Sprintf(`%sinput_snapshot @> '{"ttl_refresh":true}'::jsonb`, alias)
}

// recordMusicBrainzTTLFailure is called under the shared configuration lock,
// in the same transaction that changes the active operation to failed.
func recordMusicBrainzTTLFailure(ctx context.Context, tx bun.Tx, operation *Operation) error {
	if !IsMusicBrainzTTLOperation(operation) || operation.FinishedAt == nil {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO provider_musicbrainz_ttl_cooldown
		(provider_source_id,configuration_identity,operation_kind,provider_cache_key,cooldown_until)
		SELECT s.id, ?, ?, ?, ?
		FROM provider_source s JOIN provider p ON p.id=s.provider_id AND p.code='musicbrainz'
		JOIN app_setting a ON a.setting_name='musicbrainz_config_identity' AND a.setting_value=s.configuration_identity
		WHERE s.id=? AND s.configuration_identity=?
		ON CONFLICT (provider_source_id,configuration_identity,operation_kind,provider_cache_key)
		DO UPDATE SET cooldown_until=GREATEST(provider_musicbrainz_ttl_cooldown.cooldown_until,EXCLUDED.cooldown_until)`,
		*operation.ProviderConfigurationIdentity, operation.Kind, *operation.ProviderCacheKey,
		operation.FinishedAt.Add(musicBrainzTTLFailurePause), *operation.ProviderSourceID, *operation.ProviderConfigurationIdentity)
	if err != nil {
		return fmt.Errorf("record MusicBrainz TTL cooldown: %w", err)
	}
	return nil
}

// FailInterruptedMusicBrainzTTL fences startup recovery against replacement
// deliveries, including an operation whose captured River job was absent.
func (repository *SetupManagerRepository) FailInterruptedMusicBrainzTTL(ctx context.Context, expected *Operation, safe string) (bool, error) {
	return repository.failInterruptedMusicBrainzTTL(ctx, expected, safe, false, false)
}

func (repository *SetupManagerRepository) failInterruptedMusicBrainzTTL(ctx context.Context, expected *Operation, safe string, requireTerminal, allowMissing bool) (bool, error) {
	if safe == "" || (!requireTerminal && !IsMusicBrainzTTLOperation(expected)) ||
		(requireTerminal && !IsRecoverableMusicBrainzTerminalOperation(expected)) {
		return false, errors.New("invalid interrupted MusicBrainz TTL operation")
	}
	changed := false
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(?))`, "musicbrainz-config"); err != nil {
			return fmt.Errorf("recover MusicBrainz TTL: lock configuration: %w", err)
		}
		if requireTerminal {
			if expected.RiverJobID == nil {
				return nil
			}
			var job struct {
				Kind        string
				State       string
				OperationID sql.NullString `bun:"operation_id"`
			}
			err := tx.NewRaw(`SELECT kind, state, args->>'operation_id' AS operation_id
				FROM river_job WHERE id=? FOR UPDATE`, *expected.RiverJobID).Scan(ctx, &job)
			if errors.Is(err, sql.ErrNoRows) {
				if !allowMissing {
					return nil
				}
			} else if err != nil {
				return fmt.Errorf("recover MusicBrainz TTL: lock terminal job: %w", err)
			} else if (job.Kind != "provider_fetch_v1" && job.Kind != "operation_v1" && job.Kind != MusicBrainzTTLBackgroundJobKind) ||
				(job.State != "completed" && job.State != "cancelled" && job.State != "discarded") ||
				!job.OperationID.Valid || job.OperationID.String != expected.ID.String() {
				return nil
			}
		}
		operation, err := repository.GetOperationForUpdate(ctx, tx, expected.ID)
		if err != nil {
			return err
		}
		if !IsRecoverableMusicBrainzTerminalOperation(operation) ||
			IsMusicBrainzTTLOperation(operation) != IsMusicBrainzTTLOperation(expected) || operation.Kind != expected.Kind ||
			*operation.ProviderSourceID != *expected.ProviderSourceID ||
			*operation.ProviderConfigurationIdentity != *expected.ProviderConfigurationIdentity ||
			*operation.ProviderCacheKey != *expected.ProviderCacheKey || operation.Attempt != expected.Attempt ||
			operation.ProviderExecutionEpoch != expected.ProviderExecutionEpoch ||
			(operation.RiverJobID == nil) != (expected.RiverJobID == nil) ||
			(operation.RiverJobID != nil && *operation.RiverJobID != *expected.RiverJobID) ||
			(operation.State != "queued" && operation.State != "running") {
			return nil
		}
		now := time.Now().UTC()
		operation.State, operation.SafeError, operation.FinishedAt, operation.UpdatedAt = "failed", &safe, &now, now
		if _, err := tx.NewUpdate().Model(operation).Column("state", "safe_error", "finished_at", "updated_at").WherePK().Exec(ctx); err != nil {
			return fmt.Errorf("recover MusicBrainz TTL: fail operation: %w", err)
		}
		if err := recordMusicBrainzTTLFailure(ctx, tx, operation); err != nil {
			return err
		}
		if err := settleMatchingProviderDependencies(ctx, tx, repository.riverInserter, operation); err != nil {
			return err
		}
		changed = true
		return nil
	})
	return changed, err
}
