package publication

import (
	"strconv"
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
)

// ProviderCanonicalTagValues contains only canonical values whose accepted
// source and field evidence were established by persistence.
type ProviderCanonicalTagValues struct {
	ReleaseTitle     *string
	ReleaseCredits   []librarymetadata.ArtistCredit
	PositionTitle    *string
	PositionCredits  []librarymetadata.ArtistCredit
	ReleaseDate      string
	ReleaseMBID      string
	ReleaseGroupMBID string
	OriginalDate     string
	ReleaseType      string
	ReleaseTypes     []string
	Barcode          string
	ReleaseCountry   string
	ReleaseStatus    string
	Labels           []string
	CatalogNumbers   []string
	Media            []string
	DiscTitle        string
	DiscNumber       *int
	DiscTotal        *int
	TrackNumber      *int
	TrackTotal       *int
	Genres           []string
	RecordingMBID    string
	ReleaseTrackMBID string
	ISRCs            []string
	// PositionFields carries position-scoped structured values whose accepted
	// evidence and scope were settled by persistence (for example ISRC, works,
	// and contributor roles from one exact recording observation).
	PositionFields  map[string]librarymetadata.FieldValue
	OutputContainer AudioContainer
	// The presence flags distinguish an accepted empty credit list from a
	// missing one. Only an accepted empty list clears existing artist tags.
	ReleaseCreditsPresent  bool
	PositionCreditsPresent bool
}

type ProviderCanonicalTagProjection struct {
	Tags    map[string][]string
	Notices []string
}

// RenderProviderCanonicalTagValues renders supplied canonical values through
// the same credit formatter used by ordinary publication tag projection.
func RenderProviderCanonicalTagValues(values ProviderCanonicalTagValues) map[string][]string {
	return ProjectProviderCanonicalTagValues(values).Tags
}

func ProjectProviderCanonicalTagValues(values ProviderCanonicalTagValues) ProviderCanonicalTagProjection {
	tags := make(map[string][]string)
	fields := make(map[string]TagFieldResult)
	result := ProviderCanonicalTagProjection{Tags: tags, Notices: []string{}}
	if values.ReleaseTitle != nil && *values.ReleaseTitle != "" {
		tags["ALBUM"] = []string{*values.ReleaseTitle}
	}
	if values.PositionTitle != nil && *values.PositionTitle != "" {
		tags["TITLE"] = []string{*values.PositionTitle}
	}
	setProviderStringTag(tags, "RELEASEDATE", values.ReleaseDate)
	setProviderStringTag(tags, "MUSICBRAINZ_ALBUMID", values.ReleaseMBID)
	setProviderStringTag(tags, "MUSICBRAINZ_RELEASEGROUPID", values.ReleaseGroupMBID)
	setProviderStringTag(tags, "ORIGINALDATE", values.OriginalDate)
	setProviderStringTag(tags, "RELEASETYPE", values.ReleaseType)
	setProviderStringTag(tags, "BARCODE", values.Barcode)
	setProviderStringTag(tags, "RELEASECOUNTRY", values.ReleaseCountry)
	setProviderStringTag(tags, "RELEASESTATUS", values.ReleaseStatus)
	setProviderStringTag(tags, "MUSICBRAINZ_TRACKID", values.RecordingMBID)
	setProviderStringTag(tags, "MUSICBRAINZ_RELEASETRACKID", values.ReleaseTrackMBID)
	setProviderStringTag(tags, "DISCSUBTITLE", values.DiscTitle)
	setProviderListTag(tags, "RELEASETYPES", values.ReleaseTypes)
	setProviderListTag(tags, "LABEL", values.Labels)
	setProviderListTag(tags, "CATALOGNUMBER", values.CatalogNumbers)
	setProviderListTag(tags, "MEDIA", values.Media)
	setProviderNumberTag(tags, "DISCNUMBER", values.DiscNumber)
	setProviderNumberTag(tags, "DISCTOTAL", values.DiscTotal)
	setProviderNumberTag(tags, "TRACKNUMBER", values.TrackNumber)
	setProviderNumberTag(tags, "TRACKTOTAL", values.TrackTotal)
	setProviderListTag(tags, "GENRE", values.Genres)
	setProviderListTag(tags, "ISRC", values.ISRCs)
	if values.ReleaseCreditsPresent || len(values.ReleaseCredits) != 0 {
		result.Notices = append(result.Notices, setCredits(tags, fields, "album_artist_credit", "ALBUMARTIST", "ALBUMARTISTS", "MUSICBRAINZ_ALBUMARTISTID", "ALBUMARTISTSORT", "ALBUMARTISTSSORT", values.ReleaseCredits)...)
	}
	if values.PositionCreditsPresent || len(values.PositionCredits) != 0 {
		result.Notices = append(result.Notices, setCredits(tags, fields, "artist_credit", "ARTIST", "ARTISTS", "MUSICBRAINZ_ARTISTID", "ARTISTSORT", "ARTISTSSORT", values.PositionCredits)...)
	}
	if len(values.PositionFields) != 0 {
		desired := librarymetadata.Envelope{Version: librarymetadata.EnvelopeVersion, Scope: librarymetadata.ScopePosition, Desired: values.PositionFields}
		result.Notices = append(result.Notices, applyDesired(tags, fields, librarymetadata.ScopePosition, &desired, true, values.OutputContainer)...)
		clearUnpairedProviderIDs(tags)
	}
	result.Notices = append(result.Notices, filterNativePositionNumbers(tags, fields, values.OutputContainer)...)
	return result
}

// An overlay that replaces names must also replace their identity array. When
// the new array is unrepresentable, explicitly clear its old values instead.
func clearUnpairedProviderIDs(tags map[string][]string) {
	clearUnpaired := func(names, ids string) {
		if _, present := tags[names]; present {
			if _, present := tags[ids]; !present {
				tags[ids] = []string{}
			}
		}
	}
	clearUnpaired("WORK", "MUSICBRAINZ_WORKID")
	for _, role := range contributorTagMappings {
		clearUnpaired(role.nameTag, role.mbidTag)
	}
	var performerKeys []string
	for key := range tags {
		if strings.HasPrefix(key, "PERFORMER:") {
			performerKeys = append(performerKeys, key)
		}
	}
	for _, key := range performerKeys {
		instrument := strings.TrimPrefix(key, "PERFORMER:")
		if instrument == "PERFORMER" {
			instrument = ""
		}
		clearUnpaired(key, performerTagKey("MUSICBRAINZ_PERFORMERID", instrument))
	}
}

func setProviderNumberTag(tags map[string][]string, key string, value *int) {
	if value != nil {
		tags[key] = []string{strconv.Itoa(*value)}
	}
}

func setProviderStringTag(tags map[string][]string, key, value string) {
	if strings.TrimSpace(value) != "" && (!strings.HasPrefix(key, "MUSICBRAINZ_") || !zeroMBID(value)) {
		tags[key] = []string{value}
	}
}

func setProviderListTag(tags map[string][]string, key string, values []string) {
	filtered := make([]string, 0, len(values))
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			filtered = append(filtered, value)
		}
	}
	if len(filtered) != 0 {
		tags[key] = filtered
	}
}
