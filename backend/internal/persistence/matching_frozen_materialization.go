package persistence

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

// FrozenMaterialization is a provider-data-only projection. A later publisher
// must combine it with database-owned authority and identity mappings.
type FrozenMaterialization struct {
	SchemaVersion int                    `json:"schema_version"`
	Release       FrozenSelectedRelease  `json:"release"`
	Tracks        []FrozenRecordingTrack `json:"tracks"`
}

type FrozenSelectedRelease struct {
	ID           uuid.UUID                    `json:"id"`
	ProviderKey  string                       `json:"provider_key"`
	Title        string                       `json:"title"`
	Fields       json.RawMessage              `json:"fields"`
	FieldSources map[string]FrozenFieldSource `json:"field_sources"`
	Credits      []FrozenArtistCredit         `json:"credits"`
}

type FrozenRecordingTrack struct {
	ProviderTrackID      uuid.UUID `json:"provider_track_id"`
	ProviderReleaseID    uuid.UUID `json:"provider_release_id"`
	RecordingProviderKey string    `json:"recording_provider_key"`
	Medium               int       `json:"medium"`
	Position             int       `json:"position"`
	DisplayedNumber      string    `json:"displayed_number"`
	// TrackLengthMS is the accepted release position's own length. It is not
	// the recording length and must not be replaced by a match-score fallback.
	TrackLengthMS         *int64               `json:"track_length_ms,omitempty"`
	MediumTitle           string               `json:"medium_title,omitempty"`
	MediumFormat          string               `json:"medium_format,omitempty"`
	RecordingTitle        string               `json:"recording_title"`
	RecordingTitleSource  *FrozenFieldSource   `json:"recording_title_source,omitempty"`
	RecordingCredits      []FrozenArtistCredit `json:"recording_credits,omitempty"`
	RecordingCreditSource *FrozenFieldSource   `json:"recording_credit_source,omitempty"`
	Title                 string               `json:"title"`
	TitleSource           *FrozenFieldSource   `json:"title_source,omitempty"`
	Credits               []FrozenArtistCredit `json:"credits"`
	CreditSource          *FrozenFieldSource   `json:"credit_source,omitempty"`
	TrackCreditOverride   bool                 `json:"track_credit_override"`
}

type FrozenArtistCredit struct {
	Position          int                `json:"position"`
	ArtistProviderKey string             `json:"artist_provider_key"`
	Name              string             `json:"name"`
	ArtistName        string             `json:"artist_name"`
	ArtistNameSource  *FrozenFieldSource `json:"artist_name_source,omitempty"`
	ArtistSortName    string             `json:"artist_sort_name,omitempty"`
	JoinPhrase        string             `json:"join_phrase"`
	Source            *FrozenFieldSource `json:"source,omitempty"`
}

// FrozenFieldSource states which accepted projection field supplied a value.
// Authority and fetch order are deliberately copied from accepted evidence.
type FrozenFieldSource struct {
	EntityKind  string `json:"entity_kind"`
	ProviderKey string `json:"provider_key"`
	Field       string `json:"field"`
	Authority   int    `json:"authority"`
	FetchOrder  int64  `json:"fetch_order"`
}

// FrozenTrackAssignment binds a persisted provider track identity to its
// release-owned zero-based coordinate. IDs are supplied by the caller; this
// converter never invents replacement provider identities.
type FrozenTrackAssignment struct {
	ProviderTrackID   uuid.UUID
	ProviderReleaseID uuid.UUID
	ReleaseKey        string
	RecordingKey      string
	Medium            int
	Position          int
}

var errInvalidFrozenMaterialization = errors.New("invalid frozen matching materialization")

func acceptedProjectionToMaterialization(snapshot ProviderMatchingSnapshot, selectedReleaseKey string, assignments []FrozenTrackAssignment) (FrozenMaterialization, error) {
	return materializeAcceptedProjection(snapshot, selectedReleaseKey, assignments, nil)
}

