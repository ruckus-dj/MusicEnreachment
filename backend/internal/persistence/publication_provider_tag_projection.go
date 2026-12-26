package persistence

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/musicbrainz"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

func acceptedAlbumTitle(fields map[string]json.RawMessage, evidence map[string]catalogdb.FieldEvidence) (*string, error) {
	if !hasProviderFieldEvidence(evidence, "title") {
		return nil, nil
	}
	title := jsonString(fields["title"])
	if strings.TrimSpace(title) == "" {
		return nil, nil
	}
	if hasProviderFieldEvidence(evidence, "disambiguation") {
		comment, _, err := acceptedProviderString(fields, "disambiguation")
		if err != nil {
			return nil, fmt.Errorf("decode accepted provider release disambiguation: %w", err)
		}
		title = domain.ReleaseTitle(title, comment)
	}
	return &title, nil
}

func buildPublicationProviderCanonicalTagPatch(context PublicationProviderTagContext, notices *[]string) (map[string][]string, error) {
	values := publication.ProviderCanonicalTagValues{OutputContainer: context.OutputContainer}
	releaseFields, err := decodeFrozenObject(context.Release.Fields)
	if err != nil {
		return nil, err
	}
	values.ReleaseTitle, err = acceptedAlbumTitle(releaseFields, context.Release.FieldEvidence)
	if err != nil {
		return nil, err
	}
	if hasProviderFieldEvidence(context.Release.FieldEvidence, "date") {
		date, present, decodeErr := acceptedProviderString(releaseFields, "date")
		if decodeErr != nil {
			return nil, decodeErr
		}
		if present && librarymetadata.ValidPartialDate(date) {
			values.ReleaseDate = date
		}
	}
	for _, field := range []struct {
		name  string
		value *string
	}{
		{name: "barcode", value: &values.Barcode},
		{name: "country", value: &values.ReleaseCountry},
		{name: "status", value: &values.ReleaseStatus},
	} {
		if !hasProviderFieldEvidence(context.Release.FieldEvidence, field.name) {
			continue
		}
		value, present, decodeErr := acceptedProviderString(releaseFields, field.name)
		if decodeErr != nil {
			return nil, decodeErr
		}
		if present {
			*field.value = value
		}
	}
	if hasProviderFieldEvidence(context.Release.FieldEvidence, "label-info") {
		values.Labels, values.CatalogNumbers, err = acceptedReleaseLabelInfo(releaseFields["label-info"])
		if err != nil {
			return nil, err
		}
	}
	if publicationProviderPositionIsExact(context) && publicationPositionEvidence(context.Release.FieldEvidence, context.Position, "media") {
		media, present, mediaErr := acceptedPublicationMediaAt(releaseFields, context.Position.Medium)
		if mediaErr != nil {
			return nil, mediaErr
		}
		if present {
			if strings.TrimSpace(media.Format) != "" {
				values.Media = []string{media.Format}
			}
			if strings.TrimSpace(media.Title) != "" {
				values.DiscTitle = media.Title
			}
		}
	}
	if publicationProviderPositionIsExact(context) {
		discNumber := context.Position.Medium + 1
		values.DiscNumber = &discNumber
		values.TrackNumber = acceptedPublicationTrackNumber(releaseFields, context.Release.FieldEvidence, context.Position)
		if trackTotal, discTotal, ok := acceptedPublicationTotals(releaseFields, context.Release.FieldEvidence, context.Position); ok {
			if trackTotal > 0 {
				values.TrackTotal = &trackTotal
			}
			if discTotal > 0 {
				values.DiscTotal = &discTotal
			}
		}
	}
	if native, ok := acceptedPublicationNativeReleaseTrackMBID(releaseFields, context.Release.FieldEvidence, context.Position, context.Release.ProviderKey); ok {
		values.ReleaseTrackMBID = native
	}
	genreReferences, explicitEmptyGenre, _, err := resolvePublicationTagGenres(context.forGenres(), releaseFields)
	if err != nil {
		return nil, err
	}
	for _, genre := range genreReferences {
		values.Genres = append(values.Genres, genre.Name)
	}
	values.ReleaseMBID, _ = canonicalProviderMBID(context.Release.ProviderKey)
	if hasProviderFieldEvidence(context.Release.FieldEvidence, "release-group") {
		group, present, decodeErr := acceptedProviderObject(releaseFields, "release-group")
		if decodeErr != nil {
			return nil, decodeErr
		}
		if present {
			groupID, _, decodeErr := acceptedProviderString(group, "id")
			if decodeErr != nil {
				return nil, decodeErr
			}
			if id, ok := canonicalProviderMBID(groupID); ok {
				values.ReleaseGroupMBID = id
			}
			values.OriginalDate, _, decodeErr = acceptedProviderString(group, "first-release-date")
			if decodeErr != nil {
				return nil, decodeErr
			}
			if !librarymetadata.ValidPartialDate(values.OriginalDate) {
				values.OriginalDate = ""
			}
			values.ReleaseType, _, decodeErr = acceptedProviderString(group, "primary-type")
			if decodeErr != nil {
				return nil, decodeErr
			}
			values.ReleaseTypes, _, decodeErr = acceptedProviderStringList(group, "secondary-types")
			if decodeErr != nil {
				return nil, decodeErr
			}
		}
	}
	if hasProviderFieldEvidence(context.Release.FieldEvidence, "artist-credit") {
		credits, present, usable, decodeErr := decodePublicationCredits(releaseFields["artist-credit"])
		if decodeErr != nil {
			return nil, decodeErr
		}
		if usable {
			values.ReleaseCreditsPresent = present
			values.ReleaseCredits, err = canonicalCredits(credits, context.ArtistEntities, context.ArtistFacts)
			if err != nil {
				return nil, err
			}
			if len(values.ReleaseCredits) != len(credits) {
				values.ReleaseCreditsPresent, values.ReleaseCredits = false, nil
			}
		}
	} else if hasProviderFieldEvidence(context.Release.FieldEvidence, "__credits") && len(context.Release.Credits) != 0 {
		values.ReleaseCredits, err = canonicalRelationalCredits(context.Release.Credits, context.ArtistEntities, context.ArtistFacts)
		if err != nil {
			return nil, err
		}
		if len(values.ReleaseCredits) != len(context.Release.Credits) {
			values.ReleaseCredits = nil
		}
	}

	positionRecording, err := resolvePublicationPositionRecording(context, releaseFields)
	if err != nil {
		return nil, err
	}
	positionTitle := positionRecording.title
	if strings.TrimSpace(positionTitle) == "" && positionRecording.direct &&
		hasProviderFieldEvidence(decodeEvidence(context.Recording.FieldEvidence), "title") {
		fields, decodeErr := decodeFrozenObject(context.Recording.Fields)
		if decodeErr != nil {
			return nil, decodeErr
		}
		positionTitle = jsonString(fields["title"])
	}
	if strings.TrimSpace(positionTitle) == "" && positionRecording.modern {
		positionTitle = positionRecording.embeddedTitle
	}
	if strings.TrimSpace(positionTitle) != "" {
		values.PositionTitle = &positionTitle
	}

	positionCreditsAccepted := false
	if positionRecording.creditsPresent {
		positionCreditsAccepted = true
		if positionRecording.creditsUsable {
			values.PositionCreditsPresent = true
			values.PositionCredits, err = canonicalCredits(positionRecording.credits, context.ArtistEntities, context.ArtistFacts)
			if err != nil {
				return nil, err
			}
			if len(values.PositionCredits) != len(positionRecording.credits) {
				values.PositionCreditsPresent, values.PositionCredits = false, nil
			}
		}
	}
	if !positionCreditsAccepted {
		if positionRecording.direct && hasProviderFieldEvidence(decodeEvidence(context.Recording.FieldEvidence), "artist-credit") {
			fields, decodeErr := decodeFrozenObject(context.Recording.Fields)
			if decodeErr != nil {
				return nil, decodeErr
			}
			credits, present, usable, decodeErr := decodePublicationCredits(fields["artist-credit"])
			if decodeErr != nil {
				return nil, decodeErr
			}
			if usable {
				values.PositionCreditsPresent = present
				values.PositionCredits, err = canonicalCredits(credits, context.ArtistEntities, context.ArtistFacts)
				if err != nil {
					return nil, err
				}
				if len(values.PositionCredits) != len(credits) {
					values.PositionCreditsPresent, values.PositionCredits = false, nil
				}
			}
		} else if positionRecording.modern && positionRecording.embeddedCreditsPresent {
			if positionRecording.embeddedCreditsUsable {
				values.PositionCreditsPresent = true
				values.PositionCredits, err = canonicalCredits(positionRecording.embeddedCredits, context.ArtistEntities, context.ArtistFacts)
				if err != nil {
					return nil, err
				}
				if len(values.PositionCredits) != len(positionRecording.embeddedCredits) {
					values.PositionCreditsPresent, values.PositionCredits = false, nil
				}
			}
		}
	}
	if context.RecordingBound {
		if recordingMBID, valid := canonicalProviderMBID(context.Position.RecordingProviderKey); valid {
			values.RecordingMBID = recordingMBID
			if positionRecording.identity && hasProviderFieldEvidence(decodeEvidence(context.Recording.FieldEvidence), "isrcs") {
				recordingFields, decodeErr := decodeFrozenObject(context.Recording.Fields)
				if decodeErr != nil {
					return nil, decodeErr
				}
				values.ISRCs, _, decodeErr = acceptedProviderStringList(recordingFields, "isrcs")
				if decodeErr != nil {
					return nil, decodeErr
				}
			}
		}
	}
	if fields := publicationProviderRecordingFields(context, releaseFields, positionRecording); len(fields) != 0 {
		values.PositionFields = fields
	}
	rendered := publication.ProjectProviderCanonicalTagValues(values)
	patch := rendered.Tags
	if notices != nil {
		*notices = append(*notices, rendered.Notices...)
	}
	if explicitEmptyGenre {
		patch["GENRE"] = []string{}
	}
	return patch, nil
}

