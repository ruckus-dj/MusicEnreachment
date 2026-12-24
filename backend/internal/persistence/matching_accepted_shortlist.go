package persistence

import "github.com/ruckus/MusicEnreachment/backend/internal/domain"

const MatchingReleaseShortlistLimit = domain.MatchingReleaseShortlistLimit

// MatchingAcceptedShortlist separates every accepted search hit from the
// ranked subset authorized for layout hydration. Ranking order is not SQL
// child order; callers should sort a copy before registering lookup children.
type MatchingAcceptedShortlist struct {
	ReleaseIDs          []string `json:"release_ids"`
	RankedReleaseIDs    []string `json:"ranked_release_ids"`
	SearchReceiptDigest string   `json:"search_receipt_sha256"`
}
