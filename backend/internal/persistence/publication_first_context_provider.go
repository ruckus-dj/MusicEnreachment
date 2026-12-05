package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/uptrace/bun"
)

// firstPublicationProviderFacts is the saved provider fallback for one exact
// release position. Members only carry facts justified by an accepted
// projection field or an exact Local provider catalog row.
type firstPublicationProviderFacts struct {
	ReleaseFields   map[string]librarymetadata.FieldValue
	PositionFields  map[string]librarymetadata.FieldValue
	ReleaseID       *uuid.UUID
	ReleaseGroupID  *uuid.UUID
	RecordingID     *uuid.UUID
	ReleaseTrackID  *uuid.UUID
	DisplayedNumber string
	TrackNumber     *int
	TrackTotal      *int
	DiscTotal       *int
	CatalogNumbers  []string
}

func newFirstPublicationProviderFacts() *firstPublicationProviderFacts {
	return &firstPublicationProviderFacts{
		ReleaseFields:  make(map[string]librarymetadata.FieldValue),
		PositionFields: make(map[string]librarymetadata.FieldValue),
	}
}

func mergeFirstPublicationProviderFacts(target, source *firstPublicationProviderFacts) {
	if target == nil || source == nil {
		return
	}
	for name, value := range source.ReleaseFields {
		if _, exists := target.ReleaseFields[name]; !exists {
			target.ReleaseFields[name] = value
		}
	}
	for name, value := range source.PositionFields {
		if _, exists := target.PositionFields[name]; !exists {
			target.PositionFields[name] = value
		}
	}
	if target.ReleaseID == nil {
		target.ReleaseID = source.ReleaseID
	}
	if target.ReleaseGroupID == nil {
		target.ReleaseGroupID = source.ReleaseGroupID
	}
	if target.RecordingID == nil {
		target.RecordingID = source.RecordingID
	}
	if target.ReleaseTrackID == nil {
		target.ReleaseTrackID = source.ReleaseTrackID
	}
	if target.DisplayedNumber == "" {
		target.DisplayedNumber = source.DisplayedNumber
	}
	if target.TrackNumber == nil {
		target.TrackNumber = source.TrackNumber
	}
	if target.TrackTotal == nil {
		target.TrackTotal = source.TrackTotal
	}
	if target.DiscTotal == nil {
		target.DiscTotal = source.DiscTotal
	}
	if len(target.CatalogNumbers) == 0 && len(source.CatalogNumbers) != 0 {
		target.CatalogNumbers = append([]string(nil), source.CatalogNumbers...)
	}
}

func firstPublicationProviderField(name, source string, value any) librarymetadata.FieldValue {
	return librarymetadata.FieldValue{
		State: librarymetadata.StateValue, Value: value, Authority: librarymetadata.AuthorityAutomatic,
		Provenance: librarymetadata.Provenance{Kind: librarymetadata.ProvenanceProvider, SourceField: source},
	}
}

func firstPublicationNonemptyValues(values []string) []string {
	result := make([]string, 0, len(values))
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			result = append(result, value)
		}
	}
	return result
}

func firstPublicationProviderUUID(value string) *uuid.UUID {
	canonical, ok := canonicalProviderMBID(value)
	if !ok {
		return nil
	}
	id, err := uuid.Parse(canonical)
	if err != nil {
		return nil
	}
	return &id
}

type firstPublicationMusicBrainzEdge struct {
	ReleaseKey      string
	TrackID         uuid.UUID
	RecordingID     uuid.UUID
	RecordingKey    string
	Medium          int
	Position        int
	DisplayedNumber string
	Authority       int
	FetchOrder      int64
}

