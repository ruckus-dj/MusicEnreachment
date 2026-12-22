package policy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

const TypedFallbackQueryPlanVersion = 2

// TypedFallbackQueryPlan is an immutable, finite sequence of typed provider
// searches. It is shared by planning and persistence so durable plans do not
// depend on the service package.
type TypedFallbackQueryPlan struct {
	SchemaVersion int                       `json:"schema_version"`
	Stages        []TypedFallbackQueryStage `json:"stages"`
}

type TypedFallbackQueryStage struct {
	Kind   string `json:"kind"`
	Query  string `json:"query"`
	Offset int    `json:"offset"`
	Limit  int    `json:"limit"`
}

// ProviderKindForFallbackStage maps a typed fallback stage to its provider
// operation kind and cache-key prefix. The bool is false for unknown stages.
func ProviderKindForFallbackStage(stageKind string) (providerKind, cachePrefix string, ok bool) {
	switch stageKind {
	case "release_id":
		return "provider_release_lookup", "release-lookup", true
	case "album", "artist_releases":
		return "provider_release_search", "release-search", true
	case "isrc", "track":
		return "provider_recording_search", "recording-search", true
	default:
		return "", "", false
	}
}

func editionIdentity(tagSets []map[string][]string) (string, []string) {
	var ids, albums []string
	for _, tags := range tagSets {
		mbids, _ := fallbackTagValues(tags, "RELEASEMBID", "MUSICBRAINZ_ALBUMID", "MUSICBRAINZ ALBUM ID",
			"MUSICBRAINZ_ALBUM_ID", "MUSICBRAINZ_RELEASEID", "MUSICBRAINZ RELEASE ID", "MUSICBRAINZ_RELEASE_ID",
			"MUSICBRAINZ_RELEASEMBID")
		ids = append(ids, mbids...)
		titles, _ := fallbackTagValues(tags, "ALBUM", "ALBUMTITLE", "ALBUM TITLE")
		albums = append(albums, titles...)
	}
	titles := boundedAlbumTitles(albums)
	if keys := recoveryTextValues(ids); len(keys) == 1 {
		if id, err := uuid.Parse(keys[0]); err == nil && id != uuid.Nil {
			return id.String(), titles
		}
	}
	return "", titles
}

// Require a release title but let the index rank matches using optional hints.
// Neither a wrong date nor an incomplete set of files can veto a candidate.
func editionQueries(titles []string, sets []map[string][]string) (string, string) {
	var artist string
	var dates, catalogs []string
	for i, tags := range sets {
		credits := recoveryTextValues(queryArtistValues(tags))
		if len(credits) != 1 || i != 0 && !strings.EqualFold(credits[0], artist) {
			artist = ""
		} else if i == 0 {
			artist = credits[0]
		}
		d, c := ReleaseRankHints(tags)
		dates, catalogs = append(dates, d...), append(catalogs, c...)
	}
	terms := append(titles, recoveryAlbumVariants(titles)...)
	query := fallbackFieldQuery("release", boundedAlbumTitles(terms))
	var hints []string
	if len(sets) > 1 {
		hints = append(hints, fmt.Sprintf("tracksmedium:%d^2", len(sets)))
	}
	if values := recoveryTextValues(catalogs); len(values) == 1 {
		hints = append(hints, fallbackFieldQuery("catno", values)+"^4")
	}
	if values := recoveryTextValues(dates); len(values) == 1 && len(values[0]) >= 4 &&
		strings.Trim(values[0][:4], "0123456789") == "" {
		hints = append(hints, "date:"+values[0][:4]+"*")
	}
	var byArtist string
	if artist != "" {
		credit := fallbackFieldQuery("artistname", []string{artist})
		artistHints := []string{query + "^4"}
		var words []string
		for _, title := range titles {
			words = append(words, strings.Fields(fallbackCanonicalText(title))...)
		}
		if words = fallbackUnique(words); len(words) != 0 {
			artistHints = append(artistHints, fallbackFieldQuery("release", words)+"^2")
		}
		artistHints = append(artistHints, hints...)
		byArtist = boostedEditionQuery(credit, artistHints)
		if byArtist == credit {
			// A verbose per-word clause must not displace a complete phrase.
			byArtist = boostedEditionQuery(credit, append([]string{query + "^4"}, hints...))
		}
		hints = append(hints, credit+"^4")
	}
	return boostedEditionQuery(query, hints), byArtist
}

func boostedEditionQuery(query string, hints []string) string {
	if len(hints) == 0 {
		return query
	}
	boosted := "+(" + query + ") (" + strings.Join(hints, " OR ") + ")"
	if len(boosted) > 2048 {
		return query
	}
	return boosted
}

