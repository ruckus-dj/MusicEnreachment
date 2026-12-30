package persistence

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/uptrace/bun"
)

func catalogOwnerScopes(owner string) []string {
	switch owner {
	case "local_release":
		return []string{"edition"}
	case "local_recording":
		return []string{"recording_binding", "recording_positions"}
	case "local_track":
		return []string{"track_binding"}
	case "provider_release":
		return []string{"provider_release", "release_layout"}
	case "provider_recording":
		return []string{"provider_recording", "recording_layout"}
	case "provider_release_track":
		return []string{"provider_track", "track_layout"}
	default:
		panic("unknown catalog revision owner")
	}
}

func provisionCatalogOwner(ctx context.Context, tx bun.Tx, owner string, id uuid.UUID) error {
	if err := provisionCatalogRevisions(ctx, tx, owner, []uuid.UUID{id}); err != nil {
		return err
	}
	if owner == "local_track" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO track_edition_revision(track_id,revision) VALUES (?,1)`, id); err != nil {
			return fmt.Errorf("provision track edition revision: %w", err)
		}
	}
	return nil
}

func provisionCatalogRevisions(ctx context.Context, tx bun.Tx, owner string, ids []uuid.UUID) error {
	_, err := tx.ExecContext(ctx, `WITH initial AS (
		SELECT scope, owner_id, nextval('public.catalog_edge_revision_seq') AS revision
		FROM unnest(ARRAY[?]::text[]) AS s(scope) CROSS JOIN unnest(ARRAY[?]::uuid[]) AS o(owner_id)
	)
	INSERT INTO catalog_edge_revision(scope,owner_id,revision,base_revision)
	SELECT scope,owner_id,revision,revision FROM initial`, bun.List(catalogOwnerScopes(owner)), bun.List(ids))
	if err != nil {
		return fmt.Errorf("provision %s catalog revisions: %w", owner, err)
	}
	return nil
}

func insertLocalCatalogOwner(ctx context.Context, tx bun.Tx, owner string, id uuid.UUID, statement string, args ...any) error {
	if _, err := tx.ExecContext(ctx, statement, args...); err != nil {
		return err
	}
	if err := provisionCatalogOwner(ctx, tx, owner, id); err != nil {
		return err
	}
	return notifyLocalLibraryTargets(ctx, tx, strings.TrimPrefix(owner, "local_"), id)
}

func deleteLocalCatalogOwners(ctx context.Context, tx bun.Tx, owner string, statement string, args ...any) (int, error) {
	var ids []uuid.UUID
	if err := tx.NewRaw(statement+` RETURNING id`, args...).Scan(ctx, &ids); err != nil {
		return 0, err
	}
	if len(ids) != 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM catalog_edge_revision WHERE scope IN (?) AND owner_id IN (?)`,
			bun.List(catalogOwnerScopes(owner)), bun.List(ids)); err != nil {
			return 0, fmt.Errorf("retire %s catalog revisions: %w", owner, err)
		}
	}
	// Track edition rows are removed by their foreign key.
	return len(ids), notifyLocalLibraryTargets(ctx, tx, strings.TrimPrefix(owner, "local_"), ids...)
}

type catalogEdgeMutation struct {
	metadata       string
	batch          *metadataEdgeBatch
	returning      string
	keys           string
	libraryTargets string
}

