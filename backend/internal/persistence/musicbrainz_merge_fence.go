package persistence

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/uptrace/bun"
)

func musicBrainzMergeLockError(err error) error {
	var pgErr *pgconn.PgError
	if isMusicBrainzEligibilityViolation(err) || isMusicBrainzBindingKeyConflict(err) || isMatchingWriteContention(err) ||
		errors.As(err, &pgErr) && pgErr.Code == "55P03" {
		return fmt.Errorf("%w: %w", errMusicBrainzMergeStale, err)
	}
	return err
}

type musicBrainzTrackEditionRevision struct {
	TrackID  uuid.UUID
	Revision int64
}

type musicBrainzMergeCompatibilityScope struct {
	trackEditions []musicBrainzTrackEditionRevision
	catalogEdges  []catalogEdgeObservation
}

func (scope musicBrainzMergeCompatibilityScope) advance(ctx context.Context, tx bun.Tx) error {
	if err := advanceMusicBrainzTrackEditionRevisions(ctx, tx, scope.trackEditions); err != nil {
		return err
	}
	return advanceCatalogEdgeRevisions(ctx, tx, scope.catalogEdges)
}

// Keep the provider root and source projection guards. Discover the remaining
// compatibility closure and observe all its revisions in one plain snapshot.
func lockMusicBrainzMergeCompatibilityScope(
	ctx context.Context, tx bun.Tx, merge musicBrainzMergeContext,
) (musicBrainzMergeCompatibilityScope, error) {
	var scope musicBrainzMergeCompatibilityScope
	if merge.Kind == "artist" {
		return scope, nil
	}
	rootIDs, sourceTracks, err := lockMusicBrainzMergeProviderEdges(ctx, tx, merge)
	if err != nil {
		return scope, fmt.Errorf("fence affected MusicBrainz edges: %w", err)
	}

	// Compare the initial root bindings in the revision snapshot itself. A
	// binding change before this statement could otherwise redirect the proof
	// while leaving its newly observed revision fresh.
	// Registry tracks need guards even when unbound; release owner editions
	// need guards even when empty. Per-track revisions cover shared positions
	// without fencing every other edition containing those tracks.
	var rows []struct {
		Scope    string
		OwnerID  uuid.UUID
		Revision int64
	}
	if err := tx.NewRaw(`WITH input AS (
			SELECT ?::text AS kind, ?::uuid AS provider_id, ?::uuid[] AS root_ids, ?::uuid[] AS source_tracks
		), captured(provider_key, entity_id, owner_id) AS (
			VALUES (?::text, ?::uuid, ?::uuid), (?::text, ?::uuid, ?::uuid)
		), local_bindings AS (
			SELECT r.provider_key, r.id AS entity_id, b.local_release_id AS owner_id
			FROM input i JOIN provider_release r ON i.kind='release' AND r.provider_id=i.provider_id
			LEFT JOIN provider_local_release b ON (b.provider_id,b.provider_release_id)=(r.provider_id,r.id)
			WHERE r.id=ANY(i.root_ids) OR r.provider_key IN (SELECT provider_key FROM captured)
			UNION ALL
			SELECT r.provider_key, r.id, b.local_recording_id
			FROM input i JOIN provider_recording r ON i.kind='recording' AND r.provider_id=i.provider_id
			LEFT JOIN provider_local_recording b ON (b.provider_id,b.provider_recording_id)=(r.provider_id,r.id)
			WHERE r.id=ANY(i.root_ids) OR r.provider_key IN (SELECT provider_key FROM captured)
		), owners AS (
			SELECT DISTINCT owner_id FROM local_bindings WHERE owner_id IS NOT NULL
		), registry_tracks AS (
			SELECT t.id FROM provider_release_track t JOIN input i ON i.provider_id=t.provider_id
			WHERE (i.kind='release' AND t.release_id=ANY(i.root_ids))
			   OR (i.kind='recording' AND t.recording_id=ANY(i.root_ids))
			   OR t.id=ANY(i.source_tracks)
		), tracks AS (
			SELECT b.local_track_id AS id FROM provider_local_track b JOIN input i USING (provider_id)
			WHERE b.provider_track_id IN (SELECT id FROM registry_tracks)
			UNION
			SELECT p.track_id FROM release_track p CROSS JOIN input i
			WHERE (i.kind='release' AND p.release_id IN (SELECT owner_id FROM owners))
			   OR (i.kind='recording' AND p.recording_id IN (SELECT owner_id FROM owners))
		), catalog_keys(scope, owner_id) AS (
			SELECT 'provider_' || kind, unnest(root_ids) FROM input
			UNION
			SELECT 'edition', owner_id FROM owners WHERE (SELECT kind FROM input)='release'
			UNION
			SELECT 'recording_binding', owner_id FROM owners WHERE (SELECT kind FROM input)='recording'
			UNION
			SELECT 'recording_positions', owner_id FROM owners WHERE (SELECT kind FROM input)='recording'
			UNION
			SELECT 'recording_binding', p.recording_id FROM release_track p JOIN tracks t ON t.id=p.track_id
			WHERE p.recording_id IS NOT NULL
			UNION
			SELECT 'track_binding', id FROM tracks
			UNION
			SELECT 'provider_track', id FROM registry_tracks
			UNION
			SELECT 'provider_track', b.provider_track_id FROM provider_local_track b JOIN input i USING (provider_id)
			WHERE b.local_track_id IN (SELECT id FROM tracks)
		)
		SELECT k.scope, k.owner_id, COALESCE(r.revision,0) AS revision
		FROM catalog_keys k LEFT JOIN public.catalog_edge_revision r USING (scope,owner_id)
		UNION ALL
		SELECT 'track_edition', t.id, COALESCE(r.revision,0)
		FROM tracks t LEFT JOIN track_edition_revision r ON r.track_id=t.id
		UNION ALL
		SELECT 'binding_changed', c.entity_id, 0
		FROM captured c LEFT JOIN local_bindings b USING (provider_key)
		WHERE NULLIF(c.entity_id, ?::uuid) IS DISTINCT FROM b.entity_id
		   OR NULLIF(c.owner_id, ?::uuid) IS DISTINCT FROM b.owner_id
		ORDER BY scope, owner_id`,
		merge.Kind, merge.ProviderID, uuidArray(rootIDs), uuidArray(sourceTracks),
		merge.OldMBID, merge.OldProviderEntityID, merge.OldOwnerID,
		merge.TargetMBID, merge.TargetProviderEntityID, merge.TargetOwnerID, uuid.Nil, uuid.Nil).Scan(ctx, &rows); err != nil {
		return scope, fmt.Errorf("observe MusicBrainz compatibility revisions: %w", err)
	}
	for _, row := range rows {
		if row.Scope == "binding_changed" {
			return scope, fmt.Errorf("%s binding changed before MusicBrainz compatibility observation: %w",
				merge.Kind, errMusicBrainzMergeStale)
		}
		if row.Revision < 1 {
			return scope, fmt.Errorf("missing MusicBrainz compatibility revision for %s %s: %w",
				row.Scope, row.OwnerID, errMusicBrainzMergeStale)
		}
		if row.Scope == "track_edition" {
			scope.trackEditions = append(scope.trackEditions, musicBrainzTrackEditionRevision{TrackID: row.OwnerID, Revision: row.Revision})
		} else {
			scope.catalogEdges = append(scope.catalogEdges, catalogEdgeObservation{Scope: row.Scope, OwnerID: row.OwnerID, Revision: row.Revision})
		}
	}
	return scope, nil
}

