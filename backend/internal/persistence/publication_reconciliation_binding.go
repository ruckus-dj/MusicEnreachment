package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

const publicationBindingChangeScope = "binding_change"

type publicationBindingChangeFacts struct {
	Position      publicationBindingPosition
	Credits       map[librarymetadata.Scope]*librarymetadata.ResolvedArtistCredits
	ArtistOwners  []publicationBindingArtist
	EffectiveKey  *librarymetadata.ResolvedField
	PositionTitle *FirstPublicationPositionTitle
	LocalGenres   *firstPublicationLinkedProviderGenres
}

type publicationBindingPosition struct {
	ReleaseTitle     string
	TrackTitle       string
	RecordingTitle   string
	ReleaseArtistID  *uuid.UUID
	PositionArtistID *uuid.UUID
	Medium           int
	Position         int
	DisplayedNumber  string
}

type publicationBindingArtist struct {
	ID               uuid.UUID
	Name             string
	Metadata         json.RawMessage
	MetadataRevision int64
	ProviderID       *uuid.UUID
	ProviderArtistID *uuid.UUID
	ProviderKey      *string
	ProviderMetadata json.RawMessage
	Method           *string
	DecisionOrigin   *string
}

// Observe effective local metadata using the same authority rules as the
// library. A missing provider link or projection is a fact, not a blocker.
// This does not resolve a source, plan a file, or perform a provider lookup.
func readPublicationBindingChangeFacts(
	ctx context.Context,
	tx bun.Tx,
	positionID uuid.UUID,
	selector reconciliationPosition,
) (*publicationBindingChangeFacts, error) {
	facts := &publicationBindingChangeFacts{
		Credits: make(map[librarymetadata.Scope]*librarymetadata.ResolvedArtistCredits),
	}
	err := tx.NewRaw(`SELECT release.title AS release_title,track.title AS track_title,
		COALESCE(recording.title,'') AS recording_title,
		release.primary_artist_id AS release_artist_id,
		position.primary_artist_id AS position_artist_id,position.medium,position.position,position.displayed_number
		FROM release_track position
		JOIN local_release release ON release.id=position.release_id
		JOIN local_track track ON track.id=position.track_id
		LEFT JOIN local_recording recording ON recording.id=position.recording_id
		WHERE position.id=?`, positionID).Scan(ctx, &facts.Position)
	if err != nil {
		return nil, err
	}

	artistIDs := make(map[string]struct{})
	for _, id := range []*uuid.UUID{facts.Position.ReleaseArtistID, facts.Position.PositionArtistID} {
		if id != nil {
			artistIDs[id.String()] = struct{}{}
		}
	}
	var metadata FirstPublicationMetadata
	var recordingID uuid.UUID
	if selector.RecordingID != nil {
		recordingID = *selector.RecordingID
	}
	for _, owner := range []struct {
		scope librarymetadata.Scope
		id    uuid.UUID
		meta  *LibraryMetadata
	}{
		{librarymetadata.ScopeRelease, selector.ReleaseID, &metadata.Release},
		{librarymetadata.ScopePosition, positionID, &metadata.Position},
		{librarymetadata.ScopeTrack, selector.TrackID, &metadata.Track},
		{librarymetadata.ScopeRecording, recordingID, &metadata.Recording},
	} {
		if owner.id == uuid.Nil {
			continue
		}
		*owner.meta, err = readMetadata(ctx, tx, owner.scope, selector.ReleaseID, owner.id)
		if err != nil {
			return nil, err
		}
		baseline, resolved, err := readArtistCreditDisplay(ctx, tx, owner.scope, selector.ReleaseID, owner.id, owner.meta.Envelope)
		if err != nil {
			return nil, fmt.Errorf("resolve %s artist credits: %w", owner.scope, err)
		}
		facts.Credits[owner.scope] = resolved
		for _, credit := range baseline {
			artistIDs[credit.ArtistID] = struct{}{}
		}
		if resolved != nil {
			for _, credit := range resolved.Credits {
				artistIDs[credit.ArtistID] = struct{}{}
			}
		}
	}
	trackMetadata, err := readLocalOwnerMetadata(ctx, tx, "local_track", selector.TrackID)
	if err != nil {
		return nil, err
	}
	facts.PositionTitle = resolveFirstPublicationPositionTitle(
		metadata, trackMetadata, facts.Position.TrackTitle, facts.Position.RecordingTitle,
	)
	facts.EffectiveKey, err = readEffectiveKey(ctx, tx, librarymetadata.ScopePosition, selector.ReleaseID, positionID, metadata.Position.Envelope)
	if err != nil {
		return nil, err
	}
	facts.LocalGenres, err = readFirstPublicationLocalProviderGenres(ctx, tx, selector.ReleaseID, positionID)
	if err != nil {
		return nil, err
	}
	providerID, providerKeys, err := readPublicationBindingProviderArtistKeys(ctx, tx, selector)
	if err != nil {
		return nil, err
	}

	if len(artistIDs)+len(providerKeys) != 0 {
		ids := make([]string, 0, len(artistIDs))
		for id := range artistIDs {
			ids = append(ids, id)
		}
		err := tx.NewRaw(`SELECT artist.id,artist.name,artist.metadata,artist.metadata_revision,
			link.provider_id,link.provider_artist_id,linked.provider_key,linked.metadata AS provider_metadata,
			link.method,link.decision_origin
			FROM local_artist artist
			LEFT JOIN provider_local_artist link ON link.local_artist_id=artist.id
			LEFT JOIN provider_artist linked ON linked.provider_id=link.provider_id AND linked.id=link.provider_artist_id
			WHERE artist.id IN (?) OR (linked.provider_id=? AND (linked.provider_key IN (?) OR EXISTS (
				SELECT 1 FROM musicbrainz_accepted_alias alias
				WHERE alias.provider_id=linked.provider_id AND alias.entity_kind='artist'
					AND alias.target_mbid::text=linked.provider_key AND alias.old_mbid::text IN (?))))
			ORDER BY artist.id,link.provider_id,link.provider_artist_id`,
			bun.List(ids), providerID, bun.List(providerKeys), bun.List(providerKeys)).Scan(ctx, &facts.ArtistOwners)
		if err != nil {
			return nil, err
		}
	}
	return facts, nil
}

