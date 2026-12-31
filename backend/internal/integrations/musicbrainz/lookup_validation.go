package musicbrainz

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// ValidateLookupPayload validates a standard lookup response before it is used
// or persisted. An empty expectedMBID permits any valid response ID.
func ValidateLookupPayload(kind, expectedMBID string, payload json.RawMessage) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(payload, &raw); err != nil || raw == nil {
		return errors.New("invalid musicbrainz lookup object")
	}
	if _, ok := raw["error"]; ok {
		return errors.New("musicbrainz lookup returned an error")
	}
	var id, name string
	if unmarshalString(raw["id"], &id) != nil || !validMBID(id) ||
		(expectedMBID != "" && !strings.EqualFold(id, expectedMBID)) {
		return errors.New("invalid musicbrainz lookup entity id")
	}
	field := "title"
	switch kind {
	case "artist":
		field = "name"
	case "release", "recording":
	default:
		return errors.New("invalid musicbrainz lookup kind")
	}
	if unmarshalString(raw[field], &name) != nil || strings.TrimSpace(name) == "" {
		return errors.New("invalid musicbrainz lookup entity name")
	}
	if _, _, err := parseScore(raw["score"]); err != nil {
		return err
	}
	if _, err := DecodeGenres(raw["genres"]); err != nil {
		return err
	}
	if err := validateLookupCredits(raw); err != nil {
		return err
	}
	switch kind {
	case "artist":
		var sortName string
		if unmarshalString(raw["sort-name"], &sortName) != nil {
			return errors.New("invalid musicbrainz artist sort-name")
		}
	case "recording":
		if !validRecordingTagIDs(payload) {
			return ErrInvalidResponse
		}
		var releases []struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(raw["releases"], &releases) != nil || releases == nil {
			return errors.New("invalid musicbrainz recording releases")
		}
		for _, release := range releases {
			if !validMBID(release.ID) {
				return errors.New("invalid musicbrainz recording release id")
			}
		}
	case "release":
		if !ValidReleaseTagIDs(payload) || !validReleaseLabelInfo(raw["label-info"]) {
			return ErrInvalidResponse
		}
		media, err := lookupArray(raw["media"])
		if err != nil {
			return errors.New("invalid musicbrainz release media")
		}
		trackIDs := make(map[string]bool)
		for i, medium := range media {
			if err := validateLookupMedium(medium, trackIDs); err != nil {
				return fmt.Errorf("invalid musicbrainz medium %d: %w", i, err)
			}
		}
	}
	return nil
}

// A null list is optional, but a null entry cannot be projected as a
// label/catalog pair. A catalog number without a label is valid.
func validReleaseLabelInfo(raw json.RawMessage) bool {
	if isMissingOrNull(raw) {
		return true
	}
	var labels []*struct {
		Catalog string `json:"catalog-number"`
		Label   struct {
			Name string `json:"name"`
		} `json:"label"`
	}
	if json.Unmarshal(raw, &labels) != nil {
		return false
	}
	for _, entry := range labels {
		if entry == nil {
			return false
		}
	}
	return true
}

func lookupArray(raw json.RawMessage) ([]json.RawMessage, error) {
	var values []json.RawMessage
	if isMissingOrNull(raw) || json.Unmarshal(raw, &values) != nil || values == nil {
		return nil, errors.New("expected array")
	}
	return values, nil
}

