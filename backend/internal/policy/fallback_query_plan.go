package policy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching/textnorm"
)

const TypedFallbackQueryPlanVersion = 2

// ArtistCatalogStage is a composite discovery step on the MusicBrainz queue.
// It has no single provider request or shared response cache key.
const ArtistCatalogStage = "artist_catalog"

type ArtistCatalogEvidence struct {
	Key          string                                `json:"key"`
	Digest       string                                `json:"digest"`
	Reason       string                                `json:"reason,omitempty"`
	Dependencies *domain.MatchingCanonicalDependencies `json:"dependencies,omitempty"`
	Recovery     *RecoveryDiscovery                    `json:"recovery,omitempty"`
}

type RecoveryDiscovery struct {
	Version   int               `json:"version"`
	Receipts  []RecoveryReceipt `json:"receipts"`
	Shortlist []string          `json:"shortlist"`
	Truncated bool              `json:"truncated,omitempty"`
}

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
	case "recording_id", "isrc", "track":
		return "provider_recording_search", "recording-search", true
	default:
		return "", "", false
	}
}

// IsReleaseMBIDTag recognizes a trimmed, uppercase source tag name.
func IsReleaseMBIDTag(name string) bool {
	switch name {
	case "RELEASEMBID", "MUSICBRAINZ_ALBUMID", "MUSICBRAINZ ALBUM ID", "MUSICBRAINZ_ALBUM_ID",
		"MUSICBRAINZ_RELEASEID", "MUSICBRAINZ RELEASE ID", "MUSICBRAINZ_RELEASE_ID", "MUSICBRAINZ_RELEASEMBID":
		return true
	}
	return false
}

func parseSourceMBID(value string) (string, bool) {
	raw := strings.TrimSpace(value)
	id, err := uuid.Parse(raw)
	// Parse ignores both delimiters of the bracketed form.
	if err != nil || id == uuid.Nil || len(raw) == 38 && uuid.Validate(raw) != nil {
		return "", false
	}
	return id.String(), true
}

// SourceMBIDs counts distinct identities only after validation and normalization.
// Preserve rejected values in input order for source diagnostics.
func SourceMBIDs(values []string) (valid, invalid []string) {
	seenValid, seenInvalid := make(map[string]bool), make(map[string]bool)
	for _, value := range values {
		canonical, ok := parseSourceMBID(value)
		if !ok {
			if !seenInvalid[value] {
				invalid = append(invalid, value)
				seenInvalid[value] = true
			}
			continue
		}
		if !seenValid[canonical] {
			valid = append(valid, canonical)
			seenValid[canonical] = true
		}
	}
	sort.Strings(valid)
	return valid, invalid
}

func editionIdentity(tagSets []map[string][]string) (string, []string) {
	var ids, albums []string
	for _, tags := range tagSets {
		for name, values := range tags {
			if IsReleaseMBIDTag(strings.ToUpper(strings.TrimSpace(name))) {
				ids = append(ids, values...)
			}
		}
		titles, _ := fallbackTagValues(tags, "ALBUM", "ALBUMTITLE", "ALBUM TITLE")
		albums = append(albums, titles...)
	}
	titles := boundedAlbumTitles(albums)
	if valid, _ := SourceMBIDs(ids); len(valid) == 1 {
		return valid[0], titles
	}
	return "", titles
}

