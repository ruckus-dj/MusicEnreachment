package persistence

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// readPublicationBindingPositions finds dependencies on both sides of a
// binding change, including owners that have no binding yet. It does not
// acquire any of the publication or graph reader locks.
func readPublicationBindingPositions(
	ctx context.Context,
	tx bun.Tx,
	kind string,
	providerID uuid.UUID,
	localIDs, entityIDs []uuid.UUID,
) ([]uuid.UUID, error) {
	if len(localIDs)+len(entityIDs) == 0 {
		return nil, nil
	}

	var dependencies string
	switch kind {
	case "release":
		dependencies = publicationReleaseBindingPositions
	case "track":
		dependencies = `SELECT id FROM release_track WHERE track_id IN (SELECT id FROM owners)`
	case "recording":
		dependencies = publicationRecordingBindingPositions
	case "artist":
		dependencies = publicationArtistBindingPositions
		if providerID == localProviderID {
			dependencies += publicationLocalRecordingArtistBindingPositions
		}
	default:
		return nil, fmt.Errorf("read publication binding positions: unknown binding kind %q", kind)
	}

	// All SQL identifiers interpolated below are selected by the switch.
	var entities string
	var args []any
	if kind == "track" {
		entities = `entities AS (
			SELECT id FROM provider_release_track WHERE provider_id=(SELECT id FROM provider_scope) AND id IN (?)
		),`
		args = []any{providerID, bun.List(entityIDs)}
	} else {
		// Accepted aliases are flattened. Keep predecessor keys even without a
		// registry row: accepted JSON credits can still name those keys.
		entities = `direct_entities AS (
			SELECT id, provider_key FROM provider_` + kind + `
			WHERE provider_id=(SELECT id FROM provider_scope) AND id IN (?)
		), entity_keys AS (
			SELECT provider_key FROM direct_entities
			UNION
			SELECT alias.old_mbid::text FROM musicbrainz_accepted_alias alias
			JOIN direct_entities target ON target.provider_key=alias.target_mbid::text
			WHERE alias.provider_id=(SELECT id FROM provider_scope) AND alias.entity_kind=?
		), entities AS (
			SELECT id FROM provider_` + kind + `
			WHERE provider_id=(SELECT id FROM provider_scope) AND provider_key IN (SELECT provider_key FROM entity_keys)
		),`
		args = []any{providerID, bun.List(entityIDs), kind}
	}
	args = append(args, bun.List(localIDs))
	var positions []uuid.UUID
	err := tx.NewRaw(`WITH provider_scope AS (SELECT ?::uuid AS id), `+entities+`
		owners AS (
			SELECT unnest(ARRAY[?]::uuid[]) AS id
			UNION
			SELECT local_`+kind+`_id FROM provider_local_`+kind+`
			WHERE provider_id=(SELECT id FROM provider_scope) AND provider_`+kind+`_id IN (SELECT id FROM entities)
		)
		SELECT DISTINCT id FROM (`+dependencies+`) affected ORDER BY id`, args...).Scan(ctx, &positions)
	if err != nil {
		return nil, fmt.Errorf("read publication positions affected by %s binding: %w", kind, err)
	}
	return positions, nil
}

const publicationReleaseBindingPositions = `
	SELECT id FROM release_track WHERE release_id IN (SELECT id FROM owners)
	UNION ALL
	SELECT p.id FROM provider_release_track edge
	JOIN provider_local_track binding ON (binding.provider_id,binding.provider_track_id)=(edge.provider_id,edge.id)
	JOIN release_track p ON p.track_id=binding.local_track_id
	WHERE edge.provider_id=(SELECT id FROM provider_scope) AND edge.release_id IN (SELECT id FROM entities)`

const publicationRecordingBindingPositions = `
	SELECT id FROM release_track WHERE recording_id IN (SELECT id FROM owners)
	UNION ALL
	SELECT p.id FROM provider_local_track binding
	JOIN release_track p ON p.track_id=binding.local_track_id
	JOIN (
		SELECT id AS track_id FROM provider_release_track
		WHERE provider_id=(SELECT id FROM provider_scope) AND recording_id IN (SELECT id FROM entities)
		UNION
		SELECT track_id FROM provider_source_release_track
		WHERE provider_id=(SELECT id FROM provider_scope) AND present AND recording_id IN (SELECT id FROM entities)
	) edge ON edge.track_id=binding.provider_track_id
	WHERE binding.provider_id=(SELECT id FROM provider_scope)`