// Each keys query produces a set per changed row. Distinct old/new keys avoid
// a double increment when only one component of an edge changed.
var releasePositionMutation = catalogEdgeMutation{
	metadata: `SELECT CASE WHEN old_release IS NULL THEN 'insert_position' ELSE 'move_position' END,id,0,0,false
		FROM changed WHERE new_release IS NOT NULL AND (old_release,old_track) IS DISTINCT FROM (new_release,new_track)`,
	returning: `COALESCE(new.id,old.id) AS id, false AS provision,
		old.release_id AS old_release, new.release_id AS new_release,
		old.track_id AS old_track, new.track_id AS new_track,
		old.recording_id AS old_recording, new.recording_id AS new_recording,
		old IS DISTINCT FROM new AS visible_change,
		(old.id,old.release_id,old.track_id,old.recording_id,old.medium,old.position)
			IS DISTINCT FROM (new.id,new.release_id,new.track_id,new.recording_id,new.medium,new.position) AS edition_changed`,
	keys: `SELECT DISTINCT scope,owner_id FROM (VALUES
		('edition',old_release,(old_release,old_track) IS DISTINCT FROM (new_release,new_track)),
		('edition',new_release,(old_release,old_track) IS DISTINCT FROM (new_release,new_track)),
		('recording_positions',old_recording,old_recording IS DISTINCT FROM new_recording),
		('recording_positions',new_recording,old_recording IS DISTINCT FROM new_recording),
		('track_edition',old_track,edition_changed),('track_edition',new_track,edition_changed)
	) AS k(scope,owner_id,changed) WHERE changed`,
	libraryTargets: `SELECT DISTINCT k.kind,k.id,0,0,false FROM changed
		CROSS JOIN LATERAL (VALUES ('release',old_release),('release',new_release),
			('track',old_track),('track',new_track),('recording',old_recording),('recording',new_recording)
		) AS k(kind,id) WHERE visible_change AND k.id IS NOT NULL`,
}

var providerTrackMutation = catalogEdgeMutation{
	returning: `COALESCE(new.id,old.id) AS id, old.id IS NULL AS provision,
		old.release_id AS old_release, new.release_id AS new_release,
		old.recording_id AS old_recording, new.recording_id AS new_recording,
		CASE WHEN old.id IS NOT NULL AND new.id IS NOT NULL AND old IS DISTINCT FROM new
			THEN new.id END AS layout_track,
		CASE WHEN old.id=new.id AND (old.release_id,old.recording_id) IS DISTINCT FROM (new.release_id,new.recording_id)
			THEN new.id END AS binding_track,
		old IS DISTINCT FROM new AS layout_changed`,
	keys: `SELECT DISTINCT scope,owner_id FROM (VALUES
		('release_layout',old_release),('release_layout',new_release),
		('recording_layout',old_recording),('recording_layout',new_recording),
		('track_layout',layout_track),('provider_track',binding_track)
	) AS k(scope,owner_id) WHERE layout_changed`,
}

var providerSourceTrackMutation = catalogEdgeMutation{
	returning: `COALESCE(new.track_id,old.track_id) AS id, false AS provision,
		old.release_id AS old_release, new.release_id AS new_release,
		old.recording_id AS old_recording, new.recording_id AS new_recording,
		old.track_id AS old_track, new.track_id AS new_track,
		old IS DISTINCT FROM new AS layout_changed`,
	keys: `SELECT DISTINCT scope,owner_id FROM (VALUES
		('release_layout',old_release),('release_layout',new_release),
		('recording_layout',old_recording),('recording_layout',new_recording),
		('track_layout',old_track),('track_layout',new_track)
	) AS k(scope,owner_id) WHERE layout_changed`,
}

func bindingEdgeMutation(kind string) catalogEdgeMutation {
	var providerColumn, localColumn, reverseScope, metadata, extra string
	switch kind {
	case "release":
		providerColumn, localColumn = "provider_release_id", "local_release_id"
		metadata = `SELECT k.kind,k.id,0,0,false FROM changed
			CROSS JOIN LATERAL (VALUES ('edition_owner',old_provider),('edition_owner',new_provider),
				('album_owner',old_local),('album_owner',new_local)) k(kind,id)
			WHERE binding_changed AND k.id IS NOT NULL`
	case "recording":
		providerColumn, localColumn, reverseScope = "provider_recording_id", "local_recording_id", "recording_binding"
	case "track":
		providerColumn, localColumn, reverseScope = "provider_track_id", "local_track_id", "track_binding"
		extra = `,old.binding_release_id AS old_edition,new.binding_release_id AS new_edition`
		metadata = `SELECT k.kind,k.id,0,0,false FROM changed
			CROSS JOIN LATERAL (VALUES ('edition_owner',old_edition),('edition_owner',new_edition),
				('track_owner',old_local),('track_owner',new_local),
				(CASE WHEN old_provider IS NULL THEN 'insert_binding' ELSE 'move_binding' END,new_provider)) k(kind,id)
			WHERE (binding_changed OR old_edition IS DISTINCT FROM new_edition) AND k.id IS NOT NULL`
	default:
		panic("unknown catalog binding edge")
	}
	values := fmt.Sprintf(`('provider_%s',old_provider),('provider_%s',new_provider)`, kind, kind)
	if reverseScope != "" {
		values += fmt.Sprintf(`,('%s',old_local),('%s',new_local)`, reverseScope, reverseScope)
	}
	return catalogEdgeMutation{
		metadata: metadata,
		returning: fmt.Sprintf(`COALESCE(new.%[1]s,old.%[1]s) AS id, false AS provision,
			old.%[1]s AS old_provider, new.%[1]s AS new_provider,
			old.%[2]s AS old_local, new.%[2]s AS new_local,
			(old.provider_id,old.%[1]s,old.%[2]s) IS DISTINCT FROM (new.provider_id,new.%[1]s,new.%[2]s) AS binding_changed`,
			providerColumn, localColumn) + extra,
		keys: `SELECT DISTINCT scope,owner_id FROM (VALUES ` + values + `) AS k(scope,owner_id) WHERE binding_changed`,
	}
}

