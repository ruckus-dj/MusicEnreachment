package persistence

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/uptrace/bun"
)

func readCurrentArtistMaterializations(ctx context.Context, tx bun.Tx, input *CurrentArtistCalculationInput) error {
	projection := &input.Projection
	artistKeys := make(map[string]bool)
	addArtists := func(raw json.RawMessage) {
		credits, _, err := decodeFrozenCredits(raw)
		if err == nil {
			for _, credit := range credits {
				artistKeys[credit.ArtistProviderKey] = true
			}
		}
	}
	for _, release := range projection.Releases {
		fields, _ := matchingRawObject(release.Fields)
		addArtists(fields["artist-credit"])
		for _, credit := range release.Credits {
			artistKeys[credit.ArtistProviderKey] = true
		}
		for _, track := range matchingNormalizedTracks(release.Fields) {
			if track.ArtistCredit != nil {
				addArtists(*track.ArtistCredit)
			}
			embedded, _ := matchingRawObject(track.Recording)
			addArtists(embedded["artist-credit"])
		}
	}
	recordingKeys := make([]string, 0)
	entities := make([]MatchingProjectionEntity, 0, len(projection.ProjectionEntities))
	for _, entity := range projection.ProjectionEntities {
		if entity.Kind == "recording" {
			entities = append(entities, entity)
			recordingKeys = append(recordingKeys, entity.ProviderKey)
			fields, _ := matchingRawObject(entity.Fields)
			addArtists(fields["artist-credit"])
		}
	}
	input.artistKeys = artistKeys
	source := projection.Source
	if len(artistKeys) > 0 {
		var artists []MatchingProjectionEntity
		if err := tx.NewRaw(`SELECT entity_kind AS kind, provider_key, name, fields, field_evidence, complete
			FROM provider_source_entity WHERE provider_source_id=? AND provider_id=? AND entity_kind='artist'
			AND provider_key IN (?) ORDER BY provider_key`,
			source.ID, source.ProviderID, bun.List(mapKeys(artistKeys))).Scan(ctx, &artists); err != nil {
			return fmt.Errorf("read current artist materialization credits: %w", err)
		}
		entities = append(entities, artists...)
	}
	materializationSource := *projection
	materializationSource.ProjectionEntities = entities

	input.RecordingIDs = make(map[string]uuid.UUID, len(recordingKeys))
	if len(recordingKeys) > 0 {
		var recordings []struct {
			ID          uuid.UUID
			ProviderKey string
		}
		if err := tx.NewRaw(`SELECT id, provider_key FROM provider_recording WHERE provider_id=? AND provider_key IN (?)`,
			source.ProviderID, bun.List(recordingKeys)).Scan(ctx, &recordings); err != nil {
			return fmt.Errorf("read current artist recording identities: %w", err)
		}
		if len(recordings) != len(recordingKeys) {
			return ErrMatchingCanonicalGraphUnavailable
		}
		for _, recording := range recordings {
			input.RecordingIDs[recording.ProviderKey] = recording.ID
		}
	}
	input.Materializations = make([]FrozenMaterialization, 0, len(projection.Releases))
	for _, release := range projection.Releases {
		assignments := make([]FrozenTrackAssignment, 0, len(release.Tracks))
		for _, track := range release.Tracks {
			assignments = append(assignments, FrozenTrackAssignment{
				ProviderTrackID: track.ID, ProviderReleaseID: release.ID, ReleaseKey: release.ProviderKey,
				RecordingKey: track.RecordingProviderKey, Medium: track.Medium, Position: track.Position,
			})
		}
		materialization, err := acceptedProjectionToMaterialization(materializationSource, release.ProviderKey, assignments)
		if err != nil {
			return fmt.Errorf("project current artist materialization: %w", err)
		}
		input.Materializations = append(input.Materializations, materialization)
	}
	return nil
}

type currentArtistCreditValue struct {
	Position   int
	Key        string
	Name       string
	ArtistName string
	SortName   string
	JoinPhrase string
}

func currentArtistCreditValues(credits []FrozenArtistCredit) []currentArtistCreditValue {
	if credits == nil {
		return nil
	}
	result := make([]currentArtistCreditValue, 0, len(credits))
	for _, credit := range credits {
		result = append(result, currentArtistCreditValue{
			Position: credit.Position, Key: credit.ArtistProviderKey, Name: credit.Name, ArtistName: credit.ArtistName,
			SortName: credit.ArtistSortName, JoinPhrase: credit.JoinPhrase,
		})
	}
	return result
}