const publicationArtistBindingPositions = `
	SELECT p.id FROM release_artist credit JOIN release_track p USING (release_id)
	WHERE credit.artist_id IN (SELECT id FROM owners)
	UNION ALL
	SELECT p.id FROM local_release r JOIN release_track p ON p.release_id=r.id
	WHERE r.primary_artist_id IN (SELECT id FROM owners)
	UNION ALL
	SELECT id FROM release_track WHERE primary_artist_id IN (SELECT id FROM owners)
	UNION ALL
	SELECT p.id FROM recording_artist credit JOIN release_track p USING (recording_id)
	WHERE credit.artist_id IN (SELECT id FROM owners)
	UNION ALL
	SELECT p.id FROM track_artist credit JOIN release_track p USING (track_id)
	WHERE credit.artist_id IN (SELECT id FROM owners)
	UNION ALL
	SELECT p.id FROM provider_source_release_artist_credit credit
	JOIN provider_local_release binding ON (binding.provider_id,binding.provider_release_id)=(credit.provider_id,credit.release_id)
	JOIN release_track p ON p.release_id=binding.local_release_id
	WHERE credit.provider_id=(SELECT id FROM provider_scope) AND credit.present AND credit.artist_id IN (SELECT id FROM entities)
	UNION ALL
	SELECT p.id FROM provider_source_entity observed
	JOIN provider_release r ON (r.provider_id,r.provider_key)=(observed.provider_id,observed.provider_key)
	JOIN provider_local_release binding ON (binding.provider_id,binding.provider_release_id)=(r.provider_id,r.id)
	JOIN release_track p ON p.release_id=binding.local_release_id
	CROSS JOIN LATERAL jsonb_array_elements(CASE
		WHEN jsonb_typeof(observed.fields->'artist-credit')='array' THEN observed.fields->'artist-credit'
		ELSE '[]'::jsonb END) credit
	WHERE observed.provider_id=(SELECT id FROM provider_scope) AND observed.entity_kind='release'
		AND jsonb_exists(observed.field_evidence,'artist-credit')
		AND lower(credit->'artist'->>'id') IN (SELECT provider_key FROM entity_keys)
	UNION ALL
	SELECT p.id FROM provider_source_entity observed
	JOIN provider_recording recording ON (recording.provider_id,recording.provider_key)=(observed.provider_id,observed.provider_key)
	JOIN provider_local_recording binding ON (binding.provider_id,binding.provider_recording_id)=(recording.provider_id,recording.id)
	JOIN release_track p ON p.recording_id=binding.local_recording_id
	CROSS JOIN LATERAL jsonb_array_elements(CASE
		WHEN jsonb_typeof(observed.fields->'artist-credit')='array' THEN observed.fields->'artist-credit'
		ELSE '[]'::jsonb END) credit
	WHERE observed.provider_id=(SELECT id FROM provider_scope) AND observed.entity_kind='recording'
		AND jsonb_exists(observed.field_evidence,'artist-credit')
		AND lower(credit->'artist'->>'id') IN (SELECT provider_key FROM entity_keys)
	UNION ALL
	SELECT p.id FROM provider_source_release_track edge
	JOIN provider_local_release release_binding ON (release_binding.provider_id,release_binding.provider_release_id)=(edge.provider_id,edge.release_id)
	JOIN provider_local_track track_binding ON (track_binding.provider_id,track_binding.provider_track_id)=(edge.provider_id,edge.track_id)
	JOIN release_track p ON p.release_id=release_binding.local_release_id AND p.track_id=track_binding.local_track_id
	JOIN provider_recording recording ON (recording.provider_id,recording.id)=(edge.provider_id,edge.recording_id)
	JOIN provider_source_entity observed ON observed.provider_source_id=edge.provider_source_id
		AND observed.provider_id=edge.provider_id AND observed.entity_kind='recording' AND observed.provider_key=recording.provider_key
	CROSS JOIN LATERAL jsonb_array_elements(CASE
		WHEN jsonb_typeof(observed.fields->'artist-credit')='array' THEN observed.fields->'artist-credit'
		ELSE '[]'::jsonb END) credit
	WHERE edge.provider_id=(SELECT id FROM provider_scope) AND edge.present
		AND jsonb_exists(observed.field_evidence,'artist-credit')
		AND lower(credit->'artist'->>'id') IN (SELECT provider_key FROM entity_keys)
	UNION ALL
	SELECT p.id FROM provider_source_entity observed
	JOIN provider_release r ON (r.provider_id,r.provider_key)=(observed.provider_id,observed.provider_key)
	JOIN provider_local_release binding ON (binding.provider_id,binding.provider_release_id)=(r.provider_id,r.id)
	JOIN provider_source_release_track edge ON edge.provider_source_id=observed.provider_source_id
		AND (edge.provider_id,edge.release_id)=(r.provider_id,r.id) AND edge.present
	JOIN provider_local_track track_binding ON (track_binding.provider_id,track_binding.provider_track_id)=(edge.provider_id,edge.track_id)
	JOIN release_track p ON p.release_id=binding.local_release_id AND p.track_id=track_binding.local_track_id
	JOIN provider_recording recording ON (recording.provider_id,recording.id)=(edge.provider_id,edge.recording_id)
	CROSS JOIN LATERAL jsonb_array_elements(CASE
		WHEN jsonb_typeof(observed.fields->'normalized_tracks')='array' THEN observed.fields->'normalized_tracks'
		ELSE '[]'::jsonb END) track
	CROSS JOIN LATERAL jsonb_array_elements(` + providerTrackArtistCredits + `) credit
	WHERE observed.provider_id=(SELECT id FROM provider_scope) AND observed.entity_kind='release'
		AND jsonb_exists(observed.field_evidence,'normalized_tracks')
		AND track->>'medium'=edge.medium::text AND track->>'position'=edge.position::text
		AND lower(track->>'recording_provider_key')=recording.provider_key
		AND lower(credit->'artist'->>'id') IN (SELECT provider_key FROM entity_keys)`

