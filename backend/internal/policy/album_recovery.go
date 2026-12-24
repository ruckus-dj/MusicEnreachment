package policy

import (
	"strings"
	"unicode"

	"github.com/ruckus/MusicEnreachment/backend/internal/compilation"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching/textnorm"
)

// RecoveryAlbumQuery builds the exact release query before any album search
// (empty outcome), or a single query of new title variants after an empty result.
// Variants are for discovery only; the inputs remain unchanged for evaluation.
func RecoveryAlbumQuery(inputs []string, originalOutcome RecoveryOutcome) string {
	if originalOutcome != "" && originalOutcome != RecoveryEmpty {
		return ""
	}
	titles := boundedAlbumTitles(inputs)
	if originalOutcome == RecoveryEmpty {
		titles = boundedAlbumTitles(recoveryAlbumVariants(titles))
	}
	if len(titles) == 0 {
		return ""
	}
	return fallbackFieldQuery("release", titles)
}

// Bound escaped query bytes without truncating names or dropping an edition
// number from the end of a phrase. Only retry titles actually searched.
func boundedAlbumTitles(inputs []string) []string {
	remaining := 2048 - len("()")
	var titles []string
	for _, title := range recoveryTextValues(inputs) {
		size := len(`release:""`) + len(fallbackEscapePhrase(title))
		if len(titles) != 0 {
			size += len(" OR ")
		}
		if size > remaining {
			continue
		}
		remaining -= size
		titles = append(titles, title)
		if len(titles) == recoverySearchLimit {
			break
		}
	}
	return titles
}

func recoveryAlbumVariants(inputs []string) []string {
	key := func(title string) string {
		return compilation.Normalize(strings.Join(strings.Fields(title), " "))
	}

	seen := make(map[string]bool, len(inputs))
	for _, title := range inputs {
		seen[key(title)] = true
	}

	var variants []string
	for _, input := range inputs {
		// Separate text around punctuation without changing letters, marks,
		// numbers or symbols.
		spaced := strings.Map(func(r rune) rune {
			if unicode.IsPunct(r) {
				return ' '
			}
			return r
		}, input)
		title := strings.Join(strings.Fields(spaced), " ")
		k := key(title)
		if !textnorm.HasNonWhitespaceRune(title) || seen[k] {
			continue
		}
		seen[k] = true
		variants = append(variants, title)
		if len(variants) == recoverySearchLimit {
			break
		}
	}
	return variants
}