type publicationPositionRecording struct {
	title                  string
	credits                []FrozenArtistCredit
	creditsPresent         bool
	creditsUsable          bool
	modern                 bool
	direct                 bool
	identity               bool
	embeddedTitle          string
	embeddedCredits        []FrozenArtistCredit
	embeddedCreditsPresent bool
	embeddedCreditsUsable  bool
}

// Edition-specific values take precedence over a direct recording lookup.
// The embedded recording can fill gaps only for its own release position.
func resolvePublicationPositionRecording(context PublicationProviderTagContext, releaseFields map[string]json.RawMessage) (publicationPositionRecording, error) {
	var result publicationPositionRecording
	normalized := hasProviderFieldEvidence(context.Release.FieldEvidence, "normalized_tracks")
	if context.Position.ID != uuid.Nil {
		normalized = publicationNormalizedTrack(releaseFields, context.Release.FieldEvidence, context.Position) != nil
	}
	if normalized {
		result.title, _ = acceptedNormalizedTrackTitle(releaseFields["normalized_tracks"], context.Position.Medium, context.Position.Position, context.Position.RecordingProviderKey)
		normalized, normalizedPresent := acceptedNormalizedTrackRecord(releaseFields["normalized_tracks"], context.Position.Medium, context.Position.Position, context.Position.RecordingProviderKey)
		if normalizedPresent && normalized.ArtistCredit != nil {
			var err error
			result.credits, result.creditsPresent, result.creditsUsable, err = decodePublicationCredits(*normalized.ArtistCredit)
			if err != nil {
				return result, err
			}
		}
		result.modern = normalizedPresent && matchingHasEmbeddedRecording(normalized.Recording)
		if result.modern {
			if fields, ok := decodeFrozenRecordingObject(normalized.Recording); ok {
				result.embeddedTitle = jsonString(fields["title"])
				credits, present, usable, decodeErr := decodePublicationCredits(fields["artist-credit"])
				if decodeErr != nil {
					return result, decodeErr
				}
				if present {
					result.embeddedCredits = credits
					result.embeddedCreditsPresent = true
					result.embeddedCreditsUsable = usable
				}
			}
		}
	}
	result.direct = context.RecordingBound && context.Recording != nil &&
		context.Recording.Kind == "recording" &&
		matchingDirectRecordingMarker(context.Recording.FieldEvidence)
	result.identity = result.direct && strings.EqualFold(context.Recording.ProviderKey, context.Position.RecordingProviderKey)
	return result, nil
}

