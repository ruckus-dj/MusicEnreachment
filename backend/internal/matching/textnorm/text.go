// Package textnorm shares Unicode normalization and stable deduplication
// between query planning and scoring without loading RapidFuzz.
package textnorm

import (
	"strings"
	"unicode"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// StableUniqueValues removes exact duplicate values while retaining
// source order. It does not normalize or rewrite the caller's observed values.
func StableUniqueValues(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	unique := make([]string, 0, len(values))
	for _, value := range values {
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		unique = append(unique, value)
	}
	return unique
}

func CanonicalText(value string) string {
	value = norm.NFC.String(cases.Fold().String(norm.NFC.String(value)))
	var canonical strings.Builder
	canonical.Grow(len(value))
	for _, character := range value {
		if unicode.IsLetter(character) || unicode.IsNumber(character) {
			canonical.WriteRune(character)
		} else {
			canonical.WriteByte(' ')
		}
	}
	return strings.Join(strings.Fields(canonical.String()), " ")
}

func HasNonWhitespaceRune(value string) bool {
	for _, character := range value {
		if !unicode.IsSpace(character) && (character < 0x1c || character > 0x1f) {
			return true
		}
	}
	return false
}