func readFirstPublicationMusicBrainzEdge(
	ctx context.Context,
	tx bun.IDB,
	source catalogProviderSource,
	releaseID, positionID uuid.UUID,
) (*firstPublicationMusicBrainzEdge, error) {
	var rows []firstPublicationMusicBrainzEdge
	err := tx.NewRaw(`SELECT release.provider_key AS release_key,
			accepted.track_id, accepted.recording_id,
			recording.provider_key AS recording_key,
			accepted.medium, accepted.position, accepted.displayed_number,
			accepted.authority, accepted.fetch_order
		FROM provider_local_release release_binding
		JOIN provider ON provider.id=release_binding.provider_id AND provider.code='musicbrainz'
		JOIN provider_release release ON release.id=release_binding.provider_release_id AND release.provider_id=release_binding.provider_id
		JOIN provider_local_track track_binding ON track_binding.provider_id=release_binding.provider_id
		JOIN provider_source_release_track accepted ON accepted.provider_source_id=? AND accepted.provider_id=track_binding.provider_id
			AND accepted.track_id=track_binding.provider_track_id
			AND accepted.release_id=release_binding.provider_release_id AND accepted.present
		JOIN provider_recording recording ON recording.id=accepted.recording_id AND recording.provider_id=accepted.provider_id
		JOIN release_track local_edge ON local_edge.release_id=release_binding.local_release_id
			AND local_edge.track_id=track_binding.local_track_id AND local_edge.id=?
		WHERE release_binding.provider_id=? AND release_binding.local_release_id=?
		ORDER BY release.provider_key,accepted.track_id`, source.ID, positionID, source.ProviderID, releaseID).Scan(ctx, &rows)
	if err != nil {
		return nil, fmt.Errorf("read first publication provider position binding: %w", err)
	}
	if len(rows) != 1 {
		return nil, nil
	}
	return &rows[0], nil
}

