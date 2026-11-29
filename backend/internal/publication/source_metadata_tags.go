package publication

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
)

// ProjectSelectedSourceTags projects one build from the saved analysis of its
// selected audio. It does not turn source observations into library overrides
// or establish release/recording identity. Only known, position-appropriate
// descriptive fields can fill gaps in the effective catalog projection.
func ProjectSelectedSourceTags(input TagProjectionInput, source map[string][]string, action AudioCodecAction) (TagProjection, error) {
	result, err := ProjectTags(input)
	if err != nil {
		return TagProjection{}, err
	}
	result.Tags = ProjectSourceEncoderTags(result.Tags, source, action)
	if len(source) == 0 {
		return result, nil
	}
	fallback := &librarymetadata.Envelope{Desired: make(map[string]librarymetadata.FieldValue)}
	add := func(name string, value any) {
		if value == nil || sourceFieldResolved(result, name) {
			return
		}
		fallback.Desired[name] = librarymetadata.FieldValue{
			State: librarymetadata.StateValue, Value: value, Authority: librarymetadata.AuthorityAutomatic,
			Provenance: librarymetadata.Provenance{Kind: librarymetadata.ProvenanceSourceMetadata},
		}
	}
	for field, keys := range map[string][]string{
		"subtitle": {"SUBTITLE"}, "comment": {"COMMENT"},
		"copyright": {"COPYRIGHT"}, "license": {"LICENSE"}, "website": {"WEBSITE"},
		"grouping": {"GROUPING"}, "language": {"LANGUAGE"},
	} {
		if value := firstSourceValue(source, keys...); value != "" {
			add(field, value)
		}
	}
	if slices.Equal(result.Tags["TITLE"], source["TITLE"]) {
		if value := firstSourceValue(source, "TITLESORT"); value != "" {
			add("sort_title", value)
		}
	}
	if bpm := strings.TrimSpace(firstSourceValue(source, "BPM")); bpm != "" && json.Valid([]byte(bpm)) {
		if number, err := strconv.ParseFloat(bpm, 64); err == nil && number > 0 {
			// Use the same number type as a decoded metadata envelope.
			add("bpm", json.Number(bpm))
		}
	}
	if moods := sourceValues(source, "MOOD"); len(moods) != 0 {
		add("mood", moods)
	}
	if names := sourceValues(source, "WORK"); len(names) != 0 {
		works := make([]librarymetadata.Work, 0, len(names))
		for _, name := range names {
			works = append(works, librarymetadata.Work{Name: name})
		}
		add("works", works)
	}
	if name := firstSourceValue(source, "MOVEMENTNAME"); name != "" {
		number, _ := strconv.Atoi(strings.TrimSpace(firstSourceValue(source, "MOVEMENT", "MOVEMENTNUMBER")))
		total, _ := strconv.Atoi(strings.TrimSpace(firstSourceValue(source, "MOVEMENTTOTAL", "MOVEMENTCOUNT")))
		if number > 0 && total >= number {
			add("movement", librarymetadata.Movement{Name: name, Number: number, Count: total})
		}
	}
	var contributors []librarymetadata.Contributor
	for _, mapping := range contributorTagMappings {
		keys := []string{mapping.nameTag}
		if mapping.role == "composer" {
			keys = append(keys, "WRITER")
		}
		for _, name := range sourceValues(source, keys...) {
			contributors = append(contributors, librarymetadata.Contributor{Name: name, Role: mapping.role})
		}
	}
	var performerKeys []string
	for key := range source {
		if key == "PERFORMER" || strings.HasPrefix(key, "PERFORMER:") {
			performerKeys = append(performerKeys, key)
		}
	}
	slices.Sort(performerKeys)
	for _, key := range performerKeys {
		_, instrument, _ := strings.Cut(key, ":")
		if instrument == "PERFORMER" {
			instrument = "" // normalized empty-subrole sentinel
		}
		for _, name := range sourceValues(source, key) {
			contributors = append(contributors, librarymetadata.Contributor{Name: name, Role: "performer", Instrument: instrument})
		}
	}
	if len(contributors) != 0 {
		add("contributors", contributors)
	}
	result.Notices = append(result.Notices, applyDesired(result.Tags, result.Fields, librarymetadata.ScopePosition, fallback, true, input.OutputContainer)...)
	return result, nil
}

func sourceFieldResolved(projected TagProjection, field string) bool {
	for _, scope := range []librarymetadata.Scope{librarymetadata.ScopeRelease, librarymetadata.ScopePosition} {
		if field == "sort_title" && scope == librarymetadata.ScopeRelease {
			continue // ALBUMSORT does not supply TITLESORT.
		}
		if _, present := projected.Fields[string(scope)+"."+field]; present {
			return true // includes an explicit clear or an unrepresentable override
		}
		if keys, ok := normalizedTagKeys(scope, field); ok {
			for _, key := range keys {
				if _, present := projected.Tags[key]; present {
					return true
				}
			}
		}
	}
	return false
}

func firstSourceValue(source map[string][]string, aliases ...string) string {
	values := sourceValues(source, aliases...)
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

func sourceValues(source map[string][]string, aliases ...string) []string {
	for _, key := range aliases {
		var values []string
		for _, value := range source[key] {
			if strings.TrimSpace(value) != "" && !strings.ContainsAny(value, "\x00\v") {
				values = append(values, value)
			}
		}
		if len(values) != 0 {
			return values
		}
	}
	return nil
}
