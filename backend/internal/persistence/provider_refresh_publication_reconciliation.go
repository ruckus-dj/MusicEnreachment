package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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

// A generic graph refresh grants no audio authority. Only the exact, accepted
// MusicBrainz projection diff below can dirty a publication.
func requestProviderRefreshPublicationReconciliation(context.Context, bun.Tx, ProviderRefreshTicket, acceptedProviderSourceChanges) error {
	return nil
}

type musicBrainzPublicationBefore struct {
	context    *PublicationProviderTagContext
	base       map[string]string
	protected  []string
	tags       map[string][]string
	pathTokens map[string]string
	extension  string
}

type musicBrainzPublicationCapture struct {
	edges     []catalogEdgeObservation
	epoch     uuid.UUID
	root      ProviderSourceEntity
	template  string
	positions map[uuid.UUID]musicBrainzPublicationBefore
}

// Both position-owned credits and the recording embedded at that position
// can be the source of provider-only artist data.
const providerTrackArtistCredits = `(CASE WHEN jsonb_typeof(track->'artist-credit')='array'
	THEN track->'artist-credit' ELSE '[]'::jsonb END ||
	CASE WHEN jsonb_typeof(track->'recording'->'artist-credit')='array'
	THEN track->'recording'->'artist-credit' ELSE '[]'::jsonb END)`

// Include latent positions: FIRST can be invisible in this snapshot. Binding
// writers independently schedule the union of their before/after owners.
func captureMusicBrainzPublicationBefore(ctx context.Context, tx bun.Tx, ticket ProviderRefreshTicket, source ProviderSource, root ProviderSourceEntity) (*musicBrainzPublicationCapture, error) {
	keys := acceptedProviderSourceChanges{}
	switch root.Kind {
	case "release":
		keys.ReleaseKeys = map[string]struct{}{root.ProviderKey: {}}
		keys.TracksReleaseKeys = keys.ReleaseKeys
	case "recording":
		keys.RecordingKeys = map[string]struct{}{root.ProviderKey: {}}
	case "artist":
		keys.ArtistKeys = map[string]struct{}{root.ProviderKey: {}}
	default:
		return nil, nil
	}
	epoch, positions, err := providerRefreshPotentialPublicationPositions(ctx, tx, ticket, keys)
	if err != nil {
		return nil, err
	}
	capture := &musicBrainzPublicationCapture{epoch: epoch, root: root, positions: make(map[uuid.UUID]musicBrainzPublicationBefore)}
	if err := capture.observeBindings(ctx, tx, ticket); err != nil {
		return nil, err
	}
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
		var audioRaw, inputsRaw []byte
		var currentPath string
		err := tx.NewRaw(`SELECT position.release_id,publication.actual_audio,
			COALESCE(publication.relative_path, ''), COALESCE(attempt.current_first_start->'inputs', attempt.frozen_inputs)
			FROM release_track position
			LEFT JOIN track_publication publication ON publication.position_id=position.id AND publication.epoch=?
			LEFT JOIN track_publication_attempt attempt
				ON attempt.position_id=position.id AND attempt.epoch=? AND attempt.expected_generation IS NULL
			WHERE position.id=?`, epoch, epoch, position).Scan(ctx, &releaseID, &audioRaw, &currentPath, &inputsRaw)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var container publication.AudioContainer
		var extension string
		if len(audioRaw) != 0 {
			var audio PublicationCurrentAudio
			if decodeStrictJSON(audioRaw, &audio) != nil {
				continue
			}
			container, extension = audio.Facts.Container, strings.TrimPrefix(path.Ext(currentPath), ".")
		} else if len(inputsRaw) != 0 {
			input, err := DecodePublicationInputs(inputsRaw)
			if err != nil || input.Audio == nil {
				continue
			}
			// A started attempt's output format can differ from both its
			// admission seed and runtime settings. Project for its output.
			plan, err := publication.PlanAudioTransform(input.Format, input.Audio.AudioFacts.AudioSourceFacts())
			if err != nil {
				continue
			}
			container, extension = plan.OutputContainer, plan.Extension
		} else {
			// Compare tokens with a common suffix and no container-specific
			// filtering. Only the eventual CURRENT determines output format.
			extension = "audio"
		}
		choice, err := readMetadataEdition(ctx, tx, releaseID, position)
		if err != nil {
			return nil, err
		}
		if choice.Code != "musicbrainz" {
			continue
		}
		var provider *PublicationProviderTagContext
		var pending bool
		err = readPublicationProviderTagContextForPositionTxWithAvailability(ctx, tx, releaseID, position, source.Endpoint, ticket.ConfigurationIdentity, &provider, &pending)
		if pending || errors.Is(err, ErrPublicationAdmissionConflict) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if provider == nil {
			continue
		}
		provider.OutputContainer = container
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
		base := first.PublicationPathTokens()
		capture.positions[position] = musicBrainzPublicationBefore{
			context: provider, base: base, protected: protection.Keys,
			tags:       projection.Tags,
			extension:  extension,
			pathTokens: BuildMusicBrainzPublicationPathTokens(provider, base, protection.Keys),
		}
	}
	return capture, nil
}