func readFirstPublicationMusicBrainzProviderFacts(
	ctx context.Context,
	tx bun.IDB,
	accepted *acceptedProviderReleaseFields,
	releaseID, positionID uuid.UUID,
	medium, ordinal int,
	recordingID *uuid.UUID,
) (*firstPublicationProviderFacts, error) {
	facts := newFirstPublicationProviderFacts()
	facts.ReleaseID = firstPublicationProviderUUID(accepted.key)
	if _, present := accepted.evidence["date"]; present {
		date, valuePresent, err := acceptedProviderString(accepted.fields, "date")
		if err != nil {
			return nil, fmt.Errorf("decode accepted provider release date: %w", err)
		}
		if valuePresent && librarymetadata.ValidPartialDate(date) {
			facts.ReleaseFields["release_date"] = firstPublicationProviderField("release_date", "date", date)
		}
	}
	if _, present := accepted.evidence["release-group"]; present {
		group, groupPresent, err := acceptedProviderObject(accepted.fields, "release-group")
		if err != nil {
			return nil, fmt.Errorf("decode accepted provider release group: %w", err)
		}
		if groupPresent {
			groupID, _, err := acceptedProviderString(group, "id")
			if err != nil {
				return nil, fmt.Errorf("decode accepted provider release group id: %w", err)
			}
			facts.ReleaseGroupID = firstPublicationProviderUUID(groupID)
			original, originalPresent, err := acceptedProviderString(group, "first-release-date")
			if err != nil {
				return nil, fmt.Errorf("decode accepted provider original release date: %w", err)
			}
			if originalPresent && librarymetadata.ValidPartialDate(original) {
				facts.ReleaseFields["original_release_date"] = firstPublicationProviderField("original_release_date", "release-group.first-release-date", original)
			}
			primary, primaryPresent, err := acceptedProviderString(group, "primary-type")
			if err != nil {
				return nil, fmt.Errorf("decode accepted provider release primary type: %w", err)
			}
			if primaryPresent && strings.TrimSpace(primary) != "" {
				facts.ReleaseFields["release_primary_type"] = firstPublicationProviderField("release_primary_type", "release-group.primary-type", primary)
			}
			secondary, secondaryPresent, err := acceptedProviderStringList(group, "secondary-types")
			if err != nil {
				return nil, fmt.Errorf("decode accepted provider release secondary types: %w", err)
			}
			if secondaryPresent && len(secondary) != 0 {
				facts.ReleaseFields["release_secondary_types"] = firstPublicationProviderField("release_secondary_types", "release-group.secondary-types", secondary)
			}
		}
	}
	for _, field := range []struct {
		name string
		key  string
	}{
		{name: "barcode", key: "barcode"},
		{name: "release_country", key: "country"},
		{name: "release_status", key: "status"},
	} {
		if _, present := accepted.evidence[field.key]; !present {
			continue
		}
		value, valuePresent, err := acceptedProviderString(accepted.fields, field.key)
		if err != nil {
			return nil, fmt.Errorf("decode accepted provider release %s: %w", field.name, err)
		}
		if valuePresent && strings.TrimSpace(value) != "" {
			facts.ReleaseFields[field.name] = firstPublicationProviderField(field.name, field.key, value)
		}
	}
	if _, present := accepted.evidence["label-info"]; present {
		labels, catalogNumbers, err := acceptedReleaseLabelInfo(accepted.fields["label-info"])
		if err != nil {
			return nil, err
		}
		if len(labels) != 0 {
			facts.ReleaseFields["label"] = firstPublicationProviderField("label", "label-info", labels)
		}
		facts.CatalogNumbers = append(facts.CatalogNumbers, firstPublicationNonemptyValues(catalogNumbers)...)
	}
	edge, err := readFirstPublicationMusicBrainzEdge(ctx, tx, accepted.source, releaseID, positionID)
	if err != nil {
		return nil, err
	}
	if edge == nil || !strings.EqualFold(edge.ReleaseKey, accepted.key) || edge.Medium != medium || edge.Position != ordinal {
		return facts, nil
	}
	facts.DisplayedNumber = edge.DisplayedNumber
	if number, err := strconv.Atoi(strings.TrimSpace(edge.DisplayedNumber)); err == nil && number > 0 {
		facts.TrackNumber = &number
	}
	typedEvidence, err := firstPublicationProviderEvidence(accepted.evidence, "media", "normalized_tracks", "__tracks")
	if err != nil {
		return nil, err
	}
	providerPosition := MatchingReleaseTrack{
		ID: edge.TrackID, Medium: edge.Medium, Position: edge.Position, RecordingProviderKey: edge.RecordingKey,
		Authority: edge.Authority, FetchOrder: edge.FetchOrder,
	}
	if publicationPositionEvidence(typedEvidence, providerPosition, "media") {
		value, valuePresent, err := acceptedPublicationMediaAt(accepted.fields, edge.Medium)
		if err != nil {
			return nil, fmt.Errorf("decode accepted provider media: %w", err)
		}
		if valuePresent {
			if strings.TrimSpace(value.Format) != "" {
				facts.ReleaseFields["media"] = firstPublicationProviderField("media", "media.format", []string{value.Format})
			}
			if strings.TrimSpace(value.Title) != "" {
				facts.PositionFields["disc_title"] = firstPublicationProviderField("disc_title", "media.title", value.Title)
			}
		}
	}
	if trackTotal, discTotal, ok := acceptedPublicationTotals(accepted.fields, typedEvidence, providerPosition); ok {
		facts.TrackTotal = &trackTotal
		facts.DiscTotal = &discTotal
	}
	if native, ok := acceptedPublicationNativeReleaseTrackMBID(accepted.fields, typedEvidence, providerPosition, accepted.key); ok {
		facts.ReleaseTrackID = firstPublicationProviderUUID(native)
	}

	embedded := publicationEmbeddedRecording(accepted.fields, typedEvidence, providerPosition)
	for name, value := range musicBrainzRecordingPublicationFields(embedded) {
		facts.PositionFields[name] = value
	}
	if recordingID != nil {
		var record struct {
			Fields   []byte `bun:"fields"`
			Evidence []byte `bun:"field_evidence"`
		}
		// The exact local/provider recording binding owns the recording identity
		// even when no direct observation entity has arrived. A fresh automatic
		// release lookup may expose only the release-embedded recording.
		err := tx.NewRaw(`SELECT entity.fields, entity.field_evidence
			FROM provider_local_recording binding
			JOIN provider_recording recording ON recording.id=binding.provider_recording_id AND recording.provider_id=binding.provider_id
			LEFT JOIN provider_source_entity entity ON entity.provider_source_id=? AND entity.provider_id=binding.provider_id
				AND entity.entity_kind='recording' AND entity.provider_key=recording.provider_key
			WHERE binding.provider_id=? AND recording.provider_key=? AND binding.local_recording_id=?`,
			accepted.source.ID, accepted.source.ProviderID, edge.RecordingKey, *recordingID).Scan(ctx, &record)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("read first publication provider recording binding: %w", err)
		}
		if err == nil {
			facts.RecordingID = firstPublicationProviderUUID(edge.RecordingKey)
			if len(record.Fields) != 0 && len(record.Evidence) != 0 &&
				(embedded == nil || matchingDirectRecordingMarker(record.Evidence)) {
				fields, decodeErr := decodeFrozenObject(record.Fields)
				if decodeErr != nil {
					return nil, fmt.Errorf("decode accepted provider recording fields: %w", decodeErr)
				}
				evidence, decodeErr := decodeFrozenEvidence(record.Evidence)
				if decodeErr != nil {
					return nil, fmt.Errorf("decode accepted provider recording evidence: %w", decodeErr)
				}
				for name, value := range acceptedMusicBrainzRecordingPublicationFields(fields, evidence) {
					facts.PositionFields[name] = value
				}
			}
		}
	}
	return facts, nil
}