func writeCatalogBinding(ctx context.Context, tx bun.Tx, kind, statement string, args ...any) (int64, error) {
	return (*metadataEdgeBatch)(nil).writeCatalogBinding(ctx, tx, kind, statement, args...)
}

func (batch *metadataEdgeBatch) writeCatalogBinding(ctx context.Context, tx bun.Tx, kind, statement string, args ...any) (int64, error) {
	if kind == "artist" {
		result, err := tx.ExecContext(ctx, statement, args...)
		if err != nil {
			return 0, err
		}
		return result.RowsAffected()
	}
	mutation := bindingEdgeMutation(kind)
	mutation.batch = batch
	ids, err := writeCatalogEdges(ctx, tx, mutation, statement, args...)
	return int64(len(ids)), err
}

type catalogEdgeWrite struct {
	Scope     string
	OwnerID   uuid.UUID
	Revision  int64
	Delta     int64
	Provision bool
}

// writeCatalogEdges gets the affected keys and their revisions from the same
// statement snapshot as the mutation, even when the mutation waits on a row.
// Refreshing revisions in a separate read after the write would adopt an
// intervening committed version. The caller must roll back on any error.
func writeCatalogEdges(ctx context.Context, tx bun.Tx, mutation catalogEdgeMutation, statement string, args ...any) ([]uuid.UUID, error) {
	var changes []catalogEdgeWrite
	var libraryTargets string
	if mutation.metadata != "" {
		libraryTargets = ` UNION ALL ` + mutation.metadata
	}
	if mutation.libraryTargets != "" {
		libraryTargets += ` UNION ALL ` + mutation.libraryTargets
	}
	err := tx.NewRaw(`WITH changed AS (`+statement+` RETURNING `+mutation.returning+`),
		keys AS (
			SELECT k.scope,k.owner_id,count(*) AS delta FROM changed
			CROSS JOIN LATERAL (`+mutation.keys+`) AS k
			WHERE k.owner_id IS NOT NULL GROUP BY k.scope,k.owner_id
		)
		SELECT k.scope,k.owner_id,COALESCE(r.revision,t.revision,0) AS revision,k.delta,false AS provision
		FROM keys k LEFT JOIN catalog_edge_revision r USING (scope,owner_id)
		LEFT JOIN track_edition_revision t ON k.scope='track_edition' AND t.track_id=k.owner_id
		UNION ALL SELECT '',id,0,0,provision FROM changed`+libraryTargets, args...).Scan(ctx, &changes)
	if err != nil {
		return nil, err
	}
	batch := mutation.batch
	if batch == nil {
		batch = &metadataEdgeBatch{}
	}
	var positions, moved []uuid.UUID
	var ids, inserted []uuid.UUID
	var scopes []string
	var edgeIDs, trackIDs []uuid.UUID
	var revisions, trackRevisions, deltas []int64
	var libraryKinds []string
	var libraryIDs []uuid.UUID
	for _, change := range changes {
		switch change.Scope {
		case "":
			ids = append(ids, change.OwnerID)
			if change.Provision {
				inserted = append(inserted, change.OwnerID)
			}
		case "insert_position":
			positions = append(positions, change.OwnerID)
		case "move_position":
			moved = append(moved, change.OwnerID)
		case "album_owner":
			batch.albums = append(batch.albums, change.OwnerID)
		case "edition_owner":
			batch.editions = append(batch.editions, change.OwnerID)
		case "track_owner":
			batch.tracks = append(batch.tracks, change.OwnerID)
		case "insert_binding":
			batch.inserted = append(batch.inserted, change.OwnerID)
		case "move_binding":
			batch.moved = append(batch.moved, change.OwnerID)
		case "track_edition":
			trackIDs, trackRevisions, deltas = append(trackIDs, change.OwnerID), append(trackRevisions, change.Revision), append(deltas, change.Delta)
		case "release", "recording", "track":
			libraryKinds, libraryIDs = append(libraryKinds, change.Scope), append(libraryIDs, change.OwnerID)
		default:
			scopes, edgeIDs, revisions = append(scopes, change.Scope), append(edgeIDs, change.OwnerID), append(revisions, change.Revision)
		}
	}
	if len(inserted) > 0 {
		if err := provisionCatalogRevisions(ctx, tx, "provider_release_track", inserted); err != nil {
			return nil, err
		}
	}
	// Catalog tokens are opaque, so one new token per key invalidates every
	// observation of the changed rows. Track edition revisions retain the
	// exact per-row increment, including multiple positions on one track.
	if len(edgeIDs) != 0 {
		result, err := tx.ExecContext(ctx, `UPDATE catalog_edge_revision r
			SET revision=nextval('public.catalog_edge_revision_seq'),
				base_revision=CASE WHEN r.last_writer=pg_current_xact_id() THEN r.base_revision ELSE r.revision END,
				last_writer=pg_current_xact_id()
			FROM unnest(ARRAY[?]::text[],ARRAY[?]::uuid[],ARRAY[?]::bigint[]) AS e(scope,owner_id,revision)
			WHERE (r.scope,r.owner_id)=(e.scope,e.owner_id)
				AND (r.revision=e.revision OR r.last_writer=pg_current_xact_id())`,
			bun.List(scopes), bun.List(edgeIDs), bun.List(revisions))
		if err != nil {
			return nil, fmt.Errorf("advance written catalog edges: %w", err)
		}
		if err := checkCatalogWriteRevisions(ctx, result, len(edgeIDs), "catalog edge"); err != nil {
			return nil, err
		}
	}
	if len(trackIDs) != 0 {
		result, err := tx.ExecContext(ctx, `UPDATE track_edition_revision r
			SET revision=r.revision+e.delta,last_writer=pg_current_xact_id()
			FROM unnest(ARRAY[?]::uuid[],ARRAY[?]::bigint[],ARRAY[?]::bigint[]) AS e(track_id,revision,delta)
			WHERE r.track_id=e.track_id AND (r.revision=e.revision OR r.last_writer=pg_current_xact_id())`,
			bun.List(trackIDs), bun.List(trackRevisions), bun.List(deltas))
		if err != nil {
			return nil, fmt.Errorf("advance written track editions: %w", err)
		}
		if err := checkCatalogWriteRevisions(ctx, result, len(trackIDs), "track edition"); err != nil {
			return nil, err
		}
	}
	if len(positions)+len(moved) != 0 {
		if err := syncMetadataPositions(ctx, tx, positions, moved); err != nil {
			return nil, err
		}
	} else if mutation.batch == nil && mutation.metadata != "" {
		if err := batch.flush(ctx, tx, metadataEditionScope{}); err != nil {
			return nil, err
		}
	}
	if len(libraryIDs) != 0 {
		if err := notifyLibraryTargetQuery(ctx, tx, true, false,
			`SELECT * FROM unnest(ARRAY[?]::text[],ARRAY[?]::uuid[])`, bun.List(libraryKinds), bun.List(libraryIDs)); err != nil {
			return nil, err
		}
	}
	return ids, nil
}

func checkCatalogWriteRevisions(ctx context.Context, result sql.Result, expected int, kind string) error {
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("count %s revisions: %w", kind, err)
	}
	if n != int64(expected) {
		// Keep the previous serialization-failure classification so callers
		// roll back and use the same retry path as a stale database writer.
		deliverydiagnostic.ReportConflictSQLState(ctx, "40001", true)
		return &pgconn.PgError{Severity: "ERROR", Code: "40001", Message: fmt.Sprintf("matched %d of %d %s revisions", n, expected, kind)}
	}
	return nil
}
