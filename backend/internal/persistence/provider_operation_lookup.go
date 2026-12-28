package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/uptrace/bun"
)

// StartOrReuseActiveProviderOperation serializes admission for one provider
// source, configuration and cache key. It never holds the lock during I/O to
// the provider, and other keys can be admitted independently.
func (repository *SetupManagerRepository) StartOrReuseActiveProviderOperation(
	ctx context.Context,
	operation *Operation,
	client RiverInserter,
	args river.JobArgs,
) (*Operation, error) {
	if operation == nil || client == nil || args == nil {
		return nil, errors.New("provider operation, River client and arguments are required")
	}
	if !strings.HasPrefix(operation.Kind, "provider_") || operation.State != "queued" ||
		operation.ProviderSourceID == nil || *operation.ProviderSourceID == uuid.Nil ||
		operation.ProviderConfigurationIdentity == nil || *operation.ProviderConfigurationIdentity == "" ||
		operation.ProviderCacheKey == nil || *operation.ProviderCacheKey == "" {
		return nil, errors.New("queued provider operation kind, source, configuration and cache key are required")
	}
	key := fmt.Sprintf(
		"%s:%s:%s:%s",
		operation.Kind,
		*operation.ProviderSourceID,
		*operation.ProviderConfigurationIdentity,
		*operation.ProviderCacheKey,
	)
	var intent struct {
		RematchCandidate bool                     `json:"rematch_candidate"`
		MBID             string                   `json:"mbid"`
		Identity         *RecordingIdentityIntent `json:"recording_identity"`
	}
	if len(strings.TrimSpace(string(operation.InputSnapshot))) != 0 {
		if err := json.Unmarshal(operation.InputSnapshot, &intent); err != nil {
			return nil, fmt.Errorf("decode provider operation intent: %w", err)
		}
	}
	if intent.RematchCandidate != (operation.RematchAdmission != nil || operation.EntityRematchAdmission != nil) ||
		(operation.RematchAdmission != nil && operation.EntityRematchAdmission != nil) {
		return nil, errors.New("rematch candidate admission authority is required")
	}
	if operation.RematchAdmission != nil && operation.Kind != "provider_release_lookup" {
		return nil, errors.New("invalid release rematch operation")
	}
	if i := intent.Identity; i != nil && (operation.Kind != "provider_recording_lookup" || intent.RematchCandidate ||
		operation.ProviderExplicitRefresh || *operation.ProviderCacheKey != i.lookupKey() || intent.MBID != i.TargetID.String()) {
		return nil, ErrRecordingIdentityInvalid
	}
	if scope := operation.EntityRematchAdmission; scope != nil {
		if scope.Kind != "artist" || operation.Kind != "provider_artist_lookup" ||
			scope.LocalID == uuid.Nil || scope.OldMBID == uuid.Nil {
			return nil, errors.New("invalid entity rematch operation")
		}
	}
	result := operation
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		// Match createOperationAndEnqueueTx and TTL admission: never take the
		// per-key lock before the global admission and configuration locks.
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("lock provider output admission gate: %w", err)
		}
		configLock := "musicbrainz-config"
		if operation.Kind == "provider_acoustid_lookup" {
			configLock = "acoustid-config"
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(?))`, configLock); err != nil {
			return fmt.Errorf("lock provider configuration: %w", err)
		}
		var rematch manualRematchProof
		if intent.RematchCandidate {
			var sourceID, providerID uuid.UUID
			err := tx.NewRaw(`SELECT s.id,s.provider_id FROM provider_source s JOIN provider p ON p.id=s.provider_id
				JOIN app_setting a ON a.setting_name='musicbrainz_config_identity' AND a.setting_value=s.configuration_identity
				WHERE s.id=? AND s.configuration_identity=? AND p.code='musicbrainz' FOR SHARE OF s`,
				*operation.ProviderSourceID, *operation.ProviderConfigurationIdentity).Scan(ctx, &sourceID, &providerID)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrLibraryReleaseNotFound
			}
			if err != nil {
				return fmt.Errorf("lock rematch provider source: %w", err)
			}
			rematch.graph.providerID, rematch.evidence.sourceID = providerID, sourceID
			observe := func(kind, key string) error {
				if err := rematch.graph.observe(ctx, tx, kind, key); err != nil {
					return err
				}
				return rematch.evidence.observe(ctx, tx, kind, key)
			}
			if scope := operation.RematchAdmission; scope != nil {
				if err := observe("release", scope.OldMBID.String()); err != nil {
					return err
				}
				if err := repository.ValidateMusicBrainzReleaseBindingTx(ctx, tx, MusicBrainzReleaseBinding{
					LocalReleaseID: scope.LocalReleaseID, MBID: scope.OldMBID.String(),
				}); err != nil {
					if errors.Is(err, ErrMusicBrainzReleaseBindingChanged) {
						return ErrLibraryReleaseNotFound
					}
					return err
				}
				if err := authorizeLibraryReleaseRematchTx(ctx, tx, scope.LocalReleaseID, scope.OldMBID, sourceID, *operation.ProviderConfigurationIdentity); err != nil {
					return err
				}
			} else {
				scope := operation.EntityRematchAdmission
				if err := observe(scope.Kind, scope.OldMBID.String()); err != nil {
					return err
				}
				if err := authorizeLibraryMusicBrainzRematchTx(ctx, tx, scope.Kind, scope.LocalID, scope.OldMBID, sourceID, *operation.ProviderConfigurationIdentity); err != nil {
					return err
				}
			}
		}
		if operation.MusicBrainzReleaseBinding != nil {
			if err := repository.ValidateMusicBrainzReleaseBindingTx(ctx, tx, *operation.MusicBrainzReleaseBinding); err != nil {
				return fmt.Errorf("validate MusicBrainz release binding: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext(?), hashtext(?))`, "active-provider-operation", key); err != nil {
			return fmt.Errorf("lock active provider operation key: %w", err)
		}
		if independentReleaseAcquisition(operation) {
			if err := guardStandardRefresh(ctx, tx, operation); err != nil {
				return err
			}
		}
		existing := new(Operation)
		query := tx.NewSelect().Model(existing).
			Where("input_snapshot->'catalog_match_refresh' IS NULL").
			Where("kind = ?", operation.Kind).
			Where("provider_source_id = ?", *operation.ProviderSourceID).
			Where("provider_configuration_identity = ?", *operation.ProviderConfigurationIdentity).
			Where("provider_cache_key = ?", *operation.ProviderCacheKey).
			Where("state IN ('queued', 'running')").
			Where(`EXISTS (SELECT 1 FROM river_job job WHERE job.id = operation.river_job_id
				AND job.kind IN ('provider_fetch_v1', ?)
				AND job.args->>'operation_id' = operation.id::text
				AND job.state IN ('available', 'pending', 'running', 'retryable', 'scheduled'))`, MusicBrainzTTLBackgroundJobKind)
		if i := intent.Identity; i != nil {
			if err := i.lookupDue(ctx, tx, *operation.ProviderSourceID, *operation.ProviderConfigurationIdentity); err != nil {
				return err
			}
			query = query.Where("input_snapshot=?::jsonb", string(operation.InputSnapshot))
		} else {
			query = query.Where("input_snapshot->'recording_identity' IS NULL")
		}
		if intent.RematchCandidate {
			// Ordinary lookups may reuse raw or stale cache and cannot satisfy
			// the stronger candidate acquisition contract.
			query = query.Where("input_snapshot @> ?::jsonb", `{"rematch_candidate":true}`)
		}
		err := query.
			Order("created_at DESC").
			Limit(1).
			Scan(ctx)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if err := repository.createOperationAndEnqueueTx(ctx, tx, operation, client, args, nil); err != nil {
				return err
			}
			if intent.RematchCandidate {
				return rematch.confirm(ctx, tx, nil)
			}
			return nil
		case err != nil:
			return fmt.Errorf("read active provider operation: %w", err)
		default:
			result = existing
			return nil
		}
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}