// Require a release title but let the index rank matches using optional hints.
// Neither a wrong date nor an incomplete set of files can veto a candidate.
func editionQueries(titles []string, sets []map[string][]string) (string, string) {
	var artist string
	var dates, catalogs []string
	for i, tags := range sets {
		credits := recoveryTextValues(ReleaseArtistValues(tags))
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
			words = append(words, strings.Fields(textnorm.CanonicalText(title))...)
		}
		if words = textnorm.StableUniqueValues(words); len(words) != 0 {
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
	return PlanIdentifiedQueries(tagSets, nil)
}

// PlanIdentifiedQueries extends the original text route with exact hints.
func PlanIdentifiedQueries(tagSets []map[string][]string, members []domain.CatalogMember) (TypedFallbackQueryPlan, bool) {
	id, titles := editionIdentity(tagSets)
	plan := TypedFallbackQueryPlan{SchemaVersion: TypedFallbackQueryPlanVersion, Stages: make([]TypedFallbackQueryStage, 0, 5)}
	var releases, recordings []string
	for _, member := range members {
		releases = append(releases, member.Identification.Releases...)
		recordings = append(recordings, member.Identification.Recordings...)
	}
	add := func(kind, query string) {
		plan.Stages = append(plan.Stages, TypedFallbackQueryStage{Kind: kind, Query: query, Limit: 10})
	}
	if id != "" {
		releases = append(releases, id)
	}
	slices.Sort(releases)
	for _, release := range slices.Compact(releases) {
		add("release_id", release)
	}
	// Tag IDs extend discovery only. Keep the per-file acoustic evidence intact.
	for _, tags := range tagSets {
		values, _ := fallbackTagValues(tags, "MUSICBRAINZ_TRACKID", "MUSICBRAINZ RECORDING ID",
			"MUSICBRAINZ_RECORDINGID", "MUSICBRAINZ_RECORDING_ID")
		for _, value := range values {
			if recording, ok := parseSourceMBID(value); ok {
				recordings = append(recordings, recording)
			}
		}
	}
	slices.Sort(recordings)
	for _, recording := range slices.Compact(recordings) {
		add("recording_id", recordingIDQuery(recording))
	}
	var byArtist, catalogQuery string
	if id == "" && len(titles) == 0 {
		if artists := artistQueryTerms(tagSets); len(artists) != 0 {
			if len(plan.Stages) == 0 {
				return plan, true
			}
			byArtist = fallbackFieldQuery("artistname", artists)
			catalogQuery = fallbackFieldQuery("artist", artists)
		}
	}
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
		album, trackArtists := artistTags(tags)
		artists := textnorm.ArtistValues(trackArtists, album)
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
		tracks = textnorm.StableUniqueValues(tracks)
		add("track", recordingEditionQuery(strings.Join(tracks[:min(len(tracks), 3)], " OR ")))
	}
	if byArtist != "" && len(byArtist) <= 2048 {
		add("artist_releases", byArtist)
	}
	if catalogQuery != "" {
		add(ArtistCatalogStage, catalogQuery)
	}
	return plan, false
}

// Standalone recordings have no edition to match. Do not spend one of the
// ten hits on them or treat a missing release list as a valid empty response.
func recordingEditionQuery(query string) string {
	return "(" + query + ") AND reid:*"
}

func recordingIDQuery(id string) string {
	return recordingEditionQuery(`rid:"` + id + `"`)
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
		if textnorm.HasNonWhitespaceRune(value) {
			terms = append(terms, field+":\""+fallbackEscapePhrase(value)+"\"")
		}
	}
	if len(terms) == 1 {
		return terms[0]
	}
	return "(" + strings.Join(terms, " OR ") + ")"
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
	ordering := map[string]int{"release_id": 0, "recording_id": 1, "album": 2, "isrc": 3, "track": 4, "artist_releases": 5, ArtistCatalogStage: 6}
	if plan.SchemaVersion != TypedFallbackQueryPlanVersion {
		return nil, fmt.Errorf("fallback query plan version or stage count is invalid")
	}
	previous := -1
	for i, stage := range plan.Stages {
		order, ok := ordering[stage.Kind]
		if stage.Kind == ArtistCatalogStage && (i == 0 || ordering[plan.Stages[0].Kind] > 1) {
			return nil, fmt.Errorf("artist catalog extension requires identification")
		}
		exact := stage.Kind == "release_id" || stage.Kind == "recording_id"
		if exact {
			key := stage.Query
			if stage.Kind == "recording_id" {
				key = strings.TrimSuffix(strings.TrimPrefix(key, `(rid:"`), `") AND reid:*`)
				if recordingIDQuery(key) != stage.Query {
					return nil, fmt.Errorf("invalid recording query")
				}
			}
			id, err := uuid.Parse(key)
			if err != nil || id == uuid.Nil || id.String() != key {
				return nil, fmt.Errorf("invalid catalog identity")
			}
		}
		if !ok || order < previous || order == previous && (!exact || plan.Stages[i-1].Query >= stage.Query) ||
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