// decodePublicationCredits rejects incomplete lists for tag replacement while
// distinguishing an explicitly empty list from an absent or unresolved one.
func decodePublicationCredits(raw json.RawMessage) ([]FrozenArtistCredit, bool, bool, error) {
	if len(raw) == 0 || strings.TrimSpace(string(raw)) == "null" {
		return nil, false, false, nil
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, false, false, err
	}
	credits, _, err := decodeFrozenCredits(raw)
	if err != nil {
		return nil, false, false, err
	}
	return credits, true, len(credits) == len(entries), nil
}

// BuildPublicationProviderCanonicalTagProjection also returns the notices
// associated with intentionally cleared artist tag groups.
func BuildPublicationProviderCanonicalTagProjection(context PublicationProviderTagContext) (publication.ProviderCanonicalTagProjection, error) {
	projection := publication.ProviderCanonicalTagProjection{Notices: []string{}}
	patch, err := buildPublicationProviderCanonicalTagPatch(context, &projection.Notices)
	if err != nil {
		return publication.ProviderCanonicalTagProjection{}, err
	}
	projection.Tags = patch
	for _, group := range []struct {
		key    string
		notice string
	}{
		{key: "ARTISTS", notice: "recording artist names or MBIDs could not be represented without ambiguity; existing artist tags were cleared"},
		{key: "ALBUMARTISTS", notice: "release artist names or MBIDs could not be represented without ambiguity; existing artist tags were cleared"},
		{key: "ARTISTSORT", notice: "recording artist sort names collide; existing sort tags were cleared"},
		{key: "ALBUMARTISTSORT", notice: "release artist sort names collide; existing sort tags were cleared"},
	} {
		if values, exists := patch[group.key]; exists && len(values) == 0 {
			projection.Notices = append(projection.Notices, group.notice)
		}
	}
	return projection, nil
}