func firstPublicationProviderEvidence(raw map[string]json.RawMessage, keys ...string) (map[string]ProviderFieldEvidence, error) {
	result := make(map[string]ProviderFieldEvidence, len(keys))
	for _, key := range keys {
		value, present := raw[key]
		if !present {
			continue
		}
		evidence, err := acceptedReleaseFieldEvidence(value)
		if err != nil {
			return nil, fmt.Errorf("accepted provider %s evidence: %w", key, err)
		}
		result[key] = evidence
	}
	return result, nil
}

func decodeFrozenEvidence(raw json.RawMessage) (map[string]ProviderFieldEvidence, error) {
	var evidence map[string]ProviderFieldEvidence
	if len(raw) == 0 || string(raw) == "null" {
		return map[string]ProviderFieldEvidence{}, nil
	}
	if err := json.Unmarshal(raw, &evidence); err != nil || evidence == nil {
		return nil, errors.New("expected an evidence object")
	}
	return evidence, nil
}

func readFirstPublicationLocalProviderFacts(ctx context.Context, tx bun.IDB, releaseID uuid.UUID) (*firstPublicationProviderFacts, error) {
	facts := newFirstPublicationProviderFacts()
	var release struct {
		ID       uuid.UUID       `bun:"id,type:uuid"`
		Metadata json.RawMessage `bun:"metadata,type:jsonb"`
	}
	err := tx.NewRaw(`SELECT provider_release.id,provider_release.metadata
		FROM provider_local_release binding
		JOIN provider_release ON provider_release.id=binding.provider_release_id AND provider_release.provider_id=binding.provider_id
		WHERE binding.provider_id=? AND binding.local_release_id=?`, localProviderID, releaseID).Scan(ctx, &release)
	if errors.Is(err, sql.ErrNoRows) {
		return facts, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read first publication Local provider facts: %w", err)
	}
	var metadata struct {
		PrimaryType    *string  `json:"release_group_primary_type"`
		SecondaryTypes []string `json:"release_group_secondary_types"`
		Edition        *struct {
			ReleaseDate   string `json:"release_date"`
			Country       string `json:"country"`
			Format        string `json:"format"`
			Label         string `json:"label"`
			CatalogNumber string `json:"catalog_number"`
		} `json:"edition"`
	}
	if err := json.Unmarshal(release.Metadata, &metadata); err != nil {
		return nil, fmt.Errorf("decode first publication Local provider facts: %w", err)
	}
	if metadata.PrimaryType != nil && strings.TrimSpace(*metadata.PrimaryType) != "" {
		facts.ReleaseFields["release_primary_type"] = firstPublicationProviderField("release_primary_type", "release_group_primary_type", *metadata.PrimaryType)
	}
	secondary := make([]string, 0, len(metadata.SecondaryTypes))
	for _, value := range metadata.SecondaryTypes {
		if strings.TrimSpace(value) != "" {
			secondary = append(secondary, value)
		}
	}
	if len(secondary) != 0 {
		facts.ReleaseFields["release_secondary_types"] = firstPublicationProviderField("release_secondary_types", "release_group_secondary_types", secondary)
	}
	if edition := metadata.Edition; edition != nil {
		if librarymetadata.ValidPartialDate(edition.ReleaseDate) {
			facts.ReleaseFields["release_date"] = firstPublicationProviderField("release_date", "edition.release_date", edition.ReleaseDate)
		}
		if strings.TrimSpace(edition.Country) != "" {
			facts.ReleaseFields["release_country"] = firstPublicationProviderField("release_country", "edition.country", edition.Country)
		}
		facts.CatalogNumbers = append(facts.CatalogNumbers, firstPublicationNonemptyValues([]string{edition.CatalogNumber})...)
		if strings.TrimSpace(edition.Label) != "" {
			facts.ReleaseFields["label"] = firstPublicationProviderField("label", "edition.label", []string{edition.Label})
		}
		if strings.TrimSpace(edition.Format) != "" {
			facts.ReleaseFields["media"] = firstPublicationProviderField("media", "edition.format", []string{edition.Format})
		}
	}
	var trackCount int
	if err := tx.NewRaw(`SELECT count(*) FROM provider_release_track WHERE provider_id=? AND release_id=? AND present`, localProviderID, release.ID).Scan(ctx, &trackCount); err != nil {
		return nil, fmt.Errorf("read first publication Local provider track count: %w", err)
	}
	if trackCount > 0 {
		discTotal := 1
		facts.TrackTotal = &trackCount
		facts.DiscTotal = &discTotal
	}
	return facts, nil
}