// PlanFallbackQueries is the common edition-first plan. The bool selects
// artist acquisition only for groups lacking both release ID and album.
func PlanFallbackQueries(tagSets []map[string][]string) (TypedFallbackQueryPlan, bool) {
	id, titles := editionIdentity(tagSets)
	plan := TypedFallbackQueryPlan{SchemaVersion: TypedFallbackQueryPlanVersion, Stages: make([]TypedFallbackQueryStage, 0, 5)}
	if id == "" && len(titles) == 0 && len(artistQueryTerms(tagSets)) != 0 {
		return plan, true
	}
	add := func(kind, query string) {
		plan.Stages = append(plan.Stages, TypedFallbackQueryStage{Kind: kind, Query: query, Limit: 10})
	}
	if id != "" {
		add("release_id", id)
	}
	var byArtist string
	if len(titles) != 0 {
		album, artist := editionQueries(titles, tagSets)
		byArtist = artist
		add("album", album)
	}
	if search := PlanISRCRecovery(tagSets, nil).RecordingSearch; search != nil {
		add("isrc", recordingEditionQuery(search.Query))
	}
	var tracks []string
	specificity := make(map[string]int)
	for _, tags := range tagSets {
		names, _ := fallbackTagValues(tags, "TITLE", "TRACKTITLE", "TRACK TITLE")
		names = recoveryTextValues(names)
		if len(names) == 0 {
			continue
		}
		track := fallbackFieldQuery("recording", names)
		artists, _ := fallbackTagValues(tags, "ARTIST")
		if credits := recoveryTextValues(artists); len(credits) != 0 {
			track = "(" + track + " AND " + fallbackFieldQuery("artistname", credits) + ")"
		} else if len(titles) > 0 {
			track = "(" + track + " AND " + fallbackFieldQuery("release", titles) + ")"
		}
		if len(track) <= 600 {
			tracks = append(tracks, track)
			specificity[track] = utf8.RuneCountInString(names[0])
		}
	}
	if len(tracks) > 0 {
		// Prefer longer titles over generic short names, independently of
		// the input order, script byte width, and artist credit length.
		sort.Slice(tracks, func(i, j int) bool {
			a, b := tracks[i], tracks[j]
			if specificity[a] != specificity[b] {
				return specificity[a] > specificity[b]
			}
			return a < b
		})
		tracks = fallbackUnique(tracks)
		add("track", recordingEditionQuery(strings.Join(tracks[:min(len(tracks), 3)], " OR ")))
	}
	if byArtist != "" && len(byArtist) <= 2048 {
		add("artist_releases", byArtist)
	}
	return plan, false
}

// Standalone recordings have no edition to match. Do not spend one of the
// ten hits on them or treat a missing release list as a valid empty response.
func recordingEditionQuery(query string) string {
	return "(" + query + ") AND reid:*"
}

func fallbackTagValues(tags map[string][]string, aliases ...string) ([]string, bool) {
	lookup := make(map[string]struct{}, len(aliases))
	for _, alias := range aliases {
		lookup[strings.ToUpper(strings.TrimSpace(alias))] = struct{}{}
	}
	keys := make([]string, 0, len(tags))
	for key := range tags {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	values := make([]string, 0)
	present := false
	for _, key := range keys {
		if _, ok := lookup[strings.ToUpper(strings.TrimSpace(key))]; !ok {
			continue
		}
		present = true
		values = append(values, tags[key]...)
	}
	return values, present
}

func fallbackFieldQuery(field string, values []string) string {
	terms := make([]string, 0, len(values))
	for _, value := range values {
		if fallbackHasText(value) {
			terms = append(terms, field+":\""+fallbackEscapePhrase(value)+"\"")
		}
	}
	if len(terms) == 1 {
		return terms[0]
	}
	return "(" + strings.Join(terms, " OR ") + ")"
}

func fallbackUnique(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	return result
}

func fallbackCanonicalText(value string) string {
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

func fallbackHasText(value string) bool {
	for _, character := range value {
		if !unicode.IsSpace(character) && (character < 0x1c || character > 0x1f) {
			return true
		}
	}
	return false
}

func fallbackEscapePhrase(value string) string {
	var escaped strings.Builder
	for _, character := range value {
		if strings.ContainsRune(`+-&|!(){}[]^"~*?:\\/`, character) {
			escaped.WriteByte('\\')
		}
		escaped.WriteRune(character)
	}
	return escaped.String()
}

// CanonicalFallbackQueryPlan validates the bounded stage vocabulary and returns
// canonical JSON suitable for a durable semantic receipt.
func CanonicalFallbackQueryPlan(raw json.RawMessage) (json.RawMessage, error) {
	var plan TypedFallbackQueryPlan
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&plan); err != nil {
		return nil, fmt.Errorf("decode fallback query plan: %w", err)
	}
	ordering := map[string]int{"release_id": 0, "album": 1, "isrc": 2, "track": 3, "artist_releases": 4}
	if plan.SchemaVersion != TypedFallbackQueryPlanVersion || len(plan.Stages) > len(ordering) {
		return nil, fmt.Errorf("fallback query plan version or stage count is invalid")
	}
	previous := -1
	for _, stage := range plan.Stages {
		order, ok := ordering[stage.Kind]
		if stage.Kind == "release_id" {
			id, err := uuid.Parse(stage.Query)
			if err != nil || id == uuid.Nil || id.String() != stage.Query {
				return nil, fmt.Errorf("invalid release identity")
			}
		}
		if !ok || order <= previous ||
			strings.TrimSpace(stage.Query) == "" || stage.Offset != 0 || stage.Limit != 10 {
			return nil, fmt.Errorf("fallback query plan stage is invalid")
		}
		previous = order
	}
	encoded, err := json.Marshal(plan)
	if err != nil {
		return nil, err
	}
	return encoded, nil
}