func (context PublicationProviderTagContext) forGenres() PublicationProviderTagContext {
	if context.Recording != nil && !matchingDirectRecordingMarker(context.Recording.FieldEvidence) {
		context.Recording = nil
	}
	return context
}

func resolvePublicationTagGenres(context PublicationProviderTagContext, releaseFields map[string]json.RawMessage) ([]librarymetadata.GenreReference, bool, bool, error) {
	for _, candidate := range []struct {
		owner PublicationProviderTagOwner
		scope librarymetadata.Scope
	}{{context.PositionOwner.Owner, librarymetadata.ScopePosition}, {context.TrackOwner, librarymetadata.ScopeTrack}, {context.RecordingOwner, librarymetadata.ScopeRecording}} {
		genres, explicitEmpty, found, err := manualPublicationGenreOverride(candidate.owner, candidate.scope)
		if err != nil {
			return nil, false, false, err
		}
		if found {
			return genres, explicitEmpty, false, nil
		}
	}

	providerGenres, providerScope, err := acceptedPublicationGenresWithScope(context, releaseFields)
	if err != nil {
		return nil, false, false, err
	}
	if providerScope == librarymetadata.ScopeRecording {
		return providerGenres, false, false, nil
	}
	genres, explicitEmpty, found, err := manualPublicationGenreOverride(context.ReleaseOwner, librarymetadata.ScopeRelease)
	if err != nil {
		return nil, false, false, err
	}
	if found {
		return genres, explicitEmpty, false, nil
	}
	artistScope := providerScope == librarymetadata.ScopeArtist
	return providerGenres, artistScope && len(providerGenres) == 0, artistScope, nil
}

func manualPublicationGenreOverride(owner PublicationProviderTagOwner, scope librarymetadata.Scope) ([]librarymetadata.GenreReference, bool, bool, error) {
	if len(owner.Metadata) == 0 {
		return nil, false, false, nil
	}
	envelope, err := decodeFirstPublicationEnvelopeValue(owner.Metadata, scope)
	if err != nil {
		return nil, false, false, err
	}
	field, exists := envelope.Desired["genre"]
	if !exists || field.Authority != librarymetadata.AuthorityManual || field.State == librarymetadata.StateAbsent {
		return nil, false, false, nil
	}
	if field.State == librarymetadata.StateExplicitEmpty {
		return nil, true, true, nil
	}
	if field.State != librarymetadata.StateValue {
		return nil, false, false, nil
	}
	genres, err := genreReferencesFromField(field)
	if err != nil {
		return nil, false, false, fmt.Errorf("decode manual %s genre override: %w", scope, err)
	}
	if len(genres) == 0 {
		return nil, false, false, nil
	}
	return genres, false, true, nil
}

func acceptedReleaseLabelInfo(raw json.RawMessage) ([]string, []string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil, nil
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, nil, err
	}
	var labels, catalogNumbers []string
	for _, entry := range entries {
		object, err := decodeFrozenObject(entry)
		if err != nil {
			return nil, nil, err
		}
		label, present, err := acceptedProviderObject(object, "label")
		if err != nil {
			return nil, nil, err
		}
		if present {
			name, _, err := acceptedProviderString(label, "name")
			if err != nil {
				return nil, nil, err
			}
			labels = append(labels, name)
		}
		catalog, _, err := acceptedProviderString(object, "catalog-number")
		if err != nil {
			return nil, nil, err
		}
		catalogNumbers = append(catalogNumbers, catalog)
	}
	return labels, catalogNumbers, nil
}

func acceptedPublicationGenresWithScope(context PublicationProviderTagContext, releaseFields map[string]json.RawMessage) ([]librarymetadata.GenreReference, librarymetadata.Scope, error) {
	// A genre list is authoritative only when the provider supplied field-level
	// evidence. The recording must also be explicitly bound to this local edge;
	// otherwise its projection cannot participate in publication.
	var recordingGenres []librarymetadata.GenreReference
	if context.RecordingBound && context.Recording != nil && context.Recording.Kind == "recording" &&
		strings.EqualFold(context.Recording.ProviderKey, context.Position.RecordingProviderKey) {
		recordingEvidence := decodeEvidence(context.Recording.FieldEvidence)
		if hasProviderFieldEvidence(recordingEvidence, "genres") {
			recordingFields, err := decodeFrozenObject(context.Recording.Fields)
			if err != nil {
				return nil, "", err
			}
			genres, err := acceptedProviderGenreReferences(recordingFields["genres"])
			if err != nil {
				return nil, "", err
			}
			recordingGenres = genres
		}
	}
	var releaseGenres []librarymetadata.GenreReference
	if hasProviderFieldEvidence(context.Release.FieldEvidence, "genres") {
		genres, err := acceptedProviderGenreReferences(releaseFields["genres"])
		if err != nil {
			return nil, "", err
		}
		releaseGenres = genres
	}
	resolved, scope := resolvePublicationGenreReferences(recordingGenres, releaseGenres, nil)
	if len(resolved) != 0 {
		return resolved, scope, nil
	}
	// Release artist credits are not a substitute for recording artist credits:
	// MusicBrainz may omit nested recording artist genres for deduplicated artists.
	genres, explicitEmpty, err := acceptedRecordingArtistGenres(context)
	if err != nil {
		return nil, "", err
	}
	if explicitEmpty {
		return []librarymetadata.GenreReference{}, librarymetadata.ScopeArtist, nil
	}
	resolved, scope = resolvePublicationGenreReferences(nil, nil, [][]librarymetadata.GenreReference{genres})
	return resolved, scope, nil
}

