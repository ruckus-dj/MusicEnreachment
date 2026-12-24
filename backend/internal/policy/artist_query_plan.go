package policy

import (
	"github.com/anyascii/go"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching/textnorm"
)

// PlanArtistQuery only starts discography acquisition when there is no
// edition identity or title to search for.
func PlanArtistQuery(tagSets []map[string][]string) string {
	if id, titles := editionIdentity(tagSets); id != "" || len(titles) != 0 {
		return ""
	}
	terms := artistQueryTerms(tagSets)
	if len(terms) == 0 {
		return ""
	}
	return fallbackFieldQuery("artist", terms)
}

func artistQueryTerms(tagSets []map[string][]string) []string {
	terms := make([]string, 0)
	for _, tags := range tagSets {
		for _, value := range queryArtistValues(tags) {
			if !textnorm.HasNonWhitespaceRune(value) {
				continue
			}
			terms = append(terms, value, textnorm.CanonicalText(value), textnorm.CanonicalText(anyascii.Transliterate(value)))
		}
	}
	return textnorm.StableUniqueValues(terms)
}

func queryArtistValues(tags map[string][]string) []string {
	values, present := fallbackTagValues(tags, "ALBUMARTIST", "ALBUM ARTIST", "ALBUM_ARTIST")
	if !present {
		values, _ = fallbackTagValues(tags, "ARTIST")
	}
	return values
}