func applyFirstPublicationProviderFacts(result *LibraryFirstPublicationContext) {
	facts := result.providerFacts
	if facts == nil || result.Tags.Release.Desired == nil || result.Tags.Position.Desired == nil {
		return
	}
	if result.ResolvedOptionalFields == nil {
		result.ResolvedOptionalFields = make(map[string]librarymetadata.ResolvedField)
	}
	for name, value := range facts.ReleaseFields {
		if firstPublicationLocalFieldPresent(result, name) {
			continue
		}
		result.Tags.Release.Desired.Desired[name] = value
		result.ResolvedOptionalFields[name] = librarymetadata.ResolvedField{Present: true, Scope: librarymetadata.ScopeRelease, Field: value}
	}
	for name, value := range facts.PositionFields {
		if firstPublicationLocalFieldPresent(result, name) {
			continue
		}
		result.Tags.Position.Desired.Desired[name] = value
		result.ResolvedOptionalFields[name] = librarymetadata.ResolvedField{Present: true, Scope: librarymetadata.ScopePosition, Field: value}
	}
	if len(facts.CatalogNumbers) != 0 && !firstPublicationLocalFieldPresent(result, "catalog_number") {
		// Catalog number is scalar for manual editing, but accepted provider
		// data retains every label-info catalog number in the output.
		result.Tags.Release.CatalogNumbers = append([]string(nil), facts.CatalogNumbers...)
	}
	if result.Tags.Release.ID == nil &&
		!firstPublicationEnvelopeHasField(&result.Metadata.Release.Envelope, "release_mbid") {
		result.Tags.Release.ID = facts.ReleaseID
		setReleaseMBIDTemplateTokens(result.TemplateTokens, result.Tags.Release.ID)
	}
	if result.Tags.Release.GroupID == nil &&
		!firstPublicationEnvelopeHasField(&result.Metadata.Release.Envelope, "release_group_mbid") {
		result.Tags.Release.GroupID = facts.ReleaseGroupID
	}
	if result.Tags.Position.RecordingID == nil &&
		!firstPublicationEnvelopeHasField(&result.Metadata.Position.Envelope, "recording_mbid") &&
		!firstPublicationEnvelopeHasField(&result.Metadata.Track.Envelope, "recording_mbid") &&
		!firstPublicationEnvelopeHasField(&result.Metadata.Recording.Envelope, "recording_mbid") {
		result.Tags.Position.RecordingID = facts.RecordingID
	}
	if result.Tags.Position.ReleaseTrackID == nil &&
		!firstPublicationEnvelopeHasField(&result.Metadata.Position.Envelope, "release_track_mbid") {
		result.Tags.Position.ReleaseTrackID = facts.ReleaseTrackID
	}
	if strings.TrimSpace(result.TemplateTokens["TRACK_NUMBER"]) == "" {
		if strings.TrimSpace(facts.DisplayedNumber) != "" {
			result.TemplateTokens["TRACK_NUMBER"] = facts.DisplayedNumber
		}
		if result.Tags.Position.TrackNumber == nil &&
			!firstPublicationEnvelopeHasField(&result.Metadata.Position.Envelope, "track_number") {
			result.Tags.Position.TrackNumber = facts.TrackNumber
		}
	}
	if result.Tags.Position.TrackTotal == nil &&
		!firstPublicationEnvelopeHasField(&result.Metadata.Position.Envelope, "track_total") {
		result.Tags.Position.TrackTotal = facts.TrackTotal
	}
	if result.Tags.Position.DiscTotal == nil &&
		!firstPublicationEnvelopeHasField(&result.Metadata.Position.Envelope, "disc_total") {
		result.Tags.Position.DiscTotal = facts.DiscTotal
	}
}

// firstPublicationLocalFieldPresent reports a local value or explicit clear in
// any metadata scope that can own the field. An absent marker is not a clear
// and does not suppress the provider fallback.
func firstPublicationLocalFieldPresent(result *LibraryFirstPublicationContext, name string) bool {
	return result.ResolvedOptionalFields[name].Present
}

// firstPublicationEnvelopeHasField treats every local intent, including absent
// and explicit empty, as terminal for identity and numbering fields.
func firstPublicationEnvelopeHasField(envelope *librarymetadata.Envelope, name string) bool {
	if envelope == nil {
		return false
	}
	_, exists := envelope.Desired[name]
	return exists
}