func acceptedRecordingArtistGenres(context PublicationProviderTagContext) ([]librarymetadata.GenreReference, bool, error) {
	providerGenres, creditOrder, err := acceptedRecordingArtistGenreMap(context)
	if err != nil {
		return nil, false, err
	}
	return resolvePublicationRecordingArtistGenres(context.GenreArtists, providerGenres, creditOrder)
}

func acceptedRecordingArtistGenreMap(context PublicationProviderTagContext) (map[string][]librarymetadata.GenreReference, []string, error) {
	creditOrder, err := acceptedRecordingArtistKeys(context)
	if err != nil {
		return nil, nil, err
	}
	genresByMBID := make(map[string][]librarymetadata.GenreReference)
	for _, key := range creditOrder {
		artist, ok := findProjectionEntity(context.ArtistEntities, "artist", key)
		if !ok || !hasProviderFieldEvidence(decodeEvidence(artist.FieldEvidence), "genres") {
			continue
		}
		artistFields, decodeErr := decodeFrozenObject(artist.Fields)
		if decodeErr != nil {
			return nil, nil, decodeErr
		}
		genres, decodeErr := acceptedProviderGenreReferences(artistFields["genres"])
		if decodeErr != nil {
			return nil, nil, decodeErr
		}
		genresByMBID[key] = genres
	}
	return genresByMBID, creditOrder, nil
}

func acceptedRecordingArtistKeys(context PublicationProviderTagContext) ([]string, error) {
	var creditOrder []string
	if !context.RecordingBound || context.Recording == nil || context.Recording.Kind != "recording" ||
		!strings.EqualFold(context.Recording.ProviderKey, context.Position.RecordingProviderKey) ||
		!hasProviderFieldEvidence(decodeEvidence(context.Recording.FieldEvidence), "artist-credit") {
		return nil, nil
	}
	recordingFields, err := decodeFrozenObject(context.Recording.Fields)
	if err != nil {
		return nil, err
	}
	credits, _, err := decodeFrozenCredits(recordingFields["artist-credit"])
	if err != nil {
		return nil, err
	}
	seenArtists := make(map[string]struct{}, len(credits))
	for _, credit := range credits {
		mbid, parseErr := uuid.Parse(credit.ArtistProviderKey)
		if parseErr != nil || mbid == uuid.Nil {
			continue
		}
		key := strings.ToLower(mbid.String())
		if _, exists := seenArtists[key]; exists {
			continue
		}
		seenArtists[key] = struct{}{}
		creditOrder = append(creditOrder, key)
	}
	return creditOrder, nil
}

func acceptedProviderGenreReferences(raw json.RawMessage) ([]librarymetadata.GenreReference, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, err
	}
	genres := make([]librarymetadata.GenreReference, 0, len(entries))
	seen := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		object, err := decodeFrozenObject(entry)
		if err != nil {
			return nil, err
		}
		id, hasID, err := acceptedProviderString(object, "id")
		if err != nil {
			return nil, err
		}
		name, hasName, err := acceptedProviderString(object, "name")
		if err != nil {
			return nil, err
		}
		parsedID, parseErr := uuid.Parse(id)
		if !hasID || !hasName || parseErr != nil || parsedID == uuid.Nil || strings.TrimSpace(name) == "" {
			return nil, errors.New("accepted MusicBrainz genre is missing a valid id or name")
		}
		canonicalID := parsedID.String()
		if _, exists := seen[canonicalID]; exists {
			continue
		}
		seen[canonicalID] = struct{}{}
		genres = append(genres, librarymetadata.GenreReference{ID: canonicalID, SourceName: name, Name: librarymetadata.NormalizeGenreName(name)})
	}
	return genres, nil
}

func canonicalProviderMBID(value string) (string, bool) {
	parsed, err := uuid.Parse(value)
	if err != nil || !strings.EqualFold(value, parsed.String()) {
		return "", false
	}
	return parsed.String(), true
}

