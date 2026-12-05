package persistence

import (
	"context"
	"database/sql"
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
		if operation.MusicBrainzReleaseBinding != nil {
			if err := repository.ValidateMusicBrainzReleaseBindingTx(ctx, tx, *operation.MusicBrainzReleaseBinding); err != nil {
				return fmt.Errorf("validate MusicBrainz release binding: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext(?), hashtext(?))`, "active-provider-operation", key); err != nil {
			return fmt.Errorf("lock active provider operation key: %w", err)
		}
		existing := new(Operation)
		err := tx.NewSelect().Model(existing).
			Where("kind = ?", operation.Kind).
			Where("provider_source_id = ?", *operation.ProviderSourceID).
			Where("provider_configuration_identity = ?", *operation.ProviderConfigurationIdentity).
			Where("provider_cache_key = ?", *operation.ProviderCacheKey).
			Where("state IN ('queued', 'running')").
			Order("created_at DESC").
			Limit(1).
			Scan(ctx)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return repository.createOperationAndEnqueueTx(ctx, tx, operation, client, args, nil)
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
