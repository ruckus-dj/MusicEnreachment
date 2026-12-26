// Package matchingfit contains the shared, side-effect-free artist-fit policy
// used by both acquisition and its persistence admission boundary.
package matchingfit

import (
	"math/big"

	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
	"github.com/ruckus/MusicEnreachment/backend/internal/policy"
)

// Fit averages one full-value comparison per captured member. Missing artist
// fields are excluded; aliases and fallback behavior match saved-tag matching.
func Fit(captures []map[string][]string, artist string) (float64, bool, error) {
	total := new(big.Rat)
	count := 0
	for _, tags := range captures {
		factor, err := matching.TextFactor(matching.MatchingReleaseArtist, matching.MatchingTextPair{
			Source: policy.ReleaseArtistValues(tags), Candidate: []string{artist},
		})
		if err != nil {
			return 0, false, err
		}
		if factor.State == matching.MatchingFactorAvailable {
			total.Add(total, new(big.Rat).SetFloat64(factor.Value))
			count++
		}
	}
	if count == 0 {
		return 0, false, nil
	}
	average, _ := new(big.Rat).Quo(total, big.NewRat(int64(count), 1)).Float64()
	return average, true, nil
}
