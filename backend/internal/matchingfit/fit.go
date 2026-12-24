// Package matchingfit contains the shared, side-effect-free artist-fit policy
// used by both acquisition and its persistence admission boundary.
package matchingfit

import (
	"math/big"
	"slices"
	"sort"
	"strings"

	"github.com/anyascii/go"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching/textnorm"
)

// Fit averages one full-value comparison per captured member. Missing artist
// fields are excluded; aliases and fallback behavior match saved-tag matching.
func Fit(captures []map[string][]string, artist string) (float64, bool, error) {
	if strings.TrimSpace(artist) == "" {
		return 0, false, nil
	}
	total := new(big.Rat)
	count := 0
	for _, tags := range captures {
		values := make([]string, 0)
		keys := make([]string, 0, len(tags))
		for key := range tags {
			keys = append(keys, key)
		}
		// Map order cannot influence a comparison's joined value.
		sort.Strings(keys)
		for _, key := range keys {
			canonical := strings.ToUpper(strings.TrimSpace(key))
			if canonical == "ALBUMARTIST" || canonical == "ALBUM ARTIST" || canonical == "ALBUM_ARTIST" {
				values = append(values, tags[key]...)
			}
		}
		if !slices.ContainsFunc(values, textnorm.HasNonWhitespaceRune) {
			for _, key := range keys {
				if strings.EqualFold(strings.TrimSpace(key), "ARTIST") {
					values = append(values, tags[key]...)
				}
			}
		}
		value, available, err := similarity(values, []string{artist})
		if err != nil {
			return 0, false, err
		}
		if available {
			total.Add(total, new(big.Rat).SetFloat64(value))
			count++
		}
	}
	if count == 0 {
		return 0, false, nil
	}
	average, _ := new(big.Rat).Quo(total, big.NewRat(int64(count), 1)).Float64()
	return average, true, nil
}

func similarity(left, right []string) (float64, bool, error) {
	left, err := matching.ComparisonValues(left)
	if err != nil {
		return 0, false, err
	}
	right, err = matching.ComparisonValues(right)
	if err != nil {
		return 0, false, err
	}
	if len(left) == 0 || len(right) == 0 {
		return 0, false, nil
	}
	a, b := strings.Join(left, "; "), strings.Join(right, "; ")
	value, err := matching.TextSimilarityProcessed(
		textnorm.CanonicalText(a), textnorm.CanonicalText(b),
		textnorm.CanonicalText(anyascii.Transliterate(a)), textnorm.CanonicalText(anyascii.Transliterate(b)),
	)
	return value, true, err
}
