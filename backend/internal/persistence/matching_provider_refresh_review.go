package persistence

import (
	"encoding/json"
	"fmt"
)

const matchingProviderRefreshReviewEvidence = "provider_refresh_review"

type matchingProviderRefreshReviewMarker struct {
	Version int `json:"version"`
}

// matchingProviderRefreshReviewOnly preserves the apply guard for persisted
// review-only evidence, including evidence written by older versions.
func matchingProviderRefreshReviewOnly(evidence json.RawMessage) (bool, error) {
	if len(evidence) == 0 || string(evidence) == "null" {
		return false, nil
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(evidence, &envelope); err != nil || envelope == nil {
		return false, fmt.Errorf("provider refresh review evidence is not a JSON object")
	}
	raw, exists := envelope[matchingProviderRefreshReviewEvidence]
	if !exists {
		return false, nil
	}
	var marker matchingProviderRefreshReviewMarker
	if err := json.Unmarshal(raw, &marker); err != nil || marker.Version != 1 {
		return false, fmt.Errorf("provider refresh review marker is invalid")
	}
	return true, nil
}
