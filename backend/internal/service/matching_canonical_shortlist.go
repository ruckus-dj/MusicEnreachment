package service

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// matchingCanonicalReleaseHeaders projects direct canonical cards, not browse
// summaries. In particular, only a complete normalized track collection is a
// known position count.
func matchingCanonicalReleaseHeaders(entities []persistence.MatchingCanonicalEntity) ([]MatchingReleaseHeader, error) {
	headers := make([]MatchingReleaseHeader, 0, len(entities))
	for _, entity := range entities {
		if entity.Ref.Kind != "release" || entity.Ref.ContentRevision <= 0 {
			return nil, fmt.Errorf("invalid canonical release reference")
		}
		id, err := canonicalMBID(entity.Ref.MBID)
		if err != nil || id == uuid.Nil.String() {
			return nil, fmt.Errorf("invalid canonical release identity %q", entity.Ref.MBID)
		}
		header, err := matchingCanonicalReleaseHeader(id, entity.Fields)
		if err != nil {
			return nil, err
		}
		headers = append(headers, header)
	}
	return headers, nil
}

func matchingCanonicalReleaseHeader(id string, payload json.RawMessage) (MatchingReleaseHeader, error) {
	fields, err := matchingCanonicalFields(payload)
	if err != nil {
		return MatchingReleaseHeader{}, fmt.Errorf("canonical release %q: %w", id, err)
	}
	// Exclude even malformed browse counts; they are not direct evidence.
	delete(fields, "track-count")
	directFields, err := json.Marshal(fields)
	if err != nil {
		return MatchingReleaseHeader{}, fmt.Errorf("encode canonical release %q: %w", id, err)
	}
	var release musicBrainzMatchingReleaseHeader
	if err := json.Unmarshal(directFields, &release); err != nil {
		return MatchingReleaseHeader{}, fmt.Errorf("decode canonical release %q: %w", id, err)
	}
	if strings.TrimSpace(release.Title) == "" {
		return MatchingReleaseHeader{}, fmt.Errorf("canonical release %q is missing its title", id)
	}
	release.ID = id
	// Count only the accepted direct collection, not an external count hint.
	if raw, ok := fields["normalized_tracks"]; ok {
		var tracks []json.RawMessage
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &tracks) != nil {
			return MatchingReleaseHeader{}, fmt.Errorf("canonical release %q has invalid normalized tracks", id)
		}
		for _, track := range tracks {
			var object map[string]json.RawMessage
			if err := json.Unmarshal(track, &object); err != nil || object == nil {
				return MatchingReleaseHeader{}, fmt.Errorf("canonical release %q has invalid normalized track", id)
			}
		}
		count := len(tracks)
		release.TrackCount = &count
	}
	header, err := release.shortlistHeader()
	if err != nil {
		return MatchingReleaseHeader{}, fmt.Errorf("canonical release %q: %w", id, err)
	}
	return header, nil
}

func matchingCanonicalArtistName(entity persistence.MatchingCanonicalEntity) (string, error) {
	if entity.Ref.Kind != "artist" || entity.Ref.ContentRevision <= 0 {
		return "", fmt.Errorf("invalid canonical artist reference")
	}
	id, err := canonicalMBID(entity.Ref.MBID)
	if err != nil || id == uuid.Nil.String() {
		return "", fmt.Errorf("invalid canonical artist identity %q", entity.Ref.MBID)
	}
	fields, err := matchingCanonicalFields(entity.Fields)
	if err != nil {
		return "", fmt.Errorf("canonical artist: %w", err)
	}
	var name string
	if err := json.Unmarshal(fields["name"], &name); err != nil || strings.TrimSpace(name) == "" {
		return "", fmt.Errorf("canonical artist is missing its name")
	}
	return name, nil
}

func matchingCanonicalFields(raw json.RawMessage) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, fmt.Errorf("decode fields: %w", err)
	}
	if fields == nil {
		return nil, fmt.Errorf("fields are not an object")
	}
	return fields, nil
}