func acceptedProviderObject(fields map[string]json.RawMessage, key string) (map[string]json.RawMessage, bool, error) {
	raw, exists := fields[key]
	if !exists || len(raw) == 0 || string(raw) == "null" {
		return nil, false, nil
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		return nil, false, err
	}
	if object == nil {
		return nil, false, nil
	}
	return object, true, nil
}

func acceptedProviderString(fields map[string]json.RawMessage, key string) (string, bool, error) {
	raw, exists := fields[key]
	if !exists || len(raw) == 0 || string(raw) == "null" {
		return "", false, nil
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", false, err
	}
	return value, true, nil
}

func acceptedProviderStringList(fields map[string]json.RawMessage, key string) ([]string, bool, error) {
	raw, exists := fields[key]
	if !exists || len(raw) == 0 || string(raw) == "null" {
		return nil, false, nil
	}
	var values []string
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil, false, err
	}
	if values == nil {
		return nil, false, nil
	}
	return values, true, nil
}

func hasProviderFieldEvidence(evidence map[string]catalogdb.FieldEvidence, field string) bool {
	_, ok := evidence[field]
	return ok
}

func canonicalRelationalCredits(source []catalogdb.MatchingReleaseCredit, artists []MatchingProjectionEntity, facts []PublicationProviderTagArtist) ([]librarymetadata.ArtistCredit, error) {
	credits := make([]FrozenArtistCredit, 0, len(source))
	for _, credit := range source {
		credits = append(credits, FrozenArtistCredit{Position: credit.Position, ArtistProviderKey: credit.ArtistProviderKey, Name: credit.Name, JoinPhrase: credit.NameJoinPhrase})
	}
	return canonicalCredits(credits, artists, facts)
}

func canonicalCredits(source []FrozenArtistCredit, artists []MatchingProjectionEntity, facts []PublicationProviderTagArtist) ([]librarymetadata.ArtistCredit, error) {
	credits := make([]librarymetadata.ArtistCredit, 0, len(source))
	for _, credit := range source {
		artistName := credit.ArtistName
		if strings.TrimSpace(artistName) == "" {
			artistName = credit.Name
		}
		localArtist, locallyBound := publicationTagArtistFact(facts, credit.ArtistProviderKey)
		if locallyBound {
			artistName = localArtist.Name
		} else if entity, ok := findProjectionEntity(artists, "artist", credit.ArtistProviderKey); ok && entity != nil && entity.Complete {
			fields, err := decodeFrozenObject(entity.Fields)
			if err == nil && hasProviderFieldEvidence(decodeEvidence(entity.FieldEvidence), "name") {
				if canonical := jsonString(fields["name"]); strings.TrimSpace(canonical) != "" {
					artistName = canonical
				}
			}
		}
		if strings.TrimSpace(artistName) == "" {
			continue
		}
		parsed, ok := canonicalProviderMBID(credit.ArtistProviderKey)
		if !ok {
			continue
		}
		artistMBID := &parsed
		disambiguation, localDisambiguationPresent, decodeErr := localArtistDisambiguation(facts, credit.ArtistProviderKey)
		if decodeErr != nil {
			return nil, decodeErr
		}
		if !localDisambiguationPresent {
			if entity, ok := findProjectionEntity(artists, "artist", credit.ArtistProviderKey); ok && entity != nil && hasProviderFieldEvidence(decodeEvidence(entity.FieldEvidence), "disambiguation") {
				fields, decodeErr := decodeFrozenObject(entity.Fields)
				if decodeErr != nil {
					return nil, decodeErr
				}
				disambiguation, _, decodeErr = acceptedProviderString(fields, "disambiguation")
				if decodeErr != nil {
					return nil, decodeErr
				}
			} else if providerDisambiguation, present, decodeErr := providerArtistMetadataString(facts, credit.ArtistProviderKey, "disambiguation"); decodeErr != nil {
				return nil, decodeErr
			} else if present {
				disambiguation = providerDisambiguation
			}
		}
		creditName := credit.Name
		if strings.TrimSpace(creditName) == "" {
			creditName = artistName
		}
		credits = append(credits, librarymetadata.ArtistCredit{
			ArtistName: artistName, CreditName: creditName, JoinPhrase: credit.JoinPhrase, MBID: artistMBID,
			SortName: localArtistSortName(facts, credit.ArtistProviderKey), Disambiguation: disambiguation,
		})
	}
	return credits, nil
}

func localArtistSortName(facts []PublicationProviderTagArtist, providerKey string) string {
	for _, artist := range facts {
		if !strings.EqualFold(artist.ProviderKey, providerKey) {
			continue
		}
		envelope, err := decodeFirstPublicationEnvelopeValue(artist.Metadata, librarymetadata.ScopeArtist)
		if err != nil {
			return ""
		}
		field, exists := envelope.Desired["sort_name"]
		if !exists || field.State != librarymetadata.StateValue {
			return ""
		}
		name, _ := field.Value.(string)
		return name
	}
	return ""
}

