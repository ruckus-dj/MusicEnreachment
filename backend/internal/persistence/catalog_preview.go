package persistence

import "github.com/google/uuid"

type CatalogPriorityPreview struct {
	Token  string                 `json:"token"`
	Albums []CatalogPriorityAlbum `json:"albums"`
}

type CatalogPriorityAlbum struct {
	ReleaseID       uuid.UUID                `json:"release_id"`
	Current         *BoundMetadataEdition    `json:"current,omitempty"`
	Proposed        *BoundMetadataEdition    `json:"proposed,omitempty"`
	PinnedPositions int                      `json:"pinned_positions"`
	Reason          string                   `json:"reason" enum:"fixed,review,unavailable,same,partial,change"`
	Coverage        *CatalogPriorityCoverage `json:"coverage,omitempty"`
}

type CatalogPriorityCoverage struct {
	Covered int `json:"covered"`
	Total   int `json:"total"`
}

type catalogPreviewRow struct {
	ReleaseID       uuid.UUID
	Epoch           uuid.UUID
	AcceptedTitle   string
	Disambiguation  string
	CurrentID       uuid.UUID
	CandidateID     uuid.UUID
	CurrentCode     string
	CurrentTitle    string
	CandidateCode   string
	CandidateTitle  string
	MapChanged      bool
	Manual          bool
	Fixed           bool
	Review          bool
	PinnedPositions int
	Covered         int
	Total           int
	Token           string
}

func (row catalogPreviewRow) album() CatalogPriorityAlbum {
	album := CatalogPriorityAlbum{
		ReleaseID:       row.ReleaseID,
		PinnedPositions: row.PinnedPositions,
	}
	if row.CurrentID != uuid.Nil {
		album.Current = &BoundMetadataEdition{
			Code:              row.CurrentCode,
			ProviderReleaseID: row.CurrentID,
			Title:             row.CurrentTitle,
		}
	}

	switch {
	case row.Review:
		album.Reason = "review"
	case row.Fixed:
		album.Reason = "fixed"
	case row.CandidateID == uuid.Nil || row.CurrentID == uuid.Nil || row.Total <= 0:
		album.Reason = "unavailable"
	case row.CandidateID == row.CurrentID && !row.MapChanged:
		album.Reason = "same"
	default:
		album.Reason = "change"
		if row.Covered != row.Total {
			album.Reason = "partial"
		}
		album.Proposed = &BoundMetadataEdition{
			Code:              row.CandidateCode,
			ProviderReleaseID: row.CandidateID,
			Title:             row.CandidateTitle,
		}
		album.Coverage = &CatalogPriorityCoverage{Covered: row.Covered, Total: row.Total}
	}
	return album
}
