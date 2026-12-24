package persistence

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

// GetInstallation loads verified managed-tool metadata for the durable scan
// snapshot captured at start time.
func (repository *SourceInventoryRepository) GetInstallation(ctx context.Context, id uuid.UUID) (*ToolInstallation, error) {
	installation := new(ToolInstallation)
	if err := repository.db.NewSelect().Model(installation).Where("id = ?", id).Scan(ctx); err != nil {
		return nil, fmt.Errorf("get source scan tool installation: %w", err)
	}
	return installation, nil
}
