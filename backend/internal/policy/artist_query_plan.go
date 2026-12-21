package policy

import (
	"slices"
	"strings"

	"github.com/anyascii/go"
	"github.com/ruckus/MusicEnreachment/backend/internal/compilation"
)

// PlanArtistQuery uses the effective source values in member order. An
// explicitly present album artist takes precedence even when it is empty.
// Compilations without a shared search credit are left to album fallback.
func PlanArtistQuery(tagSets []map[string][]string) string {
	if compilationSearchAlbum(tagSets) != "" {
		return ""
	}
	terms := artistQueryTerms(tagSets)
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

func artistQueryTerms(tagSets []map[string][]string) []string {
	terms := make([]string, 0)
	for _, tags := range tagSets {
		for _, value := range queryArtistValues(tags) {
			if !fallbackHasText(value) {
				continue
			}
			terms = append(terms, value, fallbackCanonicalText(value), fallbackCanonicalText(anyascii.Transliterate(value)))
		}
	}
	return fallbackUnique(terms)
}

func queryArtistValues(tags map[string][]string) []string {
	values, present := fallbackTagValues(tags, "ALBUMARTIST", "ALBUM ARTIST", "ALBUM_ARTIST")
	if !present {
		values, _ = fallbackTagValues(tags, "ARTIST")
	}
	return values
}

// compilationSearchAlbum applies only to a group that has already been
// assembled. Track performers are not a release credit for this search.
func compilationSearchAlbum(tagSets []map[string][]string) string {
	if len(tagSets) < 2 {
		return ""
	}
	var album, albumKey string
	var firstArtist, sharedAlbumArtists []string
	var sharedPerformers compilation.PerformerSet
	var flags compilation.Flags
	var hasAlbumArtist, differentArtists bool
	allAlbumArtistsRepeatTrackArtist := true
	continuous := true
	positions := make([]bool, len(tagSets))
	for i, tags := range tagSets {
		albums, _ := fallbackTagValues(tags, "ALBUM", "ALBUMTITLE", "ALBUM TITLE")
		hasAlbum := false
		for _, value := range albums {
			if !fallbackHasText(value) {
				continue
			}
			hasAlbum = true
			key := compilation.Normalize(value)
			if i == 0 && album == "" {
				album, albumKey = value, key
			}
			if key != albumKey {
				return ""
			}
		}
		if !hasAlbum {
			return ""
		}

		artists, _ := fallbackTagValues(tags, "ARTIST")
		trackCredits := compilation.Credits(artists)
		if len(trackCredits) == 0 {
			return ""
		}
		albumArtists, _ := fallbackTagValues(tags, "ALBUMARTIST", "ALBUM ARTIST", "ALBUM_ARTIST")
		albumCredits := compilation.Credits(albumArtists)
		hasAlbumArtist = hasAlbumArtist || len(albumCredits) > 0
		allAlbumArtistsRepeatTrackArtist = allAlbumArtistsRepeatTrackArtist && slices.Equal(albumCredits, trackCredits)
		if i == 0 {
			firstArtist = trackCredits
			sharedPerformers, sharedAlbumArtists = compilation.Performers(trackCredits), albumCredits
		} else {
			differentArtists = differentArtists || !slices.Equal(firstArtist, trackCredits)
			if len(sharedPerformers) > 0 {
				sharedPerformers.KeepShared(compilation.Performers(trackCredits))
			}
			sharedAlbumArtists = slices.DeleteFunc(sharedAlbumArtists, func(name string) bool {
				return !slices.Contains(albumCredits, name)
			})
		}

		values, _ := fallbackTagValues(tags, "COMPILATION", "TCMP")
		flags.Add(values)
		if flags.Unmarked || flags.Invalid {
			return ""
		}
		if continuous && !flags.Marked {
			numbers, _ := fallbackTagValues(tags, "TRACK", "TRACKNUMBER", "TRACK NUMBER", "TRACK_NUMBER")
			position, invalid, conflicting := compilation.Position(numbers)
			valid := !invalid && !conflicting && position > 0 && position <= len(positions)
			continuous = valid && !positions[position-1]
			if continuous {
				positions[position-1] = true
			}
		}
	}
	if !differentArtists || len(sharedAlbumArtists) > 0 {
		return ""
	}
	inferred := continuous && (!hasAlbumArtist || allAlbumArtistsRepeatTrackArtist) && len(sharedPerformers) == 0
	if flags.Marked || inferred {
		return album
	}
	return ""
}