func materializeAcceptedProjection(snapshot ProviderMatchingSnapshot, selectedReleaseKey string, assignments []FrozenTrackAssignment, entities fallbackEntities) (FrozenMaterialization, error) {
	enrich := func(credit *FrozenArtistCredit) {
		applyFrozenArtistName(entities.lookup(snapshot.ProjectionEntities, "artist", credit.ArtistProviderKey), credit)
	}
	var selected *catalogdb.MatchingRelease
	for index := range snapshot.Releases {
		if strings.EqualFold(snapshot.Releases[index].ProviderKey, selectedReleaseKey) {
			if selected != nil {
				return FrozenMaterialization{}, fmt.Errorf("%w: duplicate selected release", errInvalidFrozenMaterialization)
			}
			selected = &snapshot.Releases[index]
		}
	}
	if selected == nil || selected.ID == uuid.Nil || selected.ProviderKey == "" {
		return FrozenMaterialization{}, fmt.Errorf("%w: selected release is missing", errInvalidFrozenMaterialization)
	}
	releaseFields, err := decodeFrozenObject(selected.Fields)
	if err != nil {
		return FrozenMaterialization{}, fmt.Errorf("%w: decode selected release fields: %v", errInvalidFrozenMaterialization, err)
	}
	releaseTitle := selected.FullTitle()
	result := FrozenMaterialization{
		SchemaVersion: 2,
		Release: FrozenSelectedRelease{
			ID: selected.ID, ProviderKey: selected.ProviderKey, Title: releaseTitle,
			Fields: cloneRawJSON(selected.Fields), FieldSources: make(map[string]FrozenFieldSource),
			Credits: make([]FrozenArtistCredit, 0),
		},
		Tracks: make([]FrozenRecordingTrack, 0, len(assignments)),
	}
	for _, field := range []string{"title", "disambiguation", "artist-credit", "date", "label-info"} {
		if _, present := releaseFields[field]; present {
			if evidence, ok := selected.FieldEvidence[field]; ok {
				result.Release.FieldSources[field] = frozenFieldSource("release", selected.ProviderKey, field, evidence)
			}
		}
	}
	releaseCredits, creditPresent, err := decodeFrozenCredits(releaseFields["artist-credit"])
	if err != nil {
		return FrozenMaterialization{}, fmt.Errorf("%w: decode release credits: %v", errInvalidFrozenMaterialization, err)
	}
	if creditPresent {
		result.Release.Credits = releaseCredits
		if evidence, ok := selected.FieldEvidence["artist-credit"]; ok {
			source := frozenFieldSource("release", selected.ProviderKey, "artist-credit", evidence)
			for index := range result.Release.Credits {
				result.Release.Credits[index].Source = &source
			}
		}
	} else {
		for _, credit := range selected.Credits {
			source := frozenFieldSource("release", selected.ProviderKey, "artist-credit", catalogdb.FieldEvidence{Authority: credit.Authority, FetchOrder: credit.FetchOrder})
			result.Release.Credits = append(result.Release.Credits, FrozenArtistCredit{Position: credit.Position, ArtistProviderKey: strings.ToLower(credit.ArtistProviderKey), Name: credit.Name, JoinPhrase: credit.NameJoinPhrase, Source: &source})
		}
		if len(selected.Credits) > 0 {
			result.Release.FieldSources["artist-credit"] = FrozenFieldSource{EntityKind: "release", ProviderKey: selected.ProviderKey, Field: "artist-credit", Authority: selected.Credits[0].Authority, FetchOrder: selected.Credits[0].FetchOrder}
		}
	}
	for index := range result.Release.Credits {
		enrich(&result.Release.Credits[index])
	}

	trackByCoordinate := make(map[string]catalogdb.MatchingReleaseTrack, len(selected.Tracks))
	for _, track := range selected.Tracks {
		key := frozenMaterializationCoordinate(track.Medium, track.Position)
		if _, exists := trackByCoordinate[key]; exists {
			return FrozenMaterialization{}, fmt.Errorf("%w: duplicate accepted track coordinate", errInvalidFrozenMaterialization)
		}
		trackByCoordinate[key] = track
	}
	seenIDs := make(map[uuid.UUID]string, len(assignments))
	var normalized frozenTrackIndex
	for _, assignment := range assignments {
		if assignment.ProviderTrackID == uuid.Nil || assignment.ProviderReleaseID == uuid.Nil || assignment.Medium < 0 || assignment.Position < 0 || !strings.EqualFold(assignment.ReleaseKey, selected.ProviderKey) || assignment.ProviderReleaseID != selected.ID {
			return FrozenMaterialization{}, fmt.Errorf("%w: foreign or missing track assignment", errInvalidFrozenMaterialization)
		}
		coordinate := frozenMaterializationCoordinate(assignment.Medium, assignment.Position)
		if previous, exists := seenIDs[assignment.ProviderTrackID]; exists && previous != coordinate {
			return FrozenMaterialization{}, fmt.Errorf("%w: provider track ID has conflicting coordinates", errInvalidFrozenMaterialization)
		}
		seenIDs[assignment.ProviderTrackID] = coordinate
		track, exists := trackByCoordinate[coordinate]
		if !exists || track.ID != assignment.ProviderTrackID || !strings.EqualFold(track.RecordingProviderKey, assignment.RecordingKey) || assignment.RecordingKey == "" {
			return FrozenMaterialization{}, fmt.Errorf("%w: assignment has no accepted selected-release track", errInvalidFrozenMaterialization)
		}
		// A repeated edge at the same position is permitted for reuse by folders.
		if previous, exists := seenIDs[assignment.ProviderTrackID]; exists && previous == coordinate {
			already := false
			for _, materialized := range result.Tracks {
				if materialized.ProviderTrackID == assignment.ProviderTrackID {
					already = true
					break
				}
			}
			if already {
				continue
			}
		}
		recordingEntity := entities.lookup(snapshot.ProjectionEntities, "recording", assignment.RecordingKey)
		var raw json.RawMessage
		if recordingEntity != nil {
			raw = recordingEntity.Fields
		}
		trackFields, err := decodeFrozenObject(raw)
		if err != nil {
			return FrozenMaterialization{}, fmt.Errorf("%w: decode recording fields: %v", errInvalidFrozenMaterialization, err)
		}
		if normalized.byPosition == nil {
			normalized = indexFrozenTracks(releaseFields["normalized_tracks"])
		}
		normalizedTrack, normalizedPresent := normalized.lookup(track.Medium, track.Position, assignment.RecordingKey)
		storedRecording := recordingEntity != nil && storedRecordingMarker(recordingEntity.FieldEvidence)
		if !storedRecording {
			// Only a separately observed recording projection may supply shared
			// recording title or credits. Rank alone does not identify provenance,
			// and a pre-upgrade release cache may still hold an unmarked merged
			// projection; it must never mint provider-wide values for a new apply.
			recordingEntity = nil
		}
		var embeddedTitle string
		var embeddedCredits []FrozenArtistCredit
		var embeddedCreditsPresent bool
		if embeddedFields, ok := acceptedNormalizedRecording(normalizedTrack.Recording, selected.FieldEvidence, assignment.RecordingKey, track.Authority, track.FetchOrder); normalizedPresent && ok {
			embeddedTitle = jsonString(embeddedFields["title"])
			embeddedCredits, embeddedCreditsPresent, err = decodeFrozenCredits(embeddedFields["artist-credit"])
			if err != nil {
				return FrozenMaterialization{}, fmt.Errorf("%w: decode embedded recording credits: %v", errInvalidFrozenMaterialization, err)
			}
		}

		// Shared recording evidence comes only from an independent observation. A
		// release-nested recording is position-scoped and must never mint a
		// provider-wide recording title or credit set.
		recordingTitle := ""
		var recordingTitleSource *FrozenFieldSource
		var recordingCredits []FrozenArtistCredit
		var recordingCreditSource *FrozenFieldSource
		recordingCreditsPresent := false
		if recordingEntity != nil {
			recordingTitle = recordingEntity.Name
			if recordingTitle == "" {
				recordingTitle = jsonString(trackFields["title"])
			}
			if evidence, ok := decodeEvidence(recordingEntity.FieldEvidence)["title"]; ok && recordingTitle != "" {
				source := frozenFieldSource("recording", recordingEntity.ProviderKey, "title", evidence)
				recordingTitleSource = &source
			}
			recordingCredits, recordingCreditsPresent, err = decodeFrozenCredits(trackFields["artist-credit"])
			if err != nil {
				return FrozenMaterialization{}, fmt.Errorf("%w: decode recording credits: %v", errInvalidFrozenMaterialization, err)
			}
			if evidence, ok := decodeEvidence(recordingEntity.FieldEvidence)["artist-credit"]; ok {
				source := frozenFieldSource("recording", recordingEntity.ProviderKey, "artist-credit", evidence)
				recordingCreditSource = &source
			}
			for index := range recordingCredits {
				if recordingCreditSource != nil {
					source := *recordingCreditSource
					recordingCredits[index].Source = &source
				}
				enrich(&recordingCredits[index])
			}
		}

		title := recordingTitle
		titleSource := recordingTitleSource
		if normalizedPresent && normalizedTrack.Title != "" {
			title = normalizedTrack.Title
			titleSource = frozenNormalizedTrackSource(selected)
		} else if title == "" && embeddedTitle != "" {
			title = embeddedTitle
			titleSource = frozenNormalizedTrackSource(selected)
		} else if title == "" {
			title = track.TrackTitle
		}

		credits := recordingCredits
		trackCreditOverride := false
		creditSource := recordingCreditSource
		if normalizedPresent && normalizedTrack.ArtistCredit != nil {
			credits, _, err = decodeFrozenCredits(*normalizedTrack.ArtistCredit)
			if err != nil {
				return FrozenMaterialization{}, fmt.Errorf("%w: decode normalized track credits: %v", errInvalidFrozenMaterialization, err)
			}
			trackCreditOverride = true
			creditSource = frozenNormalizedTrackSource(selected)
		} else if !recordingCreditsPresent && embeddedCreditsPresent {
			credits = embeddedCredits
			trackCreditOverride = true
			creditSource = frozenNormalizedTrackSource(selected)
		}
		for index := range credits {
			if creditSource != nil {
				source := *creditSource
				credits[index].Source = &source
			}
			enrich(&credits[index])
		}
		var trackLengthMS *int64
		if matchingPositionFieldEvidence(selected.FieldEvidence, "normalized_tracks", track.Authority, track.FetchOrder) {
			trackLengthMS = track.ReleaseLengthMS
		}
		mediumTitle, mediumFormat := acceptedReleaseMediumValues(releaseFields["media"], selected.FieldEvidence, track.Medium, track.Authority, track.FetchOrder)
		result.Tracks = append(result.Tracks, FrozenRecordingTrack{ProviderTrackID: assignment.ProviderTrackID, ProviderReleaseID: selected.ID, RecordingProviderKey: track.RecordingProviderKey, Medium: assignment.Medium, Position: assignment.Position, DisplayedNumber: track.DisplayedNumber, TrackLengthMS: trackLengthMS, MediumTitle: mediumTitle, MediumFormat: mediumFormat, RecordingTitle: recordingTitle, RecordingTitleSource: recordingTitleSource, RecordingCredits: recordingCredits, RecordingCreditSource: recordingCreditSource, Title: title, TitleSource: titleSource, Credits: credits, CreditSource: creditSource, TrackCreditOverride: trackCreditOverride})
	}
	return result, nil
}