// An uncommitted binding may be absent from the position scan. Compare the
// inverse edges even when that scan was empty, including provider-only credits.
func (capture *musicBrainzPublicationCapture) observeBindings(ctx context.Context, tx bun.Tx, ticket ProviderRefreshTicket) error {
	return tx.NewRaw(`WITH input AS (
		SELECT ?::uuid AS provider_id, ?::uuid AS source_id, ?::text AS kind, ?::text AS key
	), credits AS (
		SELECT e.entity_kind,e.provider_key FROM input i JOIN provider_source_entity e
			ON i.kind='artist' AND e.provider_source_id=i.source_id AND e.entity_kind IN ('recording','release')
		WHERE EXISTS (
			SELECT 1 FROM jsonb_array_elements(CASE WHEN jsonb_typeof(e.fields->'artist-credit')='array'
				THEN e.fields->'artist-credit' ELSE '[]'::jsonb END) credit WHERE lower(credit->'artist'->>'id')=i.key
		) OR EXISTS (
			SELECT 1 FROM jsonb_array_elements(CASE WHEN jsonb_typeof(e.fields->'normalized_tracks')='array'
				THEN e.fields->'normalized_tracks' ELSE '[]'::jsonb END) track
			CROSS JOIN LATERAL jsonb_array_elements(`+providerTrackArtistCredits+`) credit
			WHERE lower(credit->'artist'->>'id')=i.key
		)
		UNION ALL SELECT kind,key FROM input
	), releases AS (
		SELECT r.id FROM input i JOIN provider_release r USING(provider_id)
		JOIN credits c ON c.entity_kind='release' AND c.provider_key=r.provider_key
		UNION SELECT c.release_id FROM input i JOIN provider_artist a
			ON i.kind='artist' AND a.provider_id=i.provider_id AND a.provider_key=i.key
			JOIN provider_source_release_artist_credit c ON c.provider_source_id=i.source_id AND c.artist_id=a.id
	), recordings AS (
		SELECT r.id FROM input i JOIN provider_recording r USING(provider_id)
		JOIN credits c ON c.entity_kind='recording' AND c.provider_key=r.provider_key
	), edges(scope,owner_id) AS (
		SELECT 'provider_release',id FROM releases
		UNION SELECT 'provider_recording',id FROM recordings
		UNION SELECT 'provider_track',id FROM provider_release_track
			WHERE release_id IN (SELECT id FROM releases) OR recording_id IN (SELECT id FROM recordings)
		UNION SELECT 'provider_track',track_id FROM provider_source_release_track
			WHERE provider_source_id=? AND present AND recording_id IN (SELECT id FROM recordings)
	)
	SELECT scope,owner_id,revision FROM edges JOIN catalog_edge_revision USING(scope,owner_id)
	ORDER BY scope,owner_id`, ticket.ProviderID, ticket.ProviderSourceID, capture.root.Kind, capture.root.ProviderKey, ticket.ProviderSourceID).Scan(ctx, &capture.edges)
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
		choice, err := readMetadataEdition(ctx, tx, before.context.ReleaseOwner.ID, position)
		if err != nil {
			return err
		}
		if choice.Code != "musicbrainz" {
			continue
		}
		var after *PublicationProviderTagContext
		var pending bool
		err = readPublicationProviderTagContextTxWithAvailability(ctx, tx, before.context.ReleaseOwner.ID, position,
			source.Endpoint, ticket.ConfigurationIdentity, before.context.Release.ProviderKey, before.context.Position.ID.String(), &after, &pending)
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
		if err := writeMusicBrainzPublicationDelta(ctx, tx, capture.epoch, position, delta); err != nil {
			return err
		}
	}
	return advanceCatalogEdgeRevisions(ctx, tx, capture.edges)
}

func publicationDeltaTagsEqual(left, right []string) bool {
	return len(left) == 0 && len(right) == 0 || reflect.DeepEqual(left, right)
}