// ConfirmedEmpty verifies the explicit shortlist and the graph sealed by
// readCurrentArtistCalculationGraph when there were no releases to hydrate.
func (w CurrentArtistInputV1) ConfirmedEmpty() bool {
	if w.ReleaseIDs == nil || len(w.ReleaseIDs) != 0 || w.ActiveGroupRevision == "" || !validSHA256(w.TargetSHA256) {
		return false
	}
	digest, err := currentArtistGraphDigest(CurrentArtistCalculationInput{})
	return err == nil && w.EffectiveGraphSHA256 == digest
}

// Keep this projection aligned with BuildLayoutMatchingInputs and the typed
// materialization facts above. In particular a recording title is materialized
// even when a position-owned title masks it for scoring. Conversely, a
// recording duration masked by a position-owned duration is not consumed.
func currentArtistGraphDigest(input CurrentArtistCalculationInput) (string, error) {
	type trackValue struct {
		ID, RecordingID      uuid.UUID
		RecordingKey         string
		Medium, Position     int
		DisplayedNumber      string
		ScoreTitle           string
		ScoreArtists         []string
		ScoreCredits         []domain.ArtistCredit
		ScoreLengthMS        *int64
		ScoreReleaseLengthMS *int64
		LengthMS             *int64
		MediumTitle          string
		MediumFormat         string
		RecordingTitle       string
		RecordingCredits     []currentArtistCreditValue
		Title                string
		Credits              []currentArtistCreditValue
		TrackCreditOverride  bool
	}
	type releaseScoringFields struct {
		Date   string
		Media  []struct{ Position *int }
		Tracks []struct {
			Medium, Position int
			RecordingKey     string `json:"recording_provider_key"`
			Number           *int   `json:"musicbrainz_position"`
		} `json:"normalized_tracks"`
	}
	type releaseValue struct {
		ID       uuid.UUID
		Key      string
		Title    string
		Complete bool
		Scoring  releaseScoringFields
		Artists  []string
		Credits  []currentArtistCreditValue
		Tracks   []trackValue
	}
	releases := make([]releaseValue, 0, len(input.Projection.Releases))
	for i, release := range input.Projection.Releases {
		materialization := input.Materializations[i]
		value := releaseValue{
			ID: release.ID, Key: release.ProviderKey, Title: release.FullTitle(), Complete: release.Complete,
			Credits: currentArtistCreditValues(materialization.Release.Credits),
			Tracks:  make([]trackValue, 0, len(release.Tracks)),
		}
		if len(release.Fields) != 0 {
			if err := json.Unmarshal(release.Fields, &value.Scoring); err != nil {
				return "", fmt.Errorf("read release scoring fields: %w", err)
			}
		}
		for _, credit := range release.Credits {
			value.Artists = append(value.Artists, credit.Name)
		}
		for j, track := range release.Tracks {
			position := materialization.Tracks[j]
			title, artists, length := track.TrackTitle, track.RecordingArtists, track.TrackLengthMS
			if title == "" {
				title = track.RecordingTitle
			}
			if track.TrackArtists != nil && *track.TrackArtists != nil {
				artists = *track.TrackArtists
			}
			if length == nil {
				length = track.RecordingLengthMS
			}
			value.Tracks = append(value.Tracks, trackValue{
				ID: track.ID, RecordingID: input.RecordingIDs[track.RecordingProviderKey], RecordingKey: track.RecordingProviderKey,
				Medium: track.Medium, Position: track.Position, DisplayedNumber: position.DisplayedNumber,
				ScoreTitle: title, ScoreArtists: artists, ScoreCredits: track.ScoringCredits, ScoreLengthMS: length, ScoreReleaseLengthMS: track.ReleaseLengthMS,
				LengthMS: position.TrackLengthMS, MediumTitle: position.MediumTitle, MediumFormat: position.MediumFormat,
				RecordingTitle: position.RecordingTitle, RecordingCredits: currentArtistCreditValues(position.RecordingCredits),
				Title: position.Title, Credits: currentArtistCreditValues(position.Credits), TrackCreditOverride: position.TrackCreditOverride,
			})
		}
		releases = append(releases, value)
	}
	return digestCurrentArtistValues("melo:matching:artist-current:graph:v2", releases)
}
