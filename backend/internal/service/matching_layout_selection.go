package service

import "math/big"

// MatchingLayoutSelectionStatus describes the deterministic production result.
type MatchingLayoutSelectionStatus string

const (
	MatchingLayoutSelectionSelected      MatchingLayoutSelectionStatus = "selected"
	MatchingLayoutSelectionNone          MatchingLayoutSelectionStatus = "none"
	MatchingLayoutSelectionIndeterminate MatchingLayoutSelectionStatus = "indeterminate"
)

// MatchingLayoutSelection is one selected release layout, or a fail-closed
// status when no edition qualifies or the exact comparison is
// indeterminate. It contains no persistence DTOs and performs no work.
type MatchingLayoutSelection struct {
	Status    MatchingLayoutSelectionStatus `json:"status"`
	ReleaseID string                        `json:"release_id,omitempty"`
	Choices   map[string]string             `json:"choices,omitempty"`

	Score      float64 `json:"score"`
	Reason     string  `json:"reason,omitempty"`
	tied       bool
	exactScore *big.Rat
}