func frozenMaterializationCoordinate(medium, position int) string {
	return fmt.Sprintf("%d\x00%d", medium, position)
}

func decodeFrozenObject(raw json.RawMessage) (map[string]json.RawMessage, error) {
	if len(raw) == 0 {
		return map[string]json.RawMessage{}, nil
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		return nil, err
	}
	if object == nil {
		return nil, errors.New("expected object")
	}
	return object, nil
}

func jsonString(raw json.RawMessage) string {
	var value string
	_ = json.Unmarshal(raw, &value)
	return value
}
func cloneRawJSON(raw json.RawMessage) json.RawMessage { return append(json.RawMessage(nil), raw...) }
func frozenFieldSource(kind, key, field string, evidence catalogdb.FieldEvidence) FrozenFieldSource {
	return FrozenFieldSource{EntityKind: kind, ProviderKey: key, Field: field, Authority: evidence.Authority, FetchOrder: evidence.FetchOrder}
}

func decodeFrozenCredits(raw json.RawMessage) ([]FrozenArtistCredit, bool, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, false, nil
	}
	var values []struct {
		Name       string `json:"name"`
		JoinPhrase string `json:"joinphrase"`
		Artist     struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"artist"`
	}
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil, false, err
	}
	credits := make([]FrozenArtistCredit, 0, len(values))
	for position, item := range values {
		if item.Artist.ID == "" {
			continue
		}
		credits = append(credits, FrozenArtistCredit{Position: position, ArtistProviderKey: strings.ToLower(item.Artist.ID), Name: item.Name, ArtistName: item.Artist.Name, JoinPhrase: item.JoinPhrase})
	}
	// A list containing only unresolved/non-artist credits is not an explicit
	// empty list and must not clear another source's or CURRENT's credits.
	return credits, len(values) == 0 || len(credits) != 0, nil
}

func findProjectionEntity(entities []MatchingProjectionEntity, kind, key string) (*MatchingProjectionEntity, bool) {
	var found *MatchingProjectionEntity
	for index := range entities {
		if entities[index].Kind == kind && strings.EqualFold(entities[index].ProviderKey, key) {
			if found != nil {
				return nil, false
			}
			found = &entities[index]
		}
	}
	return found, found != nil
}
func decodeEvidence(raw json.RawMessage) map[string]catalogdb.FieldEvidence {
	var evidence map[string]catalogdb.FieldEvidence
	_ = json.Unmarshal(raw, &evidence)
	return evidence
}

func applyFrozenArtistName(entity *MatchingProjectionEntity, credit *FrozenArtistCredit) {
	if strings.TrimSpace(credit.ArtistName) == "" {
		credit.ArtistName = credit.Name
	}
	if entity == nil || !entity.Complete {
		return
	}
	fields, _ := decodeFrozenObject(entity.Fields)
	evidence := decodeEvidence(entity.FieldEvidence)
	if _, accepted := evidence["sort-name"]; accepted {
		credit.ArtistSortName = jsonString(fields["sort-name"])
	}
	name := entity.Name
	if name == "" {
		name = jsonString(fields["name"])
	}
	nameEvidence, hasEvidence := evidence["name"]
	if strings.TrimSpace(name) == "" || !hasEvidence {
		return
	}
	credit.ArtistName = name
	source := frozenFieldSource("artist", entity.ProviderKey, "name", nameEvidence)
	credit.ArtistNameSource = &source
}

type frozenNormalizedTrackRecord struct {
	Medium               int              `json:"medium"`
	Position             int              `json:"position"`
	RecordingProviderKey string           `json:"recording_provider_key"`
	Title                string           `json:"title"`
	ArtistCredit         *json.RawMessage `json:"artist-credit"`
	Recording            json.RawMessage  `json:"recording"`
}

func decodeFrozenTracks(raw json.RawMessage) []frozenNormalizedTrackRecord {
	var tracks []frozenNormalizedTrackRecord
	if json.Unmarshal(raw, &tracks) != nil {
		return nil
	}
	return tracks
}

type frozenTrackIndex struct {
	tracks     []frozenNormalizedTrackRecord
	byPosition map[[2]int][]int
}

func indexFrozenTracks(raw json.RawMessage) frozenTrackIndex {
	tracks := decodeFrozenTracks(raw)
	byPosition := make(map[[2]int][]int, len(tracks))
	// Keep source order so the first matching recording wins at a duplicated coordinate.
	for i, track := range tracks {
		key := [2]int{track.Medium, track.Position}
		byPosition[key] = append(byPosition[key], i)
	}
	return frozenTrackIndex{tracks: tracks, byPosition: byPosition}
}

func (index frozenTrackIndex) lookup(medium, position int, recordingKey string) (frozenNormalizedTrackRecord, bool) {
	for _, i := range index.byPosition[[2]int{medium, position}] {
		track := index.tracks[i]
		if strings.EqualFold(track.RecordingProviderKey, recordingKey) {
			return track, true
		}
	}
	return frozenNormalizedTrackRecord{}, false
}

func acceptedNormalizedTrackRecord(raw json.RawMessage, medium, position int, recordingKey string) (frozenNormalizedTrackRecord, bool) {
	for _, track := range decodeFrozenTracks(raw) {
		if track.Medium == medium && track.Position == position && strings.EqualFold(track.RecordingProviderKey, recordingKey) {
			return track, true
		}
	}
	return frozenNormalizedTrackRecord{}, false
}

func decodeFrozenRecordingObject(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, false
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil || object == nil {
		return nil, false
	}
	return object, true
}

// acceptedNormalizedRecording validates the recording embedded in the selected
// normalized track. The result is position-scoped, not shared recording data.
func acceptedNormalizedRecording(
	raw json.RawMessage,
	fieldEvidence map[string]catalogdb.FieldEvidence,
	recordingKey string,
	authority int,
	fetchOrder int64,
) (map[string]json.RawMessage, bool) {
	if recordingKey == "" || !matchingPositionFieldEvidence(fieldEvidence, "normalized_tracks", authority, fetchOrder) {
		return nil, false
	}
	recording, ok := decodeFrozenRecordingObject(raw)
	if !ok || !strings.EqualFold(jsonString(recording["id"]), recordingKey) {
		return nil, false
	}
	return recording, true
}

func frozenNormalizedTrackSource(release *catalogdb.MatchingRelease) *FrozenFieldSource {
	if evidence, ok := release.FieldEvidence["normalized_tracks"]; ok {
		source := frozenFieldSource("release", release.ProviderKey, "normalized_tracks", evidence)
		return &source
	}
	return nil
}

func acceptedNormalizedTrackTitle(raw json.RawMessage, medium, position int, recordingKey string) (string, bool) {
	var tracks []ProviderNormalizedTrack
	if json.Unmarshal(raw, &tracks) != nil {
		return "", false
	}
	for _, track := range tracks {
		if track.Medium == medium && track.Position == position && strings.EqualFold(track.RecordingProviderKey, recordingKey) {
			if track.Title != "" {
				return track.Title, true
			}
			return "", true
		}
	}
	return "", false
}
