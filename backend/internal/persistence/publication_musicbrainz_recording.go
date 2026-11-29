package persistence

import (
	"encoding/json"
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
)

type musicBrainzRelationship struct {
	TargetType       string                    `json:"target-type"`
	Type             string                    `json:"type"`
	TargetCredit     string                    `json:"target-credit"`
	Attributes       []string                  `json:"attributes"`
	AttributeCredits map[string]string         `json:"attribute-credits"`
	Artist           *musicBrainzRelationParty `json:"artist"`
	Work             *musicBrainzRelationParty `json:"work"`
}

type musicBrainzRelationParty struct {
	ID            string                    `json:"id"`
	Name          string                    `json:"name"`
	Title         string                    `json:"title"`
	Relationships []musicBrainzRelationship `json:"relations"`
}

// The caller supplies only fields authorized for the exactly bound recording
// or its exact release position. Relations never create local artist links.
func musicBrainzRecordingPublicationFields(fields map[string]json.RawMessage) map[string]librarymetadata.FieldValue {
	result := make(map[string]librarymetadata.FieldValue)
	put := func(name, source string, values []any) {
		if len(values) > 0 {
			result[name] = librarymetadata.FieldValue{
				State: librarymetadata.StateValue, Value: values, Authority: librarymetadata.AuthorityAutomatic,
				Provenance: librarymetadata.Provenance{Kind: librarymetadata.ProvenanceProvider, SourceField: source},
			}
		}
	}
	var rawISRCs []string
	if json.Unmarshal(fields["isrcs"], &rawISRCs) == nil {
		var isrcs []any
		seen := make(map[string]bool)
		for _, value := range rawISRCs {
			if value = strings.TrimSpace(value); value != "" && !seen[value] {
				isrcs = append(isrcs, value)
				seen[value] = true
			}
		}
		put("isrc", "isrcs", isrcs)
	}
	var relationships []musicBrainzRelationship
	if json.Unmarshal(fields["relations"], &relationships) != nil {
		return result
	}

	var works, contributors []any
	seenWorks := make(map[string]bool)
	seenContributors := make(map[[4]string]bool)
	addContributor := func(relation musicBrainzRelationship, fromWork bool) {
		if relation.TargetType != "artist" || relation.Artist == nil {
			return
		}
		role := musicBrainzContributorRole(relation.Type)
		if role == "" || fromWork && role != "composer" && role != "lyricist" && role != "arranger" {
			return
		}
		name := strings.TrimSpace(relation.TargetCredit)
		if name == "" {
			name = strings.TrimSpace(relation.Artist.Name)
		}
		if name == "" {
			return
		}
		mbid, _ := canonicalProviderMBID(relation.Artist.ID)
		for _, instrument := range musicBrainzContributorInstruments(relation, role) {
			key := [4]string{role, name, mbid, instrument}
			if seenContributors[key] {
				continue
			}
			seenContributors[key] = true
			contributor := map[string]any{"name": name, "role": role}
			if mbid != "" {
				contributor["mbid"] = mbid
			}
			if instrument != "" {
				contributor["instrument"] = instrument
			}
			contributors = append(contributors, contributor)
		}
	}
	for _, relation := range relationships {
		if relation.TargetType == "artist" {
			addContributor(relation, false)
		}
		if relation.TargetType != "work" || relation.Type != "performance" || relation.Work == nil {
			continue
		}
		work := relation.Work
		id, _ := canonicalProviderMBID(work.ID)
		title := strings.TrimSpace(work.Title)
		if title != "" {
			key := id
			if key == "" {
				key = title
			}
			if !seenWorks[key] {
				seenWorks[key] = true
				value := map[string]any{"name": title}
				if id != "" {
					value["mbid"] = id
				}
				works = append(works, value)
			}
		}
		for _, credit := range work.Relationships {
			addContributor(credit, true)
		}
	}
	put("works", "relations", works)
	put("contributors", "relations", contributors)
	return result
}

func musicBrainzContributorRole(relationType string) string {
	switch relationType {
	case "composer", "lyricist", "conductor", "arranger", "engineer", "producer", "remixer":
		return relationType
	case "instrument arranger", "vocal arranger", "orchestrator":
		return "arranger"
	case "recording", "mastering", "recording engineer", "mastering engineer", "audio engineer", "sound engineer":
		return "engineer"
	case "mix", "mixing":
		return "mixer"
	case "DJ-mix", "dj-mix":
		return "djmixer"
	case "director", "video director":
		return "director"
	case "instrument", "vocal", "performer":
		return "performer"
	default:
		return ""
	}
}

func musicBrainzContributorInstruments(relation musicBrainzRelationship, role string) []string {
	if role != "performer" {
		return []string{""}
	}
	var instruments []string
	for _, value := range relation.Attributes {
		switch value {
		case "additional", "guest", "solo", "lead", "minor", "other":
			continue
		}
		instrument := strings.TrimSpace(relation.AttributeCredits[value])
		if instrument == "" || strings.ContainsAny(instrument, "=\x00\v") {
			instrument = strings.TrimSpace(value)
		}
		if instrument != "" {
			instruments = append(instruments, instrument)
		}
	}
	if len(instruments) == 0 {
		instruments = append(instruments, "")
	}
	return instruments
}
