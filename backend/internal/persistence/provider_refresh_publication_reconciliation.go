package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	appsettings "github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/uptrace/bun"
)

const providerRefreshReconciliationScope = "provider_refresh"

// requestProviderRefreshPublicationReconciliation projects only this accepted
// source graph through existing MusicBrainz/local bindings to current outputs.
func requestProviderRefreshPublicationReconciliation(ctx context.Context, tx bun.Tx, ticket ProviderRefreshTicket, accepted acceptedProviderSourceChanges) error {
	epoch, positions, err := providerRefreshCurrentPositions(ctx, tx, ticket, accepted)
	if err != nil || len(positions) == 0 {
		return err
	}
	return requestPublicationReconciliationWith(ctx, tx, epoch, positions, []string{providerRefreshReconciliationScope})
}

type musicBrainzPublicationBefore struct {
	context    *PublicationProviderTagContext
	base       map[string]string
	protected  []string
	tags       map[string][]string
	pathTokens map[string]string
	observed   map[string][]string
	unsettled  bool
	extension  string
}

type musicBrainzPublicationCapture struct {
	epoch     uuid.UUID
	root      ProviderSourceEntity
	template  string
	positions map[uuid.UUID]musicBrainzPublicationBefore
}

// Capture only positions reached by the existing CURRENT router before changing
// the source graph. The output gate and source lock are already held by caller.
func captureMusicBrainzPublicationBefore(ctx context.Context, tx bun.Tx, ticket ProviderRefreshTicket, source ProviderSource, root ProviderSourceEntity) (*musicBrainzPublicationCapture, error) {
	keys := acceptedProviderSourceChanges{}
	switch root.Kind {
	case "release":
		keys.ReleaseKeys = map[string]struct{}{root.ProviderKey: {}}
	case "recording":
		keys.RecordingKeys = map[string]struct{}{root.ProviderKey: {}}
	case "artist":
		keys.ArtistKeys = map[string]struct{}{root.ProviderKey: {}}
	default:
		return nil, nil
	}
	epoch, positions, err := providerRefreshCurrentPositions(ctx, tx, ticket, keys)
	if err != nil {
		return nil, err
	}
	capture := &musicBrainzPublicationCapture{epoch: epoch, root: root, positions: make(map[uuid.UUID]musicBrainzPublicationBefore)}
	if len(positions) == 0 {
		return capture, nil
	}
	err = tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name=?`,
		appsettings.PublicationPathTemplateKey).Scan(ctx, &capture.template)
	if errors.Is(err, sql.ErrNoRows) {
		capture.template = *appsettings.DefaultRuntimeSettingsExpected().PublicationPathTemplate
	} else if err != nil {
		return nil, err
	}
	for _, position := range positions {
		var releaseID uuid.UUID
		var audioRaw, metadataRaw []byte
		var unsettled bool
		var currentPath string
		err := tx.NewRaw(`SELECT position.release_id,publication.actual_audio,publication.actual_metadata,publication.relative_path,
			EXISTS (SELECT 1 FROM track_publication_attempt a WHERE a.position_id=position.id)
			FROM release_track position JOIN track_publication publication ON publication.position_id=position.id
			WHERE position.id=? AND publication.epoch=?`, position, epoch).Scan(ctx, &releaseID, &audioRaw, &metadataRaw, &currentPath, &unsettled)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var audio PublicationCurrentAudio
		var observed PublicationCommitMetadata
		if decodeStrictJSON(audioRaw, &audio) != nil || strictMetadata(metadataRaw, &observed) != nil {
			continue
		}
		var provider *PublicationProviderTagContext
		var pending bool
		err = readPublicationProviderTagContextForPositionTxWithAvailability(ctx, tx, releaseID, position, source.Endpoint, ticket.ConfigurationIdentity, false, &provider, &pending)
		if pending || errors.Is(err, ErrPublicationAdmissionConflict) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if provider == nil {
			continue
		}
		provider.OutputContainer = audio.Facts.Container
		protection, err := BuildPublicationProviderTagProtection(provider)
		if err != nil {
			return nil, err
		}
		projection, err := BuildMusicBrainzRefreshTagProjection(*provider)
		if err != nil {
			return nil, err
		}
		var first *LibraryFirstPublicationContext
		if err := readLibraryFirstPublicationContextTx(ctx, tx, releaseID, position, &first); err != nil {
			return nil, err
		}
		capture.positions[position] = musicBrainzPublicationBefore{
			context: provider, base: first.TemplateTokens, protected: protection.Keys,
			tags: projection.Tags, observed: observed.Tags, unsettled: unsettled,
			extension:  strings.TrimPrefix(path.Ext(currentPath), "."),
			pathTokens: BuildMusicBrainzPublicationPathTokens(provider, first.TemplateTokens, protection.Keys),
		}
	}
	return capture, nil
}

func finishMusicBrainzPublicationCapture(ctx context.Context, tx bun.Tx, ticket ProviderRefreshTicket, source ProviderSource, accepted acceptedProviderSourceChanges, capture *musicBrainzPublicationCapture) error {
	var changed bool
	switch capture.root.Kind {
	case "release":
		_, changed = accepted.ReleaseKeys[capture.root.ProviderKey]
		if _, ok := accepted.TracksReleaseKeys[capture.root.ProviderKey]; ok {
			changed = true
		}
	case "recording":
		_, changed = accepted.RecordingKeys[capture.root.ProviderKey]
	case "artist":
		_, changed = accepted.ArtistKeys[capture.root.ProviderKey]
	}
	if !changed {
		return nil
	}
	positions := make([]uuid.UUID, 0, len(capture.positions))
	for position := range capture.positions {
		positions = append(positions, position)
	}
	sort.Slice(positions, func(i, j int) bool { return positions[i].String() < positions[j].String() })
	for _, position := range positions {
		before := capture.positions[position]
		var stillBound bool
		if err := tx.NewRaw(`SELECT EXISTS (
			SELECT 1 FROM provider_source_release_track source_track
			JOIN provider_local_track binding ON binding.provider_id=source_track.provider_id AND binding.provider_track_id=source_track.track_id
			JOIN release_track position ON position.track_id=binding.local_track_id
			WHERE source_track.provider_source_id=? AND source_track.track_id=? AND source_track.present=true AND position.id=?)`,
			ticket.ProviderSourceID, before.context.Position.ID, position).Scan(ctx, &stillBound); err != nil {
			return err
		}
		if !stillBound {
			continue
		}
		var after *PublicationProviderTagContext
		var pending bool
		err := readPublicationProviderTagContextTxWithAvailability(ctx, tx, before.context.ReleaseOwner.ID, position,
			source.Endpoint, ticket.ConfigurationIdentity, before.context.Release.ProviderKey, before.context.Position.ID.String(), false, &after, &pending)
		if pending || errors.Is(err, ErrPublicationAdmissionConflict) {
			continue
		}
		if err != nil {
			return err
		}
		if after == nil {
			continue
		}
		after.OutputContainer = before.context.OutputContainer
		after.ReleaseOwner = before.context.ReleaseOwner
		after.PositionOwner = before.context.PositionOwner
		after.TrackOwner = before.context.TrackOwner
		after.RecordingOwner = before.context.RecordingOwner
		after.RecordingBound = before.context.RecordingBound
		after.ArtistFacts = before.context.ArtistFacts
		after.GenreArtists = before.context.GenreArtists
		projection, err := BuildMusicBrainzRefreshTagProjection(*after)
		if err != nil {
			return err
		}
		afterPath := BuildMusicBrainzPublicationPathTokens(after, before.base, before.protected)
		delta := PublicationMusicBrainzDelta{
			ProviderSourceID: ticket.ProviderSourceID, Endpoint: source.Endpoint, ConfigurationIdentity: ticket.ConfigurationIdentity,
			ReleaseKey: before.context.Release.ProviderKey, TrackKey: before.context.Position.ID.String(),
			BeforeTags: map[string][]string{}, AfterTags: map[string][]string{},
			BeforePathTokens: map[string]string{}, AfterPathTokens: map[string]string{},
		}
		protected := make(map[string]bool, len(before.protected))
		for _, key := range before.protected {
			protected[key] = true
		}
		for key, value := range projection.Tags {
			old, present := before.tags[key]
			if protected[key] || (present && reflect.DeepEqual(old, value)) {
				continue
			}
			if present {
				delta.BeforeTags[key] = old
			}
			delta.AfterTags[key] = value
		}
		if !reflect.DeepEqual(before.pathTokens, afterPath) {
			oldPath, oldErr := publication.RenderPathFromTokens(capture.template, before.extension, before.pathTokens)
			newPath, newErr := publication.RenderPathFromTokens(capture.template, before.extension, afterPath)
			if oldErr == nil && newErr == nil && !slices.Equal(oldPath, newPath) {
				delta.PathTemplate = capture.template
				for key, value := range afterPath {
					if before.pathTokens[key] != value {
						delta.BeforePathTokens[key], delta.AfterPathTokens[key] = before.pathTokens[key], value
					}
				}
				for key, value := range before.pathTokens {
					if _, present := afterPath[key]; !present && value != "" {
						delta.BeforePathTokens[key], delta.AfterPathTokens[key] = value, ""
					}
				}
			}
		}
		if len(delta.AfterTags)+len(delta.AfterPathTokens) == 0 {
			continue
		}
		if err := writeMusicBrainzPublicationDelta(ctx, tx, capture.epoch, position, delta, before.observed, before.unsettled); err != nil {
			return err
		}
	}
	return nil
}

func publicationDeltaTagsEqual(left, right []string) bool {
	return len(left) == 0 && len(right) == 0 || reflect.DeepEqual(left, right)
}

func writeMusicBrainzPublicationDelta(ctx context.Context, tx bun.Tx, epoch, position uuid.UUID, delta PublicationMusicBrainzDelta, observed map[string][]string, unsettled bool) error {
	// Lock an existing request before its dirty scopes, matching admission and
	// acknowledgement. Don't create a request merely to compare a candidate.
	var generation int64
	if err := tx.NewRaw(`SELECT requested_generation FROM publication_reconciliation_request
		WHERE output_epoch=? AND position_id=? FOR UPDATE`, epoch, position).Scan(ctx, &generation); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var oldRaw []byte
	err := tx.NewRaw(`SELECT provider_delta FROM publication_reconciliation_dirty_scope
		WHERE output_epoch=? AND position_id=? AND scope=? FOR UPDATE`, epoch, position, musicbrainzMetadataReconciliationScope).Scan(ctx, &oldRaw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if len(oldRaw) != 0 {
		var old PublicationMusicBrainzDelta
		if err := json.Unmarshal(oldRaw, &old); err != nil {
			return err
		}
		if old.ProviderSourceID == delta.ProviderSourceID && old.Endpoint == delta.Endpoint &&
			old.ConfigurationIdentity == delta.ConfigurationIdentity && old.ReleaseKey == delta.ReleaseKey && old.TrackKey == delta.TrackKey {
			if old.BeforeTags == nil {
				old.BeforeTags = map[string][]string{}
			}
			if old.AfterTags == nil {
				old.AfterTags = map[string][]string{}
			}
			if old.BeforePathTokens == nil {
				old.BeforePathTokens = map[string]string{}
			}
			if old.AfterPathTokens == nil {
				old.AfterPathTokens = map[string]string{}
			}
			if delta.PathTemplate != "" && old.PathTemplate != delta.PathTemplate {
				clear(old.BeforePathTokens)
				clear(old.AfterPathTokens)
				old.PathTemplate = delta.PathTemplate
			}
			for key, after := range delta.AfterTags {
				if _, exists := old.AfterTags[key]; !exists {
					if before, ok := delta.BeforeTags[key]; ok {
						old.BeforeTags[key] = before
					}
				}
				old.AfterTags[key] = after
			}
			for key, after := range delta.AfterPathTokens {
				if _, exists := old.AfterPathTokens[key]; !exists {
					old.BeforePathTokens[key] = delta.BeforePathTokens[key]
				}
				old.AfterPathTokens[key] = after
			}
			delta = old
		}
	}
	if !unsettled {
		for key, after := range delta.AfterTags {
			if publicationDeltaTagsEqual(observed[key], after) {
				delete(delta.BeforeTags, key)
				delete(delta.AfterTags, key)
			}
		}
	}
	for key, after := range delta.AfterPathTokens {
		if delta.BeforePathTokens[key] == after {
			delete(delta.BeforePathTokens, key)
			delete(delta.AfterPathTokens, key)
		}
	}
	if len(delta.AfterTags)+len(delta.AfterPathTokens) == 0 {
		if len(oldRaw) == 0 {
			return nil
		}
		_, err := tx.NewRaw(`DELETE FROM publication_reconciliation_dirty_scope
			WHERE output_epoch=? AND position_id=? AND scope=?`, epoch, position, musicbrainzMetadataReconciliationScope).Exec(ctx)
		return err
	}
	data, err := json.Marshal(delta)
	if err != nil {
		return err
	}
	if err := requestPublicationReconciliationWith(ctx, tx, epoch, []uuid.UUID{position}, []string{musicbrainzMetadataReconciliationScope}); err != nil {
		return err
	}
	_, err = tx.NewRaw(`UPDATE publication_reconciliation_dirty_scope SET provider_delta=?::jsonb
		WHERE output_epoch=? AND position_id=? AND scope=?`, string(data), epoch, position, musicbrainzMetadataReconciliationScope).Exec(ctx)
	return err
}

func providerRefreshCurrentPositions(ctx context.Context, tx bun.Tx, ticket ProviderRefreshTicket, accepted acceptedProviderSourceChanges) (uuid.UUID, []uuid.UUID, error) {
	releaseKeys := providerChangeKeys(accepted.ReleaseKeys)
	recordingKeys := providerChangeKeys(accepted.RecordingKeys)
	artistKeys := providerChangeKeys(accepted.ArtistKeys)
	trackReleaseKeys := providerChangeKeys(accepted.TracksReleaseKeys)
	if len(releaseKeys)+len(recordingKeys)+len(artistKeys)+len(trackReleaseKeys) == 0 {
		return uuid.Nil, nil, nil
	}

	var epoch uuid.UUID
	if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &epoch); err != nil {
		return uuid.Nil, nil, fmt.Errorf("read current output epoch: %w", err)
	}
	positions := make(map[uuid.UUID]struct{})
	queries := []struct {
		query string
		args  []any
	}{
		{
			query: `SELECT DISTINCT position.id FROM provider_source_entity refreshed
				JOIN provider_release release ON release.provider_id=refreshed.provider_id AND release.provider_key=refreshed.provider_key
				JOIN provider_local_release binding ON binding.provider_id=release.provider_id AND binding.provider_release_id=release.id
				JOIN release_track position ON position.release_id=binding.local_release_id
				JOIN track_publication publication ON publication.position_id=position.id AND publication.epoch=?
				WHERE refreshed.provider_source_id=? AND refreshed.provider_id=? AND refreshed.entity_kind='release' AND refreshed.provider_key IN (?)`,
			args: []any{epoch, ticket.ProviderSourceID, ticket.ProviderID, bun.List(releaseKeys)},
		},
		{
			query: `SELECT DISTINCT position.id FROM provider_source_release_track source_track
				JOIN provider_release_track track ON track.provider_id=source_track.provider_id AND track.id=source_track.track_id
				JOIN provider_local_track binding ON binding.provider_id=track.provider_id AND binding.provider_track_id=track.id
				JOIN release_track position ON position.track_id=binding.local_track_id
				JOIN track_publication publication ON publication.position_id=position.id AND publication.epoch=?
				WHERE source_track.provider_source_id=? AND source_track.provider_id=? AND source_track.release_id IN (
					SELECT id FROM provider_release WHERE provider_id=? AND provider_key IN (?))`,
			args: []any{epoch, ticket.ProviderSourceID, ticket.ProviderID, ticket.ProviderID, bun.List(trackReleaseKeys)},
		},
		{
			query: `SELECT DISTINCT position.id FROM provider_source_entity refreshed
				JOIN provider_recording recording ON recording.provider_id=refreshed.provider_id AND recording.provider_key=refreshed.provider_key
				JOIN provider_local_recording binding ON binding.provider_id=recording.provider_id AND binding.provider_recording_id=recording.id
				JOIN release_track position ON position.recording_id=binding.local_recording_id
				JOIN track_publication publication ON publication.position_id=position.id AND publication.epoch=?
				WHERE refreshed.provider_source_id=? AND refreshed.provider_id=? AND refreshed.entity_kind='recording' AND refreshed.provider_key IN (?)`,
			args: []any{epoch, ticket.ProviderSourceID, ticket.ProviderID, bun.List(recordingKeys)},
		},
		{
			query: `SELECT DISTINCT position.id FROM provider_source_entity refreshed
				JOIN provider_artist artist ON artist.provider_id=refreshed.provider_id AND artist.provider_key=refreshed.provider_key
				JOIN provider_source_release_artist_credit credit ON credit.provider_source_id=refreshed.provider_source_id
					AND credit.provider_id=artist.provider_id AND credit.artist_id=artist.id
			JOIN provider_local_release binding ON binding.provider_id=credit.provider_id AND binding.provider_release_id=credit.release_id
			JOIN release_track position ON position.release_id=binding.local_release_id
			JOIN track_publication publication ON publication.position_id=position.id AND publication.epoch=?
				WHERE refreshed.provider_source_id=? AND refreshed.provider_id=? AND refreshed.entity_kind='artist' AND refreshed.provider_key IN (?)`,
			args: []any{epoch, ticket.ProviderSourceID, ticket.ProviderID, bun.List(artistKeys)},
		},
		{
			query: `SELECT DISTINCT position.id FROM provider_source_entity refreshed
				JOIN provider_recording recording ON recording.provider_id=refreshed.provider_id AND recording.provider_key=refreshed.provider_key
				JOIN provider_local_recording binding ON binding.provider_id=recording.provider_id AND binding.provider_recording_id=recording.id
			JOIN release_track position ON position.recording_id=binding.local_recording_id
			JOIN track_publication publication ON publication.position_id=position.id AND publication.epoch=?
			CROSS JOIN LATERAL jsonb_array_elements(CASE
				WHEN jsonb_typeof(refreshed.fields->'artist-credit')='array' THEN refreshed.fields->'artist-credit'
				ELSE '[]'::jsonb END) credit
			WHERE refreshed.provider_source_id=? AND refreshed.provider_id=? AND refreshed.entity_kind='recording'
				AND jsonb_exists(refreshed.field_evidence,'artist-credit')
				AND lower(credit->'artist'->>'id') IN (?)`,
			args: []any{epoch, ticket.ProviderSourceID, ticket.ProviderID, bun.List(artistKeys)},
		},
		{
			query: `SELECT DISTINCT position.id FROM provider_source_entity refreshed
				JOIN provider_release release ON release.provider_id=refreshed.provider_id AND release.provider_key=refreshed.provider_key
				JOIN provider_local_release binding ON binding.provider_id=release.provider_id AND binding.provider_release_id=release.id
			JOIN release_track position ON position.release_id=binding.local_release_id
			JOIN track_publication publication ON publication.position_id=position.id AND publication.epoch=?
			JOIN provider_local_recording recording_binding ON recording_binding.provider_id=release.provider_id
				AND recording_binding.local_recording_id=position.recording_id
			JOIN provider_recording recording ON recording.provider_id=recording_binding.provider_id
				AND recording.id=recording_binding.provider_recording_id
			CROSS JOIN LATERAL jsonb_array_elements(CASE
				WHEN jsonb_typeof(refreshed.fields->'normalized_tracks')='array' THEN refreshed.fields->'normalized_tracks'
				ELSE '[]'::jsonb END) normalized_track
			CROSS JOIN LATERAL jsonb_array_elements(CASE
				WHEN jsonb_typeof(normalized_track->'artist-credit')='array' THEN normalized_track->'artist-credit'
				ELSE '[]'::jsonb END) credit
			WHERE refreshed.provider_source_id=? AND refreshed.provider_id=? AND refreshed.entity_kind='release'
				AND jsonb_exists(refreshed.field_evidence,'normalized_tracks')
				AND normalized_track->>'medium'=position.medium::text
				AND normalized_track->>'position'=position.position::text
				AND lower(normalized_track->>'recording_provider_key')=recording.provider_key
				AND lower(credit->'artist'->>'id') IN (?)`,
			args: []any{epoch, ticket.ProviderSourceID, ticket.ProviderID, bun.List(artistKeys)},
		},
	}
	inputs := [][]string{releaseKeys, trackReleaseKeys, recordingKeys, artistKeys, artistKeys, artistKeys}
	for i, query := range queries {
		if len(inputs[i]) == 0 {
			continue
		}
		var affected []uuid.UUID
		if err := tx.NewRaw(query.query, query.args...).Scan(ctx, &affected); err != nil {
			return uuid.Nil, nil, fmt.Errorf("derive current positions for refreshed provider graph: %w", err)
		}
		for _, position := range affected {
			positions[position] = struct{}{}
		}
	}
	if len(positions) == 0 {
		return epoch, nil, nil
	}
	positionIDs := make([]uuid.UUID, 0, len(positions))
	for position := range positions {
		positionIDs = append(positionIDs, position)
	}
	sort.Slice(positionIDs, func(i, j int) bool { return positionIDs[i].String() < positionIDs[j].String() })
	return epoch, positionIDs, nil
}

func providerChangeKeys(values map[string]struct{}) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
