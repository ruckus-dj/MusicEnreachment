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

// IsRecoverableProviderTerminalOperation identifies provider fetch operations
// whose exact delivery can be settled by terminal recovery.
func IsRecoverableProviderTerminalOperation(operation *Operation) bool {
	if operation == nil || operation.ProviderSourceID == nil || operation.ProviderConfigurationIdentity == nil || operation.ProviderCacheKey == nil {
		return false
	}
	switch operation.Kind {
	case "provider_artist_lookup", "provider_release_lookup", "provider_recording_lookup",
		"provider_artist_search", "provider_release_search", "provider_recording_search",
		"provider_artist_release_browse", "provider_acoustid_lookup":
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
	if operation == nil || operation.FinishedAt == nil ||
		(!IsMusicBrainzTTLOperation(operation) && !recordingIdentityLookupFailed(operation)) {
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
	if !IsMusicBrainzTTLOperation(expected) {
		return false, errors.New("invalid interrupted MusicBrainz TTL operation")
	}
	// Startup already checked River liveness; unlike online recovery, it can
	// also recover operations with no registered job.
	return repository.failInterruptedMusicBrainzTTL(ctx, expected, safe, nil)
}

var errStaleTerminalProviderDelivery = errors.New("terminal provider delivery changed during recovery")

func (repository *SetupManagerRepository) failInterruptedMusicBrainzTTL(
	ctx context.Context, expected *Operation, safe string, terminal *terminalProviderRiverStamp,
) (bool, error) {
	if safe == "" || !IsRecoverableProviderTerminalOperation(expected) {
		return false, errors.New("invalid interrupted MusicBrainz TTL operation")
	}
	changed := false
	err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		configLock := "musicbrainz-config"
		if expected.Kind == "provider_acoustid_lookup" {
			configLock = "acoustid-config"
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(?))`, configLock); err != nil {
			return fmt.Errorf("recover provider operation: lock configuration: %w", err)
		}
		// River can discard the only attempt after acceptance committed.
		if recovered, err := recoverMediaProvider(ctx, tx, repository.riverInserter, expected, terminal); recovered || err != nil {
			changed = recovered
			return err
		}
		// Decide from the locked row, since the ACK can race candidate discovery.
		const acknowledged = `kind='provider_release_lookup' AND provider_explicit_refresh
			AND input_snapshot->>'catalog_match_refresh' IS NOT NULL
			AND provider_result_kind='response' AND provider_result_epoch=provider_execution_epoch`
		operation := new(Operation)
		err := tx.NewRaw(operationWriteModelReturningSQL(`UPDATE operation
			SET state=CASE WHEN `+acknowledged+` THEN 'succeeded' ELSE 'failed' END,
			    stage=CASE WHEN `+acknowledged+` THEN 'provider_response_saved' ELSE 'provider_fetch_failed' END,
			    safe_error=CASE WHEN `+acknowledged+` THEN NULL ELSE ? END, finished_at=now(), updated_at=now()
			WHERE id=? AND kind=? AND attempt=? AND provider_execution_epoch=?
			  AND river_job_id IS NOT DISTINCT FROM ?
			  AND state IN ('queued','running') AND state=? AND stage=?
			  AND provider_source_id=? AND provider_configuration_identity=? AND provider_cache_key=?
			  AND input_snapshot=?::jsonb AND NOT mandatory_artist_search`),
			safe, expected.ID, expected.Kind, expected.Attempt, expected.ProviderExecutionEpoch,
			expected.RiverJobID, expected.State, expected.Stage,
			expected.ProviderSourceID, expected.ProviderConfigurationIdentity, expected.ProviderCacheKey,
			string(expected.InputSnapshot),
		).Scan(ctx, operation)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("recover provider operation: settle operation: %w", err)
		}
		if terminal != nil {
			if err := terminal.confirmRecovery(ctx, tx, operation); err != nil {
				return err
			}
		}
		if operation.State == "failed" {
			if err := recordMusicBrainzTTLFailure(ctx, tx, operation); err != nil {
				return err
			}
		}
		if err := settleMatchingProviderDependencies(ctx, tx, repository.riverInserter, operation); err != nil {
			return err
		}
		changed = true
		return nil
	})
	if errors.Is(err, errStaleTerminalProviderDelivery) {
		return false, nil
	}
	return changed && err == nil, err
}