func localArtistDisambiguation(facts []PublicationProviderTagArtist, providerKey string) (string, bool, error) {
	for _, artist := range facts {
		if !strings.EqualFold(artist.ProviderKey, providerKey) {
			continue
		}
		fields, err := decodeFrozenObject(artist.Metadata)
		if err != nil {
			return "", false, fmt.Errorf("decode local artist metadata: %w", err)
		}
		value, present, err := acceptedProviderString(fields, "disambiguation")
		if err != nil {
			return "", false, fmt.Errorf("decode local artist disambiguation: %w", err)
		}
		return value, present, nil
	}
	return "", false, nil
}

func publicationTagArtistFact(facts []PublicationProviderTagArtist, providerKey string) (PublicationProviderTagArtist, bool) {
	for _, artist := range facts {
		if strings.EqualFold(artist.ProviderKey, providerKey) {
			return artist, true
		}
	}
	return PublicationProviderTagArtist{}, false
}

func providerArtistMetadataString(facts []PublicationProviderTagArtist, providerKey, field string) (string, bool, error) {
	for _, artist := range facts {
		if !strings.EqualFold(artist.ProviderKey, providerKey) {
			continue
		}
		fields, err := decodeFrozenObject(artist.ProviderMetadata)
		if err != nil {
			return "", false, err
		}
		return acceptedProviderString(fields, field)
	}
	return "", false, nil
}

type acceptedPublicationMedia struct {
	Format string
	Title  string
	Tracks int
}

func acceptedPublicationMediaAt(fields map[string]json.RawMessage, medium int) (acceptedPublicationMedia, bool, error) {
	raw := fields["media"]
	if len(raw) == 0 || string(raw) == "null" {
		return acceptedPublicationMedia{}, false, nil
	}
	var values []struct {
		Format string            `json:"format"`
		Title  string            `json:"title"`
		Tracks []json.RawMessage `json:"tracks"`
	}
	if err := json.Unmarshal(raw, &values); err != nil {
		return acceptedPublicationMedia{}, false, err
	}
	if medium < 0 || medium >= len(values) {
		return acceptedPublicationMedia{}, false, nil
	}
	return acceptedPublicationMedia{Format: values[medium].Format, Title: values[medium].Title, Tracks: len(values[medium].Tracks)}, true, nil
}

func acceptedPublicationMediaCount(fields map[string]json.RawMessage) (int, bool, error) {
	raw := fields["media"]
	if len(raw) == 0 || string(raw) == "null" {
		return 0, false, nil
	}
	var values []json.RawMessage
	if err := json.Unmarshal(raw, &values); err != nil {
		return 0, false, err
	}
	return len(values), true, nil
}

func publicationProviderPositionIsExact(context PublicationProviderTagContext) bool {
	if context.Position.ID == uuid.Nil {
		return false
	}
	matches := 0
	for _, track := range context.Release.Tracks {
		if track.ID == context.Position.ID && track.Medium == context.Position.Medium &&
			track.Position == context.Position.Position &&
			strings.EqualFold(track.RecordingProviderKey, context.Position.RecordingProviderKey) {
			matches++
		}
	}
	return matches == 1
}

func publicationPositionEvidence(evidence map[string]catalogdb.FieldEvidence, position catalogdb.MatchingReleaseTrack, field string) bool {
	return matchingPositionFieldEvidence(evidence, field, position.Authority, position.FetchOrder)
}

func publicationNormalizedTrack(fields map[string]json.RawMessage, evidence map[string]catalogdb.FieldEvidence, position catalogdb.MatchingReleaseTrack) *ProviderNormalizedTrack {
	if position.ID == uuid.Nil || !publicationPositionEvidence(evidence, position, "normalized_tracks") {
		return nil
	}
	var tracks []ProviderNormalizedTrack
	if json.Unmarshal(fields["normalized_tracks"], &tracks) != nil {
		return nil
	}
	var selected *ProviderNormalizedTrack
	for i := range tracks {
		track := &tracks[i]
		if track.Medium == position.Medium && track.Position == position.Position {
			if selected != nil || track.ID != position.ID || !strings.EqualFold(track.RecordingProviderKey, position.RecordingProviderKey) {
				return nil
			}
			selected = track
		}
	}
	return selected
}

func publicationEmbeddedRecording(fields map[string]json.RawMessage, evidence map[string]catalogdb.FieldEvidence, position catalogdb.MatchingReleaseTrack) map[string]json.RawMessage {
	track := publicationNormalizedTrack(fields, evidence, position)
	if track == nil {
		return nil
	}
	embedded, _ := decodeFrozenRecordingObject(track.TrackRecording)
	if id := jsonString(embedded["id"]); id != "" && !strings.EqualFold(id, position.RecordingProviderKey) {
		return nil
	}
	return embedded
}

