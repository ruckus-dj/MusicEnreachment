package persistence

import (
	"context"
	"errors"
	"fmt"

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

// Capture the registry, source projections, bindings and positions with their
// revisions in one snapshot. A source may assign a different recording than
// the registry, including a predecessor visible only on an inactive source.
func observeMusicBrainzMergeCompatibilityScope(
	ctx context.Context, tx bun.Tx, merge musicBrainzMergeContext,
) (musicBrainzMergeCompatibilityScope, error) {
	return observeCatalogCompatibilityScope(ctx, tx, merge, false)
}

// A manual recording move also needs Local tracks referencing an MB
// recording and the other catalog's bindings on the same local tracks.
func observeCatalogCompatibilityScope(
	ctx context.Context, tx bun.Tx, merge musicBrainzMergeContext, allCatalogs bool,
) (musicBrainzMergeCompatibilityScope, error) {
	var scope musicBrainzMergeCompatibilityScope
	if merge.Kind == "artist" {
		return scope, nil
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
			SELECT ?::text AS kind, ?::uuid AS provider_id
		), captured(provider_key, entity_id, owner_id) AS (
			VALUES (?::text, ?::uuid, ?::uuid), (?::text, ?::uuid, ?::uuid)
		), root_keys AS (
			SELECT provider_key FROM captured
			UNION
			SELECT a.old_mbid::text FROM musicbrainz_accepted_alias a JOIN input i USING (provider_id)
			WHERE a.entity_kind=i.kind AND a.target_mbid::text IN (SELECT provider_key FROM captured)
		), local_bindings AS (
			SELECT r.provider_key, r.id AS entity_id, b.local_release_id AS owner_id
			FROM input i JOIN provider_release r ON i.kind='release' AND r.provider_id=i.provider_id
			LEFT JOIN provider_local_release b ON (b.provider_id,b.provider_release_id)=(r.provider_id,r.id)
			WHERE r.provider_key IN (SELECT provider_key FROM root_keys)
			UNION ALL
			SELECT r.provider_key, r.id, b.local_recording_id
			FROM input i JOIN provider_recording r ON i.kind='recording' AND r.provider_id=i.provider_id
			LEFT JOIN provider_local_recording b ON (b.provider_id,b.provider_recording_id)=(r.provider_id,r.id)
			WHERE r.provider_key IN (SELECT provider_key FROM root_keys)
		), roots AS (
			SELECT kind, provider_id, entity_id, owner_id FROM local_bindings CROSS JOIN input
		), owners AS (
			SELECT DISTINCT owner_id FROM roots WHERE owner_id IS NOT NULL
			UNION
			SELECT d.release_id FROM roots r JOIN metadata_edition d USING (provider_id)
			WHERE r.kind='release' AND d.provider_release_id=r.entity_id
		), registry_tracks AS (
			SELECT t.id FROM roots r JOIN provider_release_track t USING (provider_id)
			WHERE r.kind='release' AND t.release_id=r.entity_id
			UNION
			SELECT t.id FROM roots r JOIN provider_release_track t ON t.recording_id=r.entity_id
			WHERE r.kind='recording' AND (? OR t.provider_id=r.provider_id)
			UNION
			SELECT t.track_id FROM roots r JOIN provider_source_release_track t USING (provider_id)
			WHERE r.kind='release' AND t.release_id=r.entity_id
			UNION
			SELECT t.track_id FROM roots r JOIN provider_source_release_track t ON t.recording_id=r.entity_id
			WHERE r.kind='recording' AND (? OR t.provider_id=r.provider_id)
		), tracks AS (
			SELECT b.local_track_id AS id FROM provider_local_track b JOIN input i ON (? OR b.provider_id=i.provider_id)
			WHERE b.provider_track_id IN (SELECT id FROM registry_tracks)
			UNION
			SELECT p.track_id FROM metadata_edition_track m JOIN release_track p ON p.id=m.position_id
			WHERE m.provider_track_id IN (SELECT id FROM registry_tracks)
			UNION
			SELECT p.track_id FROM owners o JOIN release_track p ON p.release_id=o.owner_id WHERE (SELECT kind FROM input)='release'
			UNION
			SELECT p.track_id FROM roots r JOIN release_track p ON p.recording_id=r.owner_id WHERE r.kind='recording'
		), affected_tracks AS (
			SELECT id FROM registry_tracks
			UNION
			SELECT b.provider_track_id FROM provider_local_track b JOIN input i ON (? OR b.provider_id=i.provider_id)
			WHERE b.local_track_id IN (SELECT id FROM tracks)
		), catalog_keys(scope, owner_id) AS (
			SELECT 'provider_' || kind, entity_id FROM roots
			UNION
			SELECT kind || '_layout', entity_id FROM roots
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
			SELECT 'provider_track', id FROM affected_tracks
			UNION
			SELECT 'track_layout', id FROM affected_tracks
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
		merge.Kind, merge.ProviderID,
		merge.OldMBID, merge.OldProviderEntityID, merge.OldOwnerID,
		merge.TargetMBID, merge.TargetProviderEntityID, merge.TargetOwnerID,
		allCatalogs, allCatalogs, allCatalogs, allCatalogs, uuid.Nil, uuid.Nil).Scan(ctx, &rows); err != nil {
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
