package service

import "github.com/ruckus/MusicEnreachment/backend/internal/catalog"

type MatchingLocalCatalogSnapshotService struct {
	provider catalog.CatalogProvider
}

func NewMatchingLocalCatalogSnapshotService(provider catalog.CatalogProvider) *MatchingLocalCatalogSnapshotService {
	return &MatchingLocalCatalogSnapshotService{provider: provider}
}