func validateLookupMedium(payload json.RawMessage, trackIDs map[string]bool) error {
	var medium map[string]json.RawMessage
	if json.Unmarshal(payload, &medium) != nil || medium == nil {
		return errors.New("expected object")
	}
	var count int
	if isMissingOrNull(medium["track-count"]) || json.Unmarshal(medium["track-count"], &count) != nil || count < 0 {
		return errors.New("invalid track-count")
	}
	tracksRaw, hasTracks := medium["tracks"]
	offsetRaw, hasOffset := medium["track-offset"]
	positions := make(map[int]bool)
	if count == 0 {
		if hasTracks {
			tracks, err := lookupArray(tracksRaw)
			if err != nil || len(tracks) != 0 {
				return errors.New("incomplete tracks")
			}
		}
		if hasOffset {
			var offset int
			if isMissingOrNull(offsetRaw) || json.Unmarshal(offsetRaw, &offset) != nil || offset != 0 {
				return errors.New("incomplete tracks")
			}
		}
	} else {
		tracks, err := lookupArray(tracksRaw)
		var offset int
		if err != nil || len(tracks) == 0 || !hasOffset || isMissingOrNull(offsetRaw) ||
			json.Unmarshal(offsetRaw, &offset) != nil || offset != 0 || len(tracks) != count {
			return errors.New("incomplete tracks")
		}
		for _, track := range tracks {
			if err := validateLookupTrack(track, trackIDs, positions); err != nil {
				return err
			}
		}
	}
	if pregap, ok := medium["pregap"]; ok {
		if err := validateLookupTrack(pregap, trackIDs, positions); err != nil {
			return err
		}
	}
	if data, ok := medium["data-tracks"]; ok {
		tracks, err := lookupArray(data)
		if err != nil || len(tracks) == 0 {
			return errors.New("invalid data-tracks")
		}
		for _, track := range tracks {
			if err := validateLookupTrack(track, trackIDs, positions); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateLookupTrack(payload json.RawMessage, trackIDs map[string]bool, positions map[int]bool) error {
	var track map[string]json.RawMessage
	if json.Unmarshal(payload, &track) != nil || track == nil {
		return errors.New("invalid track")
	}
	var id, title, number string
	var position int
	if unmarshalString(track["id"], &id) != nil || !validMBID(id) ||
		unmarshalString(track["title"], &title) != nil ||
		unmarshalString(track["number"], &number) != nil ||
		isMissingOrNull(track["position"]) || json.Unmarshal(track["position"], &position) != nil || position < 0 {
		return errors.New("invalid track identity")
	}
	key := strings.ToLower(id)
	if trackIDs[key] || positions[position] {
		return errors.New("duplicate track identity or position")
	}
	trackIDs[key] = true
	positions[position] = true
	if err := validateLookupCredits(track); err != nil {
		return err
	}
	var recording map[string]json.RawMessage
	if json.Unmarshal(track["recording"], &recording) != nil || recording == nil ||
		unmarshalString(recording["id"], &id) != nil || !validMBID(id) ||
		unmarshalString(recording["title"], &title) != nil {
		return errors.New("invalid track recording")
	}
	return validateLookupCredits(recording)
}

func validateLookupCredits(object map[string]json.RawMessage) error {
	raw, present := object["artist-credit"]
	if !present {
		return nil
	}
	credits, err := lookupArray(raw)
	if err != nil {
		return errors.New("invalid artist-credit")
	}
	for _, item := range credits {
		var credit, artist map[string]json.RawMessage
		if json.Unmarshal(item, &credit) != nil || credit == nil ||
			json.Unmarshal(credit["artist"], &artist) != nil || artist == nil {
			return errors.New("invalid artist-credit entry")
		}
		var id, name, artistName string
		if unmarshalString(artist["id"], &id) != nil || !validMBID(id) {
			return errors.New("invalid artist-credit artist id")
		}
		if value, ok := credit["name"]; ok && unmarshalString(value, &name) != nil {
			return errors.New("invalid artist-credit name")
		}
		if value, ok := artist["name"]; ok && unmarshalString(value, &artistName) != nil {
			return errors.New("invalid artist-credit artist name")
		}
		var joinphrase string
		if value, ok := credit["joinphrase"]; ok && unmarshalString(value, &joinphrase) != nil {
			return errors.New("invalid artist-credit joinphrase")
		}
		if (name != "" && strings.TrimSpace(name) == "") ||
			(name == "" && strings.TrimSpace(artistName) == "") {
			return errors.New("invalid artist-credit name")
		}
	}
	return nil
}
