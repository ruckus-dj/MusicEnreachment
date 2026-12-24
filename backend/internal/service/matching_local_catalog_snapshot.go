package service

import (
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

type localCatalogProvider = domain.CatalogProvider[persistence.MatchingAcquisitionCapturedMember, catalogdb.MatchingRelease, domain.LocalSelectionEvidence]

type MatchingLocalCatalogSnapshotService struct {
	provider localCatalogProvider
}

func NewMatchingLocalCatalogSnapshotService(provider localCatalogProvider) *MatchingLocalCatalogSnapshotService {
	return &MatchingLocalCatalogSnapshotService{provider: provider}
}

// RankLocalHeaders adapts Local headers to the shared pure shortlist policy.
func RankLocalHeaders(members []persistence.MatchingAcquisitionCapturedMember, headers []catalogdb.MatchingLocalSelectionHeader) ([]string, error) {
	rankHeaders := make([]MatchingReleaseHeader, 0, len(headers))
	for _, header := range headers {
		rankHeaders = append(rankHeaders, localShortlistHeader(header))
	}
	return RankMatchingReleaseShortlist(members, rankHeaders)
}

func localShortlistHeader(header catalogdb.MatchingLocalSelectionHeader) MatchingReleaseHeader {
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
