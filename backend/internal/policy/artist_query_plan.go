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
		for _, value := range ReleaseArtistValues(tags) {
			terms = append(terms, value, textnorm.CanonicalText(value), textnorm.CanonicalText(anyascii.Transliterate(value)))
		}
	}
	return textnorm.StableUniqueValues(terms)
}

// ReleaseArtistValues resolves tag aliases for both query planning and artist fit.
func ReleaseArtistValues(tags map[string][]string) []string {
	album, track := artistTags(tags)
	return textnorm.ArtistValues(album, track)
}

func artistTags(tags map[string][]string) (album, track []string) {
	album, _ = fallbackTagValues(tags, "ALBUMARTIST", "ALBUM ARTIST", "ALBUM_ARTIST")
	track, _ = fallbackTagValues(tags, "ARTIST")
	return album, track
}
