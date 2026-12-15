package policy

import (
	"strings"

	"github.com/anyascii/go"
)

// PlanArtistQuery uses the effective source values in member order. An
// explicitly present album artist takes precedence even when it is empty.
func PlanArtistQuery(tagSets []map[string][]string) string {
	terms := make([]string, 0)
	for _, tags := range tagSets {
		for _, value := range queryArtistValues(tags) {
			if !fallbackHasText(value) {
				continue
			}
			terms = append(terms, value, fallbackCanonicalText(value), fallbackCanonicalText(anyascii.Transliterate(value)))
		}
	}
	terms = fallbackUnique(terms)
	if len(terms) == 0 {
		return ""
	}
	for i, term := range terms {
		terms[i] = `artist:"` + fallbackEscapePhrase(term) + `"`
	}
	if len(terms) == 1 {
		return terms[0]
	}
	return "(" + strings.Join(terms, " OR ") + ")"
}

func queryArtistValues(tags map[string][]string) []string {
	values, present := fallbackTagValues(tags, "ALBUMARTIST", "ALBUM ARTIST", "ALBUM_ARTIST")
	if !present {
		values, _ = fallbackTagValues(tags, "ARTIST")
	}
	return values
}
