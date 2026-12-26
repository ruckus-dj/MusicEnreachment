package service

import (
	"bytes"
	"encoding/json"

	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
)

// Only visit Release positions in the response schema. Other objects (including
// release groups and recordings) can have their own title and disambiguation.
func releasePayload(kind string, raw json.RawMessage) (json.RawMessage, bool) {
	if !bytes.Contains(raw, []byte(`"disambiguation"`)) {
		return raw, false
	}
	var root map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&root) != nil {
		return raw, false
	}
	var changed bool
	switch kind {
	case "release_lookup":
		changed = setReleaseTitle(root)
	case "release_search", "artist_release_browse", "recording_lookup":
		changed = setReleaseTitles(root)
	case "recording_search":
		recordings, _ := root["recordings"].([]any)
		for _, item := range recordings {
			recording, _ := item.(map[string]any)
			if setReleaseTitles(recording) {
				changed = true
			}
		}
	}
	if !changed {
		return raw, false
	}
	payload, err := json.Marshal(root)
	if err != nil {
		return raw, false
	}
	return payload, true
}

func setReleaseTitles(parent map[string]any) bool {
	releases, _ := parent["releases"].([]any)
	changed := false
	for _, item := range releases {
		release, _ := item.(map[string]any)
		if setReleaseTitle(release) {
			changed = true
		}
	}
	return changed
}

func setReleaseTitle(release map[string]any) bool {
	title, _ := release["title"].(string)
	comment, _ := release["disambiguation"].(string)
	full := domain.ReleaseTitle(title, comment)
	if full == title {
		return false
	}
	release["title"] = full
	return true
}