// Artists may appear only in accepted provider credits; in that case they
// do not appear in the local credit tables before their first binding.
func readPublicationBindingProviderArtistKeys(
	ctx context.Context,
	tx bun.Tx,
	selector reconciliationPosition,
) (uuid.UUID, []string, error) {
	source, found, err := CatalogMusicBrainzSource(ctx, tx)
	if err != nil || !found {
		return uuid.Nil, nil, err
	}
	selectedSource := ProviderSource{
		ID: source.ID, ProviderID: source.ProviderID, Endpoint: source.Endpoint, ConfigurationIdentity: source.ConfigurationIdentity,
	}
	var release catalogdb.MatchingRelease
	var track catalogdb.MatchingReleaseTrack
	recordings := make([]MatchingProjectionEntity, 0, 2)
	var releaseKey, trackKey string
	err = tx.NewRaw(`SELECT release.provider_key,COALESCE(track_binding.provider_track_id::text,'')
		FROM provider_local_release release_binding
		JOIN provider_release release ON (release.provider_id,release.id)=(release_binding.provider_id,release_binding.provider_release_id)
		LEFT JOIN provider_local_track track_binding ON track_binding.provider_id=release_binding.provider_id AND track_binding.local_track_id=?
		WHERE release_binding.provider_id=? AND release_binding.local_release_id=?`,
		selector.TrackID, source.ProviderID, selector.ReleaseID).Scan(ctx, &releaseKey, &trackKey)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return uuid.Nil, nil, err
	}
	if releaseKey != "" {
		projection, err := readPublicationProviderProjection(ctx, tx, selectedSource, releaseKey, trackKey)
		if err != nil {
			return uuid.Nil, nil, err
		}
		if len(projection.Releases) == 1 {
			release = projection.Releases[0]
			for _, candidate := range release.Tracks {
				if candidate.ID.String() == trackKey {
					track = candidate
					break
				}
			}
		}
		for _, entity := range projection.ProjectionEntities {
			if entity.Kind == "recording" {
				recordings = append(recordings, entity)
			}
		}
	}
	if selector.RecordingID != nil {
		var key string
		err := tx.NewRaw(`SELECT recording.provider_key FROM provider_local_recording binding
			JOIN provider_recording recording ON (recording.provider_id,recording.id)=(binding.provider_id,binding.provider_recording_id)
			WHERE binding.provider_id=? AND binding.local_recording_id=?`,
			source.ProviderID, *selector.RecordingID).Scan(ctx, &key)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return uuid.Nil, nil, err
		}
		if key != "" && key != track.RecordingProviderKey {
			if err := readPublicationProjectionEntities(ctx, tx, selectedSource, "recording", []string{key}, &recordings); err != nil {
				return uuid.Nil, nil, err
			}
		}
	}
	return source.ProviderID, publicationProjectionArtistKeys(release, track, recordings), nil
}
