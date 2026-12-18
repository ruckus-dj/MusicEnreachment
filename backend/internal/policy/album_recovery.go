package policy

import (
	"strings"
	"unicode"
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
		return strings.ToLower(strings.Join(strings.Fields(title), " "))
	}

	seen := make(map[string]bool, len(inputs))
	for _, title := range inputs {
		seen[key(title)] = true
	}

	variants := make([]string, 0, recoverySearchLimit)
	add := func(title string) {
		k := key(title)
		// Don't search for a bare number (or punctuation) left by stripping a suffix.
		if !seen[k] && strings.ContainsFunc(k, unicode.IsLetter) {
			seen[k] = true
			variants = append(variants, title)
		}
	}

	for _, input := range inputs {
		title := strings.TrimSpace(input)
		for len(variants) < recoverySearchLimit {
			base, qualifier := splitRecoveryAlbumQualifier(title)
			switch key(qualifier) {
			case "deluxe edition", "expanded edition", "limited edition", "special edition",
				"collector's edition", "anniversary edition", "bonus track edition",
				"remaster", "remastered", "remastered edition":
				add(base)
				title = base
				continue
			case "remix":
				add(base + " (Remixes)")
			case "remixes":
				add(base + " (Remix)")
			case "the remixes":
				add(base + " (Remixes)")
			}
			break
		}
		if len(variants) == recoverySearchLimit {
			break
		}
	}
	return variants
}

// splitRecoveryAlbumQualifier recognizes only a final bracketed or dash-delimited
// qualifier. The caller must explicitly recognize its entire contents.
func splitRecoveryAlbumQualifier(title string) (base, qualifier string) {
	if strings.HasSuffix(title, ")") || strings.HasSuffix(title, "]") {
		end := len(title) - 1
		start := strings.LastIndexAny(title[:end], "()[]")
		if start <= 0 {
			return "", ""
		}
		parenthesized := title[start] == '(' && title[end] == ')'
		bracketed := title[start] == '[' && title[end] == ']'
		if !parenthesized && !bracketed {
			return "", ""
		}
		return strings.TrimSpace(title[:start]), title[start+1 : end]
	}

	var start, end int
	for _, separator := range []string{" - ", " – ", " — "} {
		if i := strings.LastIndex(title, separator); i > start {
			start, end = i, i+len(separator)
		}
	}
	if start > 0 {
		return strings.TrimSpace(title[:start]), title[end:]
	}
	return "", ""
}
