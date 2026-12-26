package catalog

import (
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
)

const ReleaseURLPrefix = musicbrainz.OfficialWebsite + "/release/"

const artistURLPrefix = musicbrainz.OfficialWebsite + "/artist/"

var errInvalidManualQuery = errors.New("invalid MusicBrainz manual query")

func ParseSelectedRelease(value string) (uuid.UUID, error) {
	return parseSelectedID(value, ReleaseURLPrefix)
}

func parseSelectedArtist(value string) (uuid.UUID, error) {
	return parseSelectedID(value, artistURLPrefix)
}

func parseSelectedID(value, prefix string) (uuid.UUID, error) {
	// Only the scheme and the MBID are case-insensitive.
	if scheme, rest, ok := strings.Cut(value, ":"); ok {
		if len(scheme) != len("https") || !strings.EqualFold(scheme, "https") {
			return uuid.Nil, errInvalidManualQuery
		}
		value, ok = strings.CutPrefix("https:"+rest, prefix)
		if !ok {
			return uuid.Nil, errInvalidManualQuery
		}
	}
	id, err := uuid.Parse(value)
	if err != nil || id == uuid.Nil || !strings.EqualFold(value, id.String()) {
		return uuid.Nil, errInvalidManualQuery
	}
	return id, nil
}

type ManualQuery struct {
	AdmissionQuery string
	ProviderKind   string
	ProviderQuery  string
}

func ParseManualQuery(kind, value string) (ManualQuery, error) {
	if kind == "artist_release_browse" {
		id, err := parseSelectedArtist(value)
		if err != nil {
			return ManualQuery{}, err
		}
		value = id.String()
	} else {
		value = strings.TrimSpace(value)
	}
	// Keep the request digest independent of provider query expansion.
	query := ManualQuery{AdmissionQuery: value, ProviderKind: kind, ProviderQuery: value}
	if kind == "release_search" {
		if id, err := ParseSelectedRelease(value); err == nil {
			query.ProviderKind, query.ProviderQuery = "release_summary", id.String()
			return query, nil
		}
	}
	// An invalid link must never fall back to a text search.
	scheme, _, hasScheme := strings.Cut(value, ":")
	if value == "" || value == uuid.Nil.String() || strings.Contains(value, "://") || strings.HasPrefix(value, "//") ||
		(hasScheme && (strings.EqualFold(scheme, "http") || strings.EqualFold(scheme, "https"))) {
		return ManualQuery{}, errInvalidManualQuery
	}
	if kind == "release_search" {
		query.ProviderQuery = compileReleaseSearchQuery(value)
	}
	return query, nil
}

// compileReleaseSearchQuery expands freeform manual release text into an
// explicit MusicBrainz release query. An unfielded release search matches the
// release title only, so an entered "artist title" pair silently loses the
// artist and misses releases whose titles differ. Every distinct
// whitespace-separated term is matched as a literal phrase against the release
// title and both artist fields, and the terms are AND-ed so all of them still
// have to occur. Expansion is bounded by the count of distinct terms: terms are
// never truncated, however long the entered title is.
func compileReleaseSearchQuery(freeform string) string {
	seen := make(map[string]struct{})
	clauses := make([]string, 0)
	for _, term := range strings.Fields(freeform) {
		if _, duplicate := seen[term]; duplicate {
			continue
		}
		seen[term] = struct{}{}
		phrase := `"` + escapeLucenePhrase(term) + `"`
		clauses = append(clauses, "(artist:"+phrase+" OR artistname:"+phrase+" OR release:"+phrase+")")
	}
	return strings.Join(clauses, " AND ")
}

func escapeLucenePhrase(value string) string {
	var escaped strings.Builder
	for _, character := range value {
		if strings.ContainsRune(`+-&|!(){}[]^"~*?:\\/`, character) {
			escaped.WriteByte('\\')
		}
		escaped.WriteRune(character)
	}
	return escaped.String()
}
