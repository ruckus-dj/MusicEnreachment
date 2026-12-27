package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

// firstPublicationProviderFacts is the saved provider fallback for one exact
// release position. Members only carry facts justified by an accepted
// projection field or an exact Local provider catalog row.
type firstPublicationProviderFacts struct {
	ReleaseTitle, TrackTitle, RecordingTitle string
	ReleaseCredits, PositionCredits          []librarymetadata.ArtistCredit
	TrackLengthMS, RecordingLengthMS         *int64
	PositionOverride                         bool
	LocalExternalRecording                   bool
	RecordingBound                           bool
	ReleaseFields                            map[string]librarymetadata.FieldValue
	PositionFields                           map[string]librarymetadata.FieldValue
	ReleaseID                                *uuid.UUID
	ReleaseGroupID                           *uuid.UUID
	RecordingID                              *uuid.UUID
	ReleaseTrackID                           *uuid.UUID
	DiscNumber, TrackNumber                  *int
	TrackTotal                               *int
	DiscTotal                                *int
	CatalogNumbers                           []string
}

func newFirstPublicationProviderFacts() *firstPublicationProviderFacts {
	return &firstPublicationProviderFacts{
		ReleaseFields:  make(map[string]librarymetadata.FieldValue),
		PositionFields: make(map[string]librarymetadata.FieldValue),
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
	ReleaseKey   string
	TrackID      uuid.UUID
	RecordingID  uuid.UUID
	RecordingKey string
	Medium       int
	Position     int
	Authority    int
	FetchOrder   int64
}

func readFirstPublicationMusicBrainzEdge(
	ctx context.Context,
	tx bun.IDB,
	source catalogdb.Source,
	releaseID, positionID uuid.UUID,
) (*firstPublicationMusicBrainzEdge, error) {
	var rows []firstPublicationMusicBrainzEdge
	err := tx.NewRaw(`SELECT release.provider_key AS release_key,
			accepted.track_id, accepted.recording_id,
			recording.provider_key AS recording_key,
			accepted.medium, accepted.position,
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
	if _, ok := accepted.evidence["title"]; ok {
		facts.ReleaseTitle = jsonString(accepted.fields["title"])
	}
	if _, ok := accepted.evidence["artist-credit"]; ok {
		credits, err := firstPublicationMusicBrainzCredits(ctx, tx, accepted.source.ProviderID, accepted.fields["artist-credit"])
		if err != nil {
			return nil, err
		}
		facts.ReleaseCredits = credits
	} else if raw, ok := accepted.evidence["__credits"]; ok {
		proof, err := acceptedReleaseFieldEvidence(raw)
		if err != nil {
			return nil, err
		}
		err = tx.NewRaw(`SELECT b.local_artist_id::text AS artist_id,c.name AS credit_name,c.name_join_phrase AS join_phrase
			FROM provider_source_release_artist_credit c
			JOIN provider_local_release r ON r.provider_id=c.provider_id AND r.provider_release_id=c.release_id
			LEFT JOIN provider_local_artist b ON b.provider_id=c.provider_id AND b.provider_artist_id=c.artist_id AND c.authority=? AND c.fetch_order=?
			WHERE r.local_release_id=? AND c.provider_source_id=? AND c.provider_id=? AND c.present ORDER BY c.position`, proof.Authority, proof.FetchOrder, releaseID, accepted.source.ID, accepted.source.ProviderID).Scan(ctx, &facts.ReleaseCredits)
		if err != nil {
			return nil, err
		}
	}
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
	return facts.readMusicBrainzPosition(ctx, tx, accepted, releaseID, positionID, medium, ordinal, recordingID)
}

func (facts *firstPublicationProviderFacts) readMusicBrainzPosition(
	ctx context.Context, tx bun.IDB, accepted *acceptedProviderReleaseFields,
	releaseID, positionID uuid.UUID, medium, ordinal int, recordingID *uuid.UUID,
) (*firstPublicationProviderFacts, error) {
	edge, err := readFirstPublicationMusicBrainzEdge(ctx, tx, accepted.source, releaseID, positionID)
	if err != nil {
		return nil, err
	}
	if edge == nil || !strings.EqualFold(edge.ReleaseKey, accepted.key) || edge.Medium != medium || edge.Position != ordinal {
		return facts, nil
	}
	typedEvidence, err := firstPublicationProviderEvidence(accepted.evidence, "media", "normalized_tracks", "__tracks")
	if err != nil {
		return nil, err
	}
	providerPosition := catalogdb.MatchingReleaseTrack{
		ID: edge.TrackID, Medium: edge.Medium, Position: edge.Position, RecordingProviderKey: edge.RecordingKey,
		Authority: edge.Authority, FetchOrder: edge.FetchOrder,
	}
	facts.DiscNumber = firstPublicationIntPointer(edge.Medium + 1)
	facts.TrackNumber = acceptedPublicationTrackNumber(accepted.fields, typedEvidence, providerPosition)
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
	facts.RecordingTitle = jsonString(embedded["title"])
	creditData := embedded["artist-credit"]
	if track := publicationNormalizedTrack(accepted.fields, typedEvidence, providerPosition); track != nil {
		facts.TrackTitle = track.Title
		facts.TrackLengthMS = track.LengthMS
		if embedded != nil {
			facts.RecordingLengthMS = matchingRecordingLength(track.TrackRecording)
		}
		if track.ArtistCredit != nil {
			facts.PositionOverride = true
			creditData = *track.ArtistCredit
		}
	}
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
			if len(record.Fields) != 0 && storedRecordingMarker(record.Evidence) {
				fields, decodeErr := decodeFrozenObject(record.Fields)
				if decodeErr != nil {
					return nil, fmt.Errorf("decode accepted provider recording fields: %w", decodeErr)
				}
				evidence, decodeErr := decodeFrozenEvidence(record.Evidence)
				if decodeErr != nil {
					return nil, fmt.Errorf("decode accepted provider recording evidence: %w", decodeErr)
				}
				if hasProviderFieldEvidence(evidence, "title") {
					facts.RecordingTitle = jsonString(fields["title"])
				}
				if hasProviderFieldEvidence(evidence, "length") {
					if length := matchingRecordingLength(record.Fields); length != nil && *length > 0 {
						facts.RecordingLengthMS = length
					}
				}
				if !facts.PositionOverride && hasProviderFieldEvidence(evidence, "artist-credit") {
					creditData = fields["artist-credit"]
				}
				for name, value := range acceptedMusicBrainzRecordingPublicationFields(fields, evidence) {
					facts.PositionFields[name] = value
				}
			}
		}
	}
	facts.PositionCredits, err = firstPublicationMusicBrainzCredits(ctx, tx, accepted.source.ProviderID, creditData)
	return facts, err
}

func firstPublicationMusicBrainzCredits(ctx context.Context, tx bun.IDB, providerID uuid.UUID, raw json.RawMessage) ([]librarymetadata.ArtistCredit, error) {
	credits, _, usable, err := decodePublicationCredits(raw)
	if err != nil || !usable || len(credits) == 0 {
		return nil, err
	}
	keys := make([]string, len(credits))
	for i, c := range credits {
		keys[i] = c.ArtistProviderKey
	}
	var bindings []struct {
		ProviderKey   string
		LocalArtistID uuid.UUID
	}
	if err := tx.NewRaw(`SELECT a.provider_key,b.local_artist_id FROM provider_artist a
		JOIN provider_local_artist b ON b.provider_id=a.provider_id AND b.provider_artist_id=a.id
		WHERE a.provider_id=? AND a.provider_key IN (?)`, providerID, bun.List(keys)).Scan(ctx, &bindings); err != nil {
		return nil, err
	}
	ids := make(map[string]uuid.UUID, len(bindings))
	for _, b := range bindings {
		ids[b.ProviderKey] = b.LocalArtistID
	}
	// These credits come from the accepted edition or its exact recording.
	// An existing destination can predate an artist binding. Preserve the
	// provider identity in that case without inventing a local artist.
	result, err := canonicalCredits(credits, nil, nil)
	if err != nil || len(result) != len(credits) {
		return nil, err
	}
	for i, c := range credits {
		if id, ok := ids[c.ArtistProviderKey]; ok {
			result[i].ArtistID = id.String()
		}
	}
	return result, nil
}

func firstPublicationProviderEvidence(raw map[string]json.RawMessage, keys ...string) (map[string]catalogdb.FieldEvidence, error) {
	result := make(map[string]catalogdb.FieldEvidence, len(keys))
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

func decodeFrozenEvidence(raw json.RawMessage) (map[string]catalogdb.FieldEvidence, error) {
	var evidence map[string]catalogdb.FieldEvidence
	if len(raw) == 0 || string(raw) == "null" {
		return map[string]catalogdb.FieldEvidence{}, nil
	}
	if err := json.Unmarshal(raw, &evidence); err != nil || evidence == nil {
		return nil, errors.New("expected an evidence object")
	}
	return evidence, nil
}

func readFirstPublicationLocalProviderFacts(ctx context.Context, tx bun.IDB, releaseID, positionID uuid.UUID) (*firstPublicationProviderFacts, error) {
	facts := newFirstPublicationProviderFacts()
	var release struct {
		Title    string
		ID       uuid.UUID       `bun:"id,type:uuid"`
		Metadata json.RawMessage `bun:"metadata,type:jsonb"`
	}
	err := tx.NewRaw(`SELECT provider_release.id,provider_release.title,provider_release.metadata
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
	facts.ReleaseTitle = release.Title
	// Local credits may explicitly reference an artist from another catalog.
	// Resolve that exact identity and keep missing bindings visible.
	if err := tx.NewRaw(`SELECT b.local_artist_id::text AS artist_id,
        CASE WHEN a.provider_id=(SELECT id FROM provider WHERE code='musicbrainz') THEN a.provider_key END AS mbid,c.credit_name,c.name_join_phrase AS join_phrase
		FROM provider_release_artist_credit c
        LEFT JOIN provider_artist a ON a.id=c.artist_id
        LEFT JOIN provider_local_artist b ON b.provider_id=a.provider_id AND b.provider_artist_id=a.id
		WHERE c.provider_id=? AND c.release_id=? AND c.present ORDER BY c.position`, localProviderID, release.ID).Scan(ctx, &facts.ReleaseCredits); err != nil {
		return nil, err
	}
	var edge struct {
		Medium, Position, TrackTotal, DiscTotal int
		Title                                   string
		RecordingTitle                          string
		RecordingBound                          bool
		ID                                      uuid.UUID
		ProviderID                              uuid.UUID
		ProviderKey                             string
		Metadata                                json.RawMessage
	}
	err = tx.NewRaw(`SELECT t.medium,t.position,
        (SELECT count(*) FROM provider_release_track x WHERE x.provider_id=t.provider_id AND x.release_id=t.release_id AND x.medium=t.medium AND x.present) AS track_total,
        (SELECT count(DISTINCT x.medium) FROM provider_release_track x WHERE x.provider_id=t.provider_id AND x.release_id=t.release_id AND x.present) AS disc_total,
        t.metadata->>'title_override' AS title,r.title AS recording_title,r.id,r.provider_id,r.provider_key,r.metadata,
        EXISTS (SELECT 1 FROM provider_local_recording m WHERE m.provider_id=r.provider_id
            AND m.provider_recording_id=r.id AND m.local_recording_id=p.recording_id) AS recording_bound
		FROM release_track p JOIN provider_local_track b ON b.local_track_id=p.track_id AND b.provider_id=?
		JOIN provider_release_track t ON t.id=b.provider_track_id AND t.provider_id=b.provider_id AND t.release_id=? AND t.present
		JOIN provider_recording r ON r.id=t.recording_id
		WHERE p.id=? AND p.release_id=?`, localProviderID, release.ID, positionID, releaseID).Scan(ctx, &edge)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if err == nil {
		facts.RecordingBound = edge.RecordingBound
		facts.TrackNumber = firstPublicationIntPointer(edge.Position + 1)
		facts.DiscNumber = firstPublicationIntPointer(edge.Medium + 1)
		facts.TrackTotal, facts.DiscTotal = &edge.TrackTotal, &edge.DiscTotal
		facts.TrackTitle = edge.Title
		if edge.ProviderID == localProviderID {
			facts.RecordingTitle = edge.RecordingTitle
			err = tx.NewRaw(`SELECT b.local_artist_id::text AS artist_id,
        CASE WHEN a.provider_id=(SELECT id FROM provider WHERE code='musicbrainz') THEN a.provider_key END AS mbid,c.item->>'credit_name' AS credit_name,c.item->>'join_phrase' AS join_phrase
				FROM jsonb_array_elements(?::jsonb->'credits') WITH ORDINALITY c(item,ord)
				LEFT JOIN provider_artist a ON a.id=(c.item->>'artist_id')::uuid
                LEFT JOIN provider_local_artist b ON b.provider_id=a.provider_id AND b.provider_artist_id=a.id
                ORDER BY c.ord`, string(edge.Metadata)).Scan(ctx, &facts.PositionCredits)
			if err != nil {
				return nil, err
			}
		} else {
			fields, evidence, found, err := firstPublicationAcceptedMBEntity(ctx, tx, edge.ProviderID, edge.ProviderKey, "recording")
			if err != nil {
				return nil, err
			}
			facts.LocalExternalRecording = true
			if found && hasProviderFieldEvidence(evidence, "title") {
				facts.RecordingTitle = jsonString(fields["title"])
			}
			if found && hasProviderFieldEvidence(evidence, "artist-credit") {
				facts.PositionCredits, err = firstPublicationMusicBrainzCredits(ctx, tx, edge.ProviderID, fields["artist-credit"])
				if err != nil {
					return nil, err
				}
			}
		}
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
	result.Tags.Position.TrackNumber = facts.TrackNumber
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
