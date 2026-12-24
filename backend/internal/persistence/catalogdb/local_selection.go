package catalogdb

import "github.com/google/uuid"

// MatchingLocalSelectionHeader is the cheap first-read shape of one Local
// release. It contains no recording hydration: PositionCount is the number of
// present release positions, not a tracklist.
type MatchingLocalSelectionHeader struct {
	ProviderID     uuid.UUID               `json:"provider_id"`
	ReleaseID      uuid.UUID               `json:"release_id"`
	ProviderKey    string                  `json:"provider_key"`
	Title          string                  `json:"title"`
	Credits        []MatchingReleaseCredit `json:"credits"`
	ReleaseDate    string                  `json:"release_date,omitempty"`
	Disambiguation string                  `json:"disambiguation,omitempty"`
	CatalogNumbers []string                `json:"catalog_numbers"`
	PositionCount  int                     `json:"position_count"`
}

// MatchingLocalSelectionCatalog is a consistent header-only read of the Local
// catalog. Digest covers the complete header evidence set for later apply
// validation.
type MatchingLocalSelectionCatalog struct {
	Headers []MatchingLocalSelectionHeader `json:"headers"`
	Digest  string                         `json:"digest"`
}

// MatchingLocalSelectionSnapshot is the normalized two-stage matching view of
// explicitly selected Local releases. Releases use zero-based medium/position
// ordinals, matching MatchingRelease.
type MatchingLocalSelectionSnapshot struct {
	Releases []MatchingRelease `json:"releases"`
	Digest   string            `json:"digest"`
}

// MatchingLocalSelection is the evidence from one catalog snapshot.
type MatchingLocalSelection struct {
	HeaderDigest string
	Layouts      MatchingLocalSelectionSnapshot
}