// The first-publication Local genre reader resolves these credits through the
// exact paired release and track bindings, even when the artist is unbound.
const publicationLocalRecordingArtistBindingPositions = `
	UNION ALL
	SELECT p.id FROM provider_local_release release_binding
	JOIN provider_release_track edge ON (edge.provider_id,edge.release_id)=(release_binding.provider_id,release_binding.provider_release_id)
		AND edge.present
	JOIN provider_local_track track_binding ON (track_binding.provider_id,track_binding.provider_track_id)=(edge.provider_id,edge.id)
	JOIN release_track p ON p.release_id=release_binding.local_release_id AND p.track_id=track_binding.local_track_id
	JOIN provider_recording recording ON (recording.provider_id,recording.id)=(edge.provider_id,edge.recording_id)
	CROSS JOIN LATERAL jsonb_array_elements(CASE
		WHEN jsonb_typeof(recording.metadata->'credits')='array' THEN recording.metadata->'credits'
		ELSE '[]'::jsonb END) credit
	WHERE release_binding.provider_id=(SELECT id FROM provider_scope)
		AND lower(credit->>'artist_id') IN (SELECT id::text FROM entities)`

// The binding writer holds the output admission gate before mutating inputs.
func requestPublicationBindingChanges(ctx context.Context, tx bun.Tx, affected, alreadyRequested []uuid.UUID) error {
	seen := make(map[uuid.UUID]struct{}, len(alreadyRequested)+len(affected))
	for _, id := range alreadyRequested {
		seen[id] = struct{}{}
	}
	positions := make([]uuid.UUID, 0, len(affected))
	for _, id := range affected {
		if _, exists := seen[id]; !exists {
			seen[id] = struct{}{}
			positions = append(positions, id)
		}
	}
	if len(positions) == 0 {
		return nil
	}
	var epoch uuid.UUID
	if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &epoch); err != nil {
		return fmt.Errorf("read current output epoch for publication binding changes: %w", err)
	}
	_, err := recordPublicationReconciliationRequests(ctx, tx, epoch, positions, []string{publicationBindingChangeScope})
	return err
}
