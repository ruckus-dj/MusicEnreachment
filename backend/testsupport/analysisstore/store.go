package analysisstore

import (
	"context"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/uptrace/bun"
)

// SourceAnalysisStartStore combines the repositories needed to start analysis.
type SourceAnalysisStartStore struct {
	*persistence.SourceInventoryRepository
	*persistence.SetupManagerRepository
}

func NewSourceAnalysisStartStore(database *bun.DB) *SourceAnalysisStartStore {
	return &SourceAnalysisStartStore{
		SourceInventoryRepository: persistence.NewSourceInventoryRepository(database),
		SetupManagerRepository:    persistence.NewSetupManagerRepository(database),
	}
}

func (store *SourceAnalysisStartStore) GetInstallation(ctx context.Context, id uuid.UUID) (*persistence.ToolInstallation, error) {
	return store.SetupManagerRepository.GetInstallation(ctx, id)
}