func advanceMusicBrainzTrackEditionRevisions(ctx context.Context, tx bun.Tx, observed []musicBrainzTrackEditionRevision) error {
	if len(observed) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, len(observed))
	revisions := make([]int64, len(observed))
	for i, track := range observed {
		ids[i], revisions[i] = track.TrackID, track.Revision
	}
	result, err := tx.ExecContext(ctx, `UPDATE track_edition_revision AS r
		SET revision=r.revision+1, last_writer=pg_current_xact_id()
		FROM unnest(ARRAY[?]::uuid[], ARRAY[?]::bigint[]) AS observed(track_id,revision)
		WHERE r.track_id=observed.track_id AND r.revision=observed.revision`, bun.List(ids), bun.List(revisions))
	if err != nil {
		return fmt.Errorf("advance MusicBrainz track edition revisions: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("count advanced MusicBrainz track edition revisions: %w", err)
	}
	if n != int64(len(observed)) {
		return fmt.Errorf("matched %d of %d MusicBrainz track edition revisions: %w",
			n, len(observed), errMusicBrainzMergeStale)
	}
	return nil
}

// Retain the root membership and source projection guards until those edges
// have their own revision protocol. Use NOWAIT for writers in reverse order.
func lockMusicBrainzMergeProviderEdges(ctx context.Context, tx bun.Tx, merge musicBrainzMergeContext) ([]uuid.UUID, []uuid.UUID, error) {
	registry := "provider_release"
	if merge.Kind == "recording" {
		registry = "provider_recording"
	}
	var ids, sourceTracks []uuid.UUID
	if err := tx.NewRaw(`SELECT id FROM `+registry+` r WHERE provider_id=? AND (id IN (?,?) OR EXISTS (
		SELECT 1 FROM musicbrainz_accepted_alias a WHERE a.provider_id=r.provider_id AND a.entity_kind=?
		AND a.old_mbid::text=r.provider_key AND a.target_mbid IN (?::uuid,?::uuid)))
		ORDER BY id FOR UPDATE NOWAIT`, merge.ProviderID, merge.OldProviderEntityID, merge.TargetProviderEntityID,
		merge.Kind, merge.OldMBID, merge.TargetMBID).Scan(ctx, &ids); err != nil {
		return nil, nil, err
	}
	if !slices.Contains(ids, merge.TargetProviderEntityID) ||
		(merge.OldProviderEntityID != uuid.Nil && !slices.Contains(ids, merge.OldProviderEntityID)) {
		return nil, nil, fmt.Errorf("provider %s changed before fencing: %w", merge.Kind, errMusicBrainzMergeStale)
	}

	if merge.Kind == "recording" {
		// Track bindings are provider-wide. Any source can project a
		// predecessor recording onto a track with a different registry ID.
		if err := tx.NewRaw(`SELECT track_id FROM provider_source_release_track
			WHERE provider_id=? AND recording_id=ANY(?::uuid[])
			ORDER BY provider_source_id,track_id FOR UPDATE NOWAIT`, merge.ProviderID, uuidArray(ids)).Scan(ctx, &sourceTracks); err != nil {
			return nil, nil, err
		}
	} else {
		if err := tx.NewRaw(`SELECT track_id FROM provider_source_release_track
			WHERE provider_source_id=? AND provider_id=? AND release_id IN (?,?)
			ORDER BY track_id FOR UPDATE NOWAIT`, merge.ProviderSourceID, merge.ProviderID,
			merge.OldProviderEntityID, merge.TargetProviderEntityID).Scan(ctx, &sourceTracks); err != nil {
			return nil, nil, err
		}
	}
	return ids, sourceTracks, nil
}