func acceptedPublicationTotals(fields map[string]json.RawMessage, evidence map[string]catalogdb.FieldEvidence, position catalogdb.MatchingReleaseTrack) (int, int, bool) {
	if !publicationPositionEvidence(evidence, position, "__tracks") ||
		!publicationPositionEvidence(evidence, position, "normalized_tracks") {
		return 0, 0, false
	}
	var tracks []ProviderNormalizedTrack
	if len(fields["normalized_tracks"]) == 0 || json.Unmarshal(fields["normalized_tracks"], &tracks) != nil {
		return 0, 0, false
	}
	trackTotal := 0
	mediums := make(map[int]struct{})
	matches := 0
	for _, track := range tracks {
		mediums[track.Medium] = struct{}{}
		if track.Medium != position.Medium {
			continue
		}
		trackTotal++
		if track.Position == position.Position {
			if track.ID != position.ID || !strings.EqualFold(track.RecordingProviderKey, position.RecordingProviderKey) {
				return 0, 0, false
			}
			matches++
		}
	}
	if matches != 1 {
		return 0, 0, false
	}
	discTotal := len(mediums)
	if publicationPositionEvidence(evidence, position, "media") {
		if total, present, err := acceptedPublicationMediaCount(fields); err == nil && present && total > 0 {
			discTotal = total
		} else if err != nil {
			return 0, 0, false
		}
	}
	return trackTotal, discTotal, trackTotal > 0 && discTotal > 0
}

func acceptedPublicationNativeReleaseTrackMBID(fields map[string]json.RawMessage, evidence map[string]catalogdb.FieldEvidence, position catalogdb.MatchingReleaseTrack, releaseKey string) (string, bool) {
	if _, ok := canonicalProviderMBID(releaseKey); !ok || position.ID == uuid.Nil {
		return "", false
	}
	for _, name := range []string{"media", "normalized_tracks", "__tracks"} {
		if !publicationPositionEvidence(evidence, position, name) {
			return "", false
		}
	}
	var tracks []ProviderNormalizedTrack
	if len(fields["normalized_tracks"]) == 0 || json.Unmarshal(fields["normalized_tracks"], &tracks) != nil {
		return "", false
	}
	matches := 0
	for _, track := range tracks {
		if track.Medium == position.Medium && track.Position == position.Position &&
			strings.EqualFold(track.RecordingProviderKey, position.RecordingProviderKey) {
			if track.ID != position.ID {
				return "", false
			}
			matches++
		}
	}
	if matches != 1 {
		return "", false
	}
	native, ok := providerMediaTrackMBID(fields["media"], position.Medium, position.Position, position.RecordingProviderKey)
	if !ok {
		return "", false
	}
	if musicbrainz.ReleaseTrackID(releaseKey, native) != position.ID {
		return "", false
	}
	return strings.ToLower(native), true
}

func acceptedMusicBrainzRecordingPublicationFields(fields map[string]json.RawMessage, evidence map[string]catalogdb.FieldEvidence) map[string]librarymetadata.FieldValue {
	accepted := make(map[string]json.RawMessage, 2)
	if hasProviderFieldEvidence(evidence, "isrcs") {
		accepted["isrcs"] = fields["isrcs"]
	}
	if hasProviderFieldEvidence(evidence, "relations") {
		accepted["relations"] = fields["relations"]
	}
	if len(accepted) == 0 {
		return nil
	}
	return musicBrainzRecordingPublicationFields(accepted)
}

func publicationProviderRecordingFields(context PublicationProviderTagContext, releaseFields map[string]json.RawMessage, positionRecording publicationPositionRecording) map[string]librarymetadata.FieldValue {
	result := make(map[string]librarymetadata.FieldValue)
	_, validRecordingKey := canonicalProviderMBID(context.Position.RecordingProviderKey)
	if context.RecordingBound && positionRecording.identity && validRecordingKey &&
		context.Recording != nil && context.Recording.Kind == "recording" &&
		strings.EqualFold(context.Recording.ProviderKey, context.Position.RecordingProviderKey) {
		if fields, err := decodeFrozenObject(context.Recording.Fields); err == nil {
			for name, value := range acceptedMusicBrainzRecordingPublicationFields(fields, decodeEvidence(context.Recording.FieldEvidence)) {
				result[name] = value
			}
		}
	}
	// The exact release position's embedded recording is position-scoped
	// evidence only. It fills fields that a direct recording observation did not
	// supply and is never treated as provider-wide recording authority.
	if fields := publicationEmbeddedRecording(releaseFields, context.Release.FieldEvidence, context.Position); fields != nil {
		for name, value := range musicBrainzRecordingPublicationFields(fields) {
			if _, exists := result[name]; !exists {
				result[name] = value
			}
		}
	}
	if len(result) != 0 {
		return result
	}
	return nil
}
