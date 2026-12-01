package service

import (
	"context"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// MatchingLocalSelectionRepository reads headers and shortlisted release layouts
// in one read-only snapshot.
type MatchingLocalSelectionRepository interface {
	ReadMatchingLocalSelection(context.Context, func([]persistence.MatchingLocalSelectionHeader) ([]uuid.UUID, error)) (persistence.MatchingLocalSelection, error)
}

// MatchingLocalCatalogSnapshotService maps the read-only Local persistence
// adapter onto matching retrieval types. It never applies a layout or writes.
type MatchingLocalCatalogSnapshotService struct {
	repository MatchingLocalSelectionRepository
}

// NewMatchingLocalCatalogSnapshotService wires the read-only Local adapter.
func NewMatchingLocalCatalogSnapshotService(repository MatchingLocalSelectionRepository) *MatchingLocalCatalogSnapshotService {
	return &MatchingLocalCatalogSnapshotService{repository: repository}
}

func localShortlistHeader(header persistence.MatchingLocalSelectionHeader) MatchingReleaseHeader {
	credits := make([]string, 0, len(header.Credits))
	positionCount := header.PositionCount
	var caption strings.Builder
	for _, credit := range header.Credits {
		if credit.Name == "" {
			continue
		}
		credits = append(credits, credit.Name)
		caption.WriteString(credit.Name)
		caption.WriteString(credit.NameJoinPhrase)
	}
	return MatchingReleaseHeader{
		MatchingRetrievalCandidate: MatchingRetrievalCandidate{
			ID:             header.ProviderKey,
			Title:          header.Title,
			Disambiguation: header.Disambiguation,
			Date:           header.ReleaseDate,
			ArtistCredit:   caption.String(),
			ArtistCredits:  credits,
			CatalogNumbers: append([]string(nil), header.CatalogNumbers...),
		},
		PositionCount: &positionCount,
	}
}
