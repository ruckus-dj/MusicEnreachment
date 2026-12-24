//go:build integration

package persistence

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

func (repository *ProviderCacheRepository) CreateProvider(ctx context.Context, provider *Provider) error {
	if provider.ID == uuid.Nil {
		provider.ID = uuid.New()
	}
	if strings.TrimSpace(provider.Code) == "" {
		return fmt.Errorf("create provider: code is required")
	}
	if _, err := repository.db.NewInsert().Model(provider).Exec(ctx); err != nil {
		return fmt.Errorf("create provider: %w", err)
	}
	return nil
}

func (repository *ProviderCacheRepository) CreateProviderSource(ctx context.Context, source *ProviderSource) error {
	if source.ID == uuid.Nil {
		source.ID = uuid.New()
	}
	if source.ProviderID == uuid.Nil || strings.TrimSpace(source.Namespace) == "" || source.Endpoint == "" || source.ConfigurationIdentity == "" {
		return fmt.Errorf("create provider source: provider, namespace, endpoint, and configuration identity are required")
	}
	if err := repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := lockProviderProjectionMembership(ctx, tx, source.ProviderID); err != nil {
			return err
		}
		_, err := tx.NewInsert().Model(source).Exec(ctx)
		return err
	}); err != nil {
		return fmt.Errorf("create provider source: %w", err)
	}
	return nil
}
