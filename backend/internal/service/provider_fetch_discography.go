package service

import (
	"fmt"
	"strings"

	"github.com/google/uuid"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
)

// Only drift against a resumed checkpoint permits a restart.
func validateDiscographyPage(result musicbrainz.SearchResult, offset, total int, seen map[string]struct{}, resumed bool) (restart bool, err error) {
	if result.Offset != offset {
		return false, fmt.Errorf("%w: provider returned offset %d, want %d", ErrInvalidArtistDiscographyEvidence, result.Offset, offset)
	}
	if total < 0 {
		total = result.Count
	} else if result.Count != total {
		if resumed {
			return true, nil
		}
		return false, fmt.Errorf("%w: provider total changed from %d to %d", ErrInvalidArtistDiscographyEvidence, total, result.Count)
	}
	if len(result.Items) > mbcatalog.ArtistDiscographyPageSize || total < offset+len(result.Items) {
		return false, fmt.Errorf("%w: accepted page exceeds the provider total", ErrInvalidArtistDiscographyEvidence)
	}
	if len(result.Items) == 0 && offset < total {
		return false, fmt.Errorf("%w: accepted page is empty before the provider total", ErrInvalidArtistDiscographyEvidence)
	}
	if offset+len(result.Items) < total && len(result.Items) != mbcatalog.ArtistDiscographyPageSize {
		return false, fmt.Errorf("%w: accepted page is short before the provider total", ErrInvalidArtistDiscographyEvidence)
	}
	pageSeen := make(map[string]struct{}, len(result.Items))
	for _, entity := range result.Items {
		parsed, err := uuid.Parse(entity.ID)
		if err != nil || parsed == uuid.Nil || !strings.EqualFold(entity.ID, parsed.String()) {
			return false, fmt.Errorf("%w: accepted release id is invalid", ErrInvalidArtistDiscographyEvidence)
		}
		key := parsed.String()
		if _, duplicate := pageSeen[key]; duplicate {
			return false, fmt.Errorf("%w: accepted releases contain a duplicate", ErrInvalidArtistDiscographyEvidence)
		}
		if _, duplicate := seen[key]; duplicate {
			if resumed {
				return true, nil
			}
			return false, fmt.Errorf("%w: accepted releases contain a duplicate", ErrInvalidArtistDiscographyEvidence)
		}
		pageSeen[key] = struct{}{}
	}
	return false, nil
}