func writeMusicBrainzPublicationDelta(ctx context.Context, tx bun.Tx, epoch, position uuid.UUID, delta PublicationMusicBrainzDelta) error {
	// The provider transaction uses repeatable read. Never prune against an
	// absent CURRENT: a first attempt can be committing in another transaction.
	var metadataRaw []byte
	var unsettled bool
	err := tx.NewRaw(`SELECT p.actual_metadata,p.position_id IS NULL OR a.operation_id IS NOT NULL
		FROM release_track position
		LEFT JOIN track_publication p ON p.epoch=? AND p.position_id=position.id
		LEFT JOIN track_publication_attempt a ON a.epoch=? AND a.position_id=position.id
		WHERE position.id=?`,
		epoch, epoch, position).Scan(ctx, &metadataRaw, &unsettled)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read publication state for MusicBrainz reconciliation: %w", err)
	}
	var observed PublicationCommitMetadata
	if len(metadataRaw) != 0 && strictMetadata(metadataRaw, &observed) != nil {
		return nil
	}
	var oldRaw []byte
	var oldGeneration int64
	err = tx.NewRaw(`SELECT provider_delta,generation FROM publication_reconciliation_dirty_scope
		WHERE output_epoch=? AND position_id=? AND scope=?`, epoch, position, musicbrainzMetadataReconciliationScope).Scan(ctx, &oldRaw, &oldGeneration)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if len(oldRaw) != 0 {
		var old PublicationMusicBrainzDelta
		if err := json.Unmarshal(oldRaw, &old); err != nil {
			return err
		}
		if sameMusicBrainzDeltaAuthority(old, delta.ProviderSourceID, delta.Endpoint, delta.ConfigurationIdentity, delta.ReleaseKey, delta.TrackKey) {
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
				// For a revert back to the original value, retain the immediate
				// accepted transition. CURRENT may still be changed by an
				// admitted attempt, and the planner ignores equal tag pairs.
				if _, exists := old.AfterTags[key]; !exists || reflect.DeepEqual(old.BeforeTags[key], after) {
					if before, ok := delta.BeforeTags[key]; ok {
						old.BeforeTags[key] = before
					} else {
						delete(old.BeforeTags, key)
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
			if publicationDeltaTagsEqual(observed.Tags[key], after) {
				delete(delta.BeforeTags, key)
				delete(delta.AfterTags, key)
			}
		}
		// During an attempt even A→A can be a pending path revert. Settlement
		// compares the installed path against the newer desired path.
		if maps.Equal(delta.BeforePathTokens, delta.AfterPathTokens) {
			clear(delta.BeforePathTokens)
			clear(delta.AfterPathTokens)
		}
	}
	if len(delta.AfterTags)+len(delta.AfterPathTokens) == 0 {
		if len(oldRaw) == 0 {
			return nil
		}
		result, err := tx.NewRaw(`DELETE FROM publication_reconciliation_dirty_scope
			WHERE output_epoch=? AND position_id=? AND scope=? AND generation=?`, epoch, position, musicbrainzMetadataReconciliationScope, oldGeneration).Exec(ctx)
		if err != nil {
			return err
		}
		return requireRowsAffected(result, 1, "cancel observed provider delta")
	}
	data, err := json.Marshal(delta)
	if err != nil {
		return err
	}
	if err := requestPublicationReconciliationWith(ctx, tx, epoch, []uuid.UUID{position}, []string{musicbrainzMetadataReconciliationScope}); err != nil {
		return err
	}
	result, err := tx.NewRaw(`UPDATE publication_reconciliation_dirty_scope SET provider_delta=?::jsonb
		WHERE output_epoch=? AND position_id=? AND scope=?`, string(data), epoch, position, musicbrainzMetadataReconciliationScope).Exec(ctx)
	if err != nil {
		return err
	}
	return requireRowsAffected(result, 1, "attach provider delta to new generation")
}

func sameMusicBrainzDeltaAuthority(delta PublicationMusicBrainzDelta, source uuid.UUID, endpoint, configuration, release, track string) bool {
	return delta.ProviderSourceID == source && delta.Endpoint == endpoint &&
		delta.ConfigurationIdentity == configuration && delta.ReleaseKey == release && delta.TrackKey == track
}

func providerRefreshPotentialPublicationPositions(ctx context.Context, tx bun.Tx, ticket ProviderRefreshTicket, accepted acceptedProviderSourceChanges) (uuid.UUID, []uuid.UUID, error) {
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
				WHERE refreshed.provider_source_id=? AND refreshed.provider_id=? AND refreshed.entity_kind='release' AND refreshed.provider_key IN (?)`,
			args: []any{ticket.ProviderSourceID, ticket.ProviderID, bun.List(releaseKeys)},
		},
		{
			query: `SELECT DISTINCT position.id FROM provider_source_release_track source_track
				JOIN provider_release_track track ON track.provider_id=source_track.provider_id AND track.id=source_track.track_id
				JOIN provider_local_track binding ON binding.provider_id=track.provider_id AND binding.provider_track_id=track.id
				JOIN release_track position ON position.track_id=binding.local_track_id
				WHERE source_track.provider_source_id=? AND source_track.provider_id=? AND source_track.release_id IN (
					SELECT id FROM provider_release WHERE provider_id=? AND provider_key IN (?))`,
			args: []any{ticket.ProviderSourceID, ticket.ProviderID, ticket.ProviderID, bun.List(trackReleaseKeys)},
		},
		{
			query: `SELECT DISTINCT position.id FROM provider_recording recording
				JOIN provider_local_recording binding ON binding.provider_id=recording.provider_id AND binding.provider_recording_id=recording.id
				JOIN release_track position ON position.recording_id=binding.local_recording_id
				WHERE recording.provider_id=? AND recording.provider_key IN (?)`,
			args: []any{ticket.ProviderID, bun.List(recordingKeys)},
		},
		{
			query: `SELECT DISTINCT position.id FROM provider_artist artist
				JOIN provider_source_release_artist_credit credit ON credit.provider_id=artist.provider_id AND credit.artist_id=artist.id
				JOIN provider_local_release binding ON binding.provider_id=credit.provider_id AND binding.provider_release_id=credit.release_id
				JOIN release_track position ON position.release_id=binding.local_release_id
				WHERE credit.provider_source_id=? AND artist.provider_id=? AND artist.provider_key IN (?)`,
			args: []any{ticket.ProviderSourceID, ticket.ProviderID, bun.List(artistKeys)},
		},
		{
			query: `SELECT DISTINCT position.id FROM provider_source_entity refreshed
				JOIN provider_recording recording ON recording.provider_id=refreshed.provider_id AND recording.provider_key=refreshed.provider_key
				JOIN provider_local_recording binding ON binding.provider_id=recording.provider_id AND binding.provider_recording_id=recording.id
			JOIN release_track position ON position.recording_id=binding.local_recording_id
			CROSS JOIN LATERAL jsonb_array_elements(CASE
				WHEN jsonb_typeof(refreshed.fields->'artist-credit')='array' THEN refreshed.fields->'artist-credit'
				ELSE '[]'::jsonb END) credit
			WHERE refreshed.provider_source_id=? AND refreshed.provider_id=? AND refreshed.entity_kind='recording'
				AND jsonb_exists(refreshed.field_evidence,'artist-credit')
				AND lower(credit->'artist'->>'id') IN (?)`,
			args: []any{ticket.ProviderSourceID, ticket.ProviderID, bun.List(artistKeys)},
		},
		{
			query: `SELECT DISTINCT position.id FROM provider_source_entity refreshed
				JOIN provider_release release ON release.provider_id=refreshed.provider_id AND release.provider_key=refreshed.provider_key
				JOIN provider_local_release binding ON binding.provider_id=release.provider_id AND binding.provider_release_id=release.id
			JOIN provider_source_release_track edge ON edge.provider_source_id=refreshed.provider_source_id
				AND edge.provider_id=release.provider_id AND edge.release_id=release.id AND edge.present
			JOIN provider_local_track track_binding ON track_binding.provider_id=edge.provider_id AND track_binding.provider_track_id=edge.track_id
			JOIN release_track position ON position.release_id=binding.local_release_id AND position.track_id=track_binding.local_track_id
			JOIN provider_recording recording ON recording.provider_id=edge.provider_id AND recording.id=edge.recording_id
			CROSS JOIN LATERAL jsonb_array_elements(CASE
				WHEN jsonb_typeof(refreshed.fields->'normalized_tracks')='array' THEN refreshed.fields->'normalized_tracks'
				ELSE '[]'::jsonb END) track
			CROSS JOIN LATERAL jsonb_array_elements(` + providerTrackArtistCredits + `) credit
			WHERE refreshed.provider_source_id=? AND refreshed.provider_id=? AND refreshed.entity_kind='release'
				AND jsonb_exists(refreshed.field_evidence,'normalized_tracks')
				AND track->>'medium'=edge.medium::text
				AND track->>'position'=edge.position::text
				AND lower(track->>'recording_provider_key')=recording.provider_key
				AND lower(credit->'artist'->>'id') IN (?)`,
			args: []any{ticket.ProviderSourceID, ticket.ProviderID, bun.List(artistKeys)},
		},
	}
	inputs := [][]string{releaseKeys, trackReleaseKeys, recordingKeys, artistKeys, artistKeys, artistKeys}
	for i, query := range queries {
		if len(inputs[i]) == 0 {
			continue
		}
		var affected []uuid.UUID
		if err := tx.NewRaw(query.query, query.args...).Scan(ctx, &affected); err != nil {
			return uuid.Nil, nil, fmt.Errorf("derive publication positions for refreshed provider graph: %w", err)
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
