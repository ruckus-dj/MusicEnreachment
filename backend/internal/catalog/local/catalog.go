package local

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/catalog"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

type SelectionRepository interface {
	ReadMatchingLocalSelection(context.Context, func([]catalogdb.MatchingLocalSelectionHeader) ([]uuid.UUID, error)) (catalogdb.MatchingLocalSelection, error)
}

var _ catalog.CatalogProvider = Catalog{}

func (Catalog) Code() string { return "local" }
func (Catalog) Name() string { return "Local" }

type Catalog struct {
	CheckEnabled func(context.Context) error
	Repository   SelectionRepository
}

// Candidates uses the authoritative Local snapshot. Cache-only reads remain
// available when the catalog is disabled for new searches.
func (c Catalog) Candidates(ctx context.Context, members []domain.CatalogMember, mode domain.CatalogMode) (catalog.Candidates, error) {
	switch mode {
	case domain.Default, domain.ForceRefresh, domain.CacheOnly:
	default:
		return catalog.Candidates{}, fmt.Errorf("unknown catalog mode %d", mode)
	}
	if c.Repository == nil {
		return catalog.Candidates{}, errors.New("local matching selection is unavailable")
	}
	if mode != domain.CacheOnly && c.CheckEnabled != nil {
		if err := c.CheckEnabled(ctx); err != nil {
			return catalog.Candidates{}, err
		}
	}
	var result catalog.Candidates
	selection, err := c.Repository.ReadMatchingLocalSelection(ctx, func(headers []catalogdb.MatchingLocalSelectionHeader) ([]uuid.UUID, error) {
		ranked, err := rankLocalHeaders(members, headers)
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
		result.Local.ReleaseIDs = ids
		return ids, nil
	})
	if err != nil {
		return catalog.Candidates{}, err
	}
	result.Layouts = selection.Layouts.Releases
	result.Local.HeaderDigest = selection.HeaderDigest
	result.Local.LayoutDigest = selection.Layouts.Digest
	return result.Prepare(c, uuid.Nil)
}

// rankLocalHeaders adapts Local headers to the shared pure shortlist policy.
func rankLocalHeaders(members []domain.CatalogMember, headers []catalogdb.MatchingLocalSelectionHeader) ([]string, error) {
	rankHeaders := make([]domain.MatchingReleaseHeader, 0, len(headers))
	for _, header := range headers {
		rankHeaders = append(rankHeaders, localShortlistHeader(header))
	}
	return catalog.RankMatchingReleaseShortlist(members, rankHeaders)
}

func localShortlistHeader(header catalogdb.MatchingLocalSelectionHeader) domain.MatchingReleaseHeader {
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
	var alternative string
	if strings.TrimSpace(header.Disambiguation) != "" {
		alternative = header.Title + " " + header.Disambiguation
	}
	return domain.MatchingReleaseHeader{
		MatchingRetrievalCandidate: domain.MatchingRetrievalCandidate{
			ID:               header.ProviderKey,
			Title:            header.Title,
			LocalAlternative: alternative,
			Date:             header.ReleaseDate,
			ArtistCredit:     caption.String(),
			ArtistCredits:    credits,
			CatalogNumbers:   append([]string(nil), header.CatalogNumbers...),
		},
		PositionCount: &positionCount,
	}
}
