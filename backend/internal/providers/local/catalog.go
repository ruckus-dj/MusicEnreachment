package local

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

type SelectionRepository interface {
	ReadMatchingLocalSelection(context.Context, func([]catalogdb.MatchingLocalSelectionHeader) ([]uuid.UUID, error)) (catalogdb.MatchingLocalSelection, error)
}

type Candidates = domain.CatalogCandidates[catalogdb.MatchingRelease, domain.LocalSelectionEvidence]

type Catalog[Member any] struct {
	Repository SelectionRepository
	// Rank must use only frozen member and header evidence inside the snapshot.
	Rank func([]Member, []catalogdb.MatchingLocalSelectionHeader) ([]string, error)
}

// Candidates always reads the authoritative Local snapshot. There is no
// external cache to bypass or refresh in any mode.
func (catalog Catalog[Member]) Candidates(ctx context.Context, members []Member, mode domain.CatalogMode) (Candidates, error) {
	switch mode {
	case domain.Default, domain.ForceRefresh, domain.CacheOnly:
	default:
		return Candidates{}, fmt.Errorf("unknown catalog mode %d", mode)
	}
	if catalog.Repository == nil || catalog.Rank == nil {
		return Candidates{}, errors.New("local matching selection is unavailable")
	}
	var result Candidates
	selection, err := catalog.Repository.ReadMatchingLocalSelection(ctx, func(headers []catalogdb.MatchingLocalSelectionHeader) ([]uuid.UUID, error) {
		ranked, err := catalog.Rank(members, headers)
		if err != nil {
			return nil, err
		}
		releaseByKey := make(map[string]uuid.UUID, len(headers))
		for _, header := range headers {
			releaseByKey[header.ProviderKey] = header.ReleaseID
		}
		ids := make([]uuid.UUID, 0, len(ranked))
		for _, key := range ranked {
			id := releaseByKey[key]
			if id == uuid.Nil {
				return nil, fmt.Errorf("shortlisted Local edition %q has no provider identity", key)
			}
			ids = append(ids, id)
		}
		result.Shortlist = ranked
		result.Evidence.ReleaseIDs = ids
		return ids, nil
	})
	if err != nil {
		return Candidates{}, err
	}
	result.Releases = selection.Layouts.Releases
	result.Evidence.HeaderDigest = selection.HeaderDigest
	result.Evidence.LayoutDigest = selection.Layouts.Digest
	return result, nil
}
