package musicbrainz

import (
	"encoding/json"
	"errors"
	"strings"
)

// ProjectAcceptedLookup reconstructs a lookup result from a previously
// accepted standard response without making another request.
func ProjectAcceptedLookup(kind, mbid string, data []byte) (LookupResult, error) {
	if err := ValidateLookupPayload(kind, mbid, data); err != nil {
		return LookupResult{}, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return LookupResult{}, err
	}
	var title, name string
	field, value := "title", &title
	if kind == "artist" {
		field, value = "name", &name
	}
	if err := unmarshalString(fields[field], value); err != nil {
		return LookupResult{}, errors.New("invalid musicbrainz lookup name or title")
	}
	if kind == "release" {
		title = projectedReleaseTitle(title, fields)
	}
	score, _, err := parseScore(fields["score"])
	if err != nil {
		return LookupResult{}, err
	}
	return LookupResult{
		Entity:               projectEntity(fields, data, strings.ToLower(mbid), title, name, score),
		Raw:                  cloneRaw(data),
		ReleaseMediaComplete: kind == "release",
	}, nil
}
