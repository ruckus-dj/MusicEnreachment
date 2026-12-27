package persistence

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

// BuildMusicBrainzReconciliationProjection compares a new catalog against
// CURRENT. A refresh within MusicBrainz only owns explicitly evidenced fields.
func BuildMusicBrainzReconciliationProjection(ctx PublicationProviderTagContext, current map[string][]string, catalogSwitch bool) (publication.ProviderCanonicalTagProjection, error) {
	projection, err := BuildMusicBrainzRefreshTagProjection(ctx)
	if err == nil && catalogSwitch {
		projection.Tags = publication.EditionTagPatch(current, projection.Tags)
	}
	return projection, err
}

// BuildMusicBrainzRefreshTagProjection adds explicit provider clears to the
// ordinary canonical projection without changing its local-to-provider policy.
// Only fields both evidenced and explicitly present as empty are cleared.
func BuildMusicBrainzRefreshTagProjection(ctx PublicationProviderTagContext) (publication.ProviderCanonicalTagProjection, error) {
	projection, err := BuildPublicationProviderCanonicalTagProjection(ctx)
	if err != nil {
		return publication.ProviderCanonicalTagProjection{}, err
	}
	fields, err := decodeFrozenObject(ctx.Release.Fields)
	if err != nil {
		return publication.ProviderCanonicalTagProjection{}, err
	}
	for _, field := range []struct {
		name string
		tag  string
	}{
		{name: "title", tag: "ALBUM"},
		{name: "date", tag: "RELEASEDATE"},
		{name: "barcode", tag: "BARCODE"},
		{name: "country", tag: "RELEASECOUNTRY"},
		{name: "status", tag: "RELEASESTATUS"},
	} {
		if hasProviderFieldEvidence(ctx.Release.FieldEvidence, field.name) && musicBrainzExplicitEmptyString(fields[field.name]) {
			projection.Tags[field.tag] = []string{}
		}
	}
	if hasProviderFieldEvidence(ctx.Release.FieldEvidence, "label-info") && musicBrainzExplicitEmptyList(fields["label-info"]) {
		projection.Tags["LABEL"] = []string{}
		projection.Tags["CATALOGNUMBER"] = []string{}
	}
	if hasProviderFieldEvidence(ctx.Release.FieldEvidence, "release-group") {
		raw := fields["release-group"]
		if musicBrainzExplicitNull(raw) {
			for _, key := range []string{"MUSICBRAINZ_RELEASEGROUPID", "ORIGINALDATE", "RELEASETYPE", "RELEASETYPES"} {
				projection.Tags[key] = []string{}
			}
		} else if group, present, err := acceptedProviderObject(fields, "release-group"); err == nil && present {
			for _, field := range []struct {
				name string
				tag  string
			}{
				{name: "id", tag: "MUSICBRAINZ_RELEASEGROUPID"},
				{name: "first-release-date", tag: "ORIGINALDATE"},
				{name: "primary-type", tag: "RELEASETYPE"},
			} {
				if musicBrainzExplicitEmptyString(group[field.name]) {
					projection.Tags[field.tag] = []string{}
				}
			}
			if musicBrainzExplicitEmptyList(group["secondary-types"]) {
				projection.Tags["RELEASETYPES"] = []string{}
			}
		}
	}
	if publicationProviderPositionIsExact(ctx) && publicationPositionEvidence(ctx.Release.FieldEvidence, ctx.Position, "media") {
		var media []json.RawMessage
		if err := json.Unmarshal(fields["media"], &media); err == nil && ctx.Position.Medium >= 0 && ctx.Position.Medium < len(media) {
			medium, err := decodeFrozenObject(media[ctx.Position.Medium])
			if err == nil {
				if musicBrainzExplicitEmptyString(medium["format"]) {
					projection.Tags["MEDIA"] = []string{}
				}
				if musicBrainzExplicitEmptyString(medium["title"]) {
					projection.Tags["DISCSUBTITLE"] = []string{}
				}
			}
		}
	}
	_, validRecordingKey := canonicalProviderMBID(ctx.Position.RecordingProviderKey)
	if ctx.RecordingBound && ctx.Recording != nil && validRecordingKey &&
		hasProviderFieldEvidence(decodeEvidence(ctx.Recording.FieldEvidence), "isrcs") {
		position, err := resolvePublicationPositionRecording(ctx, fields)
		if err == nil && position.identity {
			recording, err := decodeFrozenObject(ctx.Recording.Fields)
			if err == nil && musicBrainzExplicitEmptyList(recording["isrcs"]) {
				projection.Tags["ISRC"] = []string{}
			}
		}
	}
	return projection, nil
}

func musicBrainzExplicitNull(raw json.RawMessage) bool {
	return len(raw) != 0 && bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func musicBrainzExplicitEmptyString(raw json.RawMessage) bool {
	if musicBrainzExplicitNull(raw) {
		return true
	}
	var value string
	return len(raw) != 0 && json.Unmarshal(raw, &value) == nil && strings.TrimSpace(value) == ""
}

func musicBrainzExplicitEmptyList(raw json.RawMessage) bool {
	if musicBrainzExplicitNull(raw) {
		return true
	}
	var values []json.RawMessage
	return len(raw) != 0 && json.Unmarshal(raw, &values) == nil && len(values) == 0
}
