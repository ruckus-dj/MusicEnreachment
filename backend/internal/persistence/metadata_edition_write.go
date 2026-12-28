package persistence

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

const mergedPairsSQL = `COALESCE((SELECT jsonb_object_agg(position_id,provider_track_id)
	FROM metadata_edition_track WHERE decision_id=d.decision_id),'{}'::jsonb)`

const mergedFreshSQL = `COALESCE((SELECT jsonb_agg(position_id ORDER BY position_id)
	FROM metadata_edition_fresh WHERE decision_id=d.decision_id),'[]'::jsonb)`

// The caller claims the whole scope before its conditional single-row DML.
// A new decision ID explicitly accepts the edition again, even if unchanged.
// Remove previous children in the same statement so immediate FKs still hold.
func changeMetadataEdition(ctx context.Context, tx bun.Tx, statement string, args ...any) (uuid.UUID, error) {
	var changes []struct {
		DecisionID uuid.UUID
		Previous   uuid.UUID
		Edition    uuid.UUID
		Prior      uuid.UUID
		Valid      bool
	}
	err := tx.NewRaw(`WITH changed AS (`+statement+`
		RETURNING new.decision_id,old.decision_id AS previous,new.provider_release_id AS edition,
			old.provider_release_id AS prior,old.decision_id IS NULL OR (
				new.release_id=old.release_id AND new.position_id IS NOT DISTINCT FROM old.position_id
				AND (new.decision_id<>old.decision_id OR (new.provider_id,new.provider_release_id)=
					(old.provider_id,old.provider_release_id))) AS valid
	), retired AS (
		SELECT previous FROM changed WHERE previous<>decision_id
	), claims AS (
		DELETE FROM metadata_edition_claim WHERE decision_id IN (SELECT previous FROM retired)
	), pairs AS (
		DELETE FROM metadata_edition_track WHERE decision_id IN (SELECT previous FROM retired)
	), fresh AS (
		DELETE FROM metadata_edition_fresh WHERE decision_id IN (SELECT previous FROM retired)
	) SELECT * FROM changed`, args...).Scan(ctx, &changes)
	if err != nil {
		return uuid.Nil, err
	}
	if len(changes) == 0 {
		return uuid.Nil, sql.ErrNoRows
	}
	if len(changes) != 1 || !changes[0].Valid {
		return uuid.Nil, errors.New("invalid metadata decision transition")
	}
	c := changes[0]
	if c.Previous == c.DecisionID {
		return uuid.Nil, nil
	}
	editions := []uuid.UUID{c.Edition}
	if c.Prior != uuid.Nil && c.Prior != c.Edition {
		editions = append(editions, c.Prior)
	}
	if err := checkMetadataOwners(ctx, tx, editions); err != nil {
		return uuid.Nil, err
	}
	return c.DecisionID, nil
}

func writeMetadataEdition(ctx context.Context, tx bun.Tx, statement string, args ...any) (uuid.UUID, error) {
	id, err := changeMetadataEdition(ctx, tx, statement, args...)
	if err != nil || id == uuid.Nil {
		return id, err
	}
	var bound bool
	if err := tx.NewRaw(`SELECT EXISTS (SELECT FROM metadata_edition e JOIN provider_local_release b
		ON (b.local_release_id,b.provider_id,b.provider_release_id)=(e.release_id,e.provider_id,e.provider_release_id)
		WHERE e.decision_id=?)`, id).Scan(ctx, &bound); err != nil {
		return uuid.Nil, err
	}
	if !bound {
		return uuid.Nil, ErrPublicationAdmissionConflict
	}
	_, err = tx.ExecContext(ctx, `WITH targets AS (
		SELECT decision_id,position_id FROM metadata_edition WHERE decision_id=?
	) `+snapshotMetadataPairsSQL, id)
	return id, err
}

func deleteMetadataEdition(ctx context.Context, tx bun.Tx, decisionID uuid.UUID) error {
	var edition uuid.UUID
	if err := tx.NewRaw(`DELETE FROM metadata_edition WHERE decision_id=? RETURNING provider_release_id`,
		decisionID).Scan(ctx, &edition); err != nil {
		return err
	}
	return checkMetadataOwners(ctx, tx, []uuid.UUID{edition})
}

// Only a recorded canonical alias can replace a detached decision. Check
// both parts of the original snapshot before clearing either. The merge
// restores its proven mapping, never a new snapshot of the live graph.
func replaceMetadataEditionAlias(ctx context.Context, tx bun.Tx, decisionID, oldEdition, target uuid.UUID, pairs, fresh []byte) (uuid.UUID, error) {
	return changeMetadataEdition(ctx, tx, `UPDATE metadata_edition d SET provider_release_id=?,decision_id=gen_random_uuid()
		WHERE d.decision_id=? AND d.provider_release_id=? AND EXISTS (
			SELECT FROM musicbrainz_accepted_alias a
			JOIN provider_release prior ON prior.provider_id=a.provider_id AND prior.provider_key=a.old_mbid::text
			JOIN provider_release successor ON successor.provider_id=a.provider_id AND successor.provider_key=a.target_mbid::text
			WHERE a.provider_id=d.provider_id AND a.entity_kind='release' AND prior.id=d.provider_release_id AND successor.id=?
		) AND `+mergedPairsSQL+`=?::jsonb AND `+mergedFreshSQL+`=?::jsonb`,
		target, decisionID, oldEdition, target, string(pairs), string(fresh))
}

const snapshotMetadataPairsSQL = `INSERT INTO metadata_edition_track
	(decision_id,release_id,provider_id,provider_release_id,scope_position_id,position_id,provider_track_id)
	SELECT e.decision_id,p.release_id,p.provider_id,p.provider_release_id,e.position_id,p.position_id,p.provider_track_id
	FROM targets x JOIN metadata_edition e ON e.decision_id=x.decision_id
	JOIN bound_metadata_pair p ON p.release_id=e.release_id AND p.provider_id=e.provider_id
		AND p.provider_release_id=e.provider_release_id AND (x.position_id IS NULL OR p.position_id=x.position_id)
	ORDER BY e.decision_id,p.position_id`

// A multi-edge rematch must claim all release and track bindings before
// entering the fence order. Store only rows actually changed by its DML.
type metadataEdgeBatch struct {
	albums   []uuid.UUID
	editions []uuid.UUID
	tracks   []uuid.UUID
	inserted []uuid.UUID
	moved    []uuid.UUID
}

func (batch *metadataEdgeBatch) flush(ctx context.Context, tx bun.Tx, scope metadataEditionScope) error {
	// Only a decision needs every assigned track of its source. Ordinary
	// binding writes already have the exact OLD and NEW endpoints.
	accepted := scope.Editions
	scope.Albums = append(scope.Albums, batch.albums...)
	scope.Editions = append(scope.Editions, batch.editions...)
	scope.Tracks = append(scope.Tracks, batch.tracks...)
	if err := lockMetadataFences(ctx, tx, scope, accepted); err != nil {
		return err
	}
	if err := checkMetadataOwners(ctx, tx, scope.Editions); err != nil {
		return err
	}
	// A move consumes freshness without extending the accepted map.
	const consume = `DELETE FROM metadata_edition_fresh f USING metadata_edition e,release_track r,provider_local_track t
		WHERE f.decision_id=e.decision_id AND f.position_id=r.id AND r.track_id=t.local_track_id
			AND e.provider_id=t.provider_id AND t.provider_track_id IN (?)`
	if len(batch.moved) != 0 {
		if _, err := tx.ExecContext(ctx, consume, bun.List(batch.moved)); err != nil {
			return err
		}
	}
	if len(batch.inserted) != 0 {
		// Even a different edition consumes the first assignment.
		_, err := tx.ExecContext(ctx, `WITH targets AS (`+consume+` RETURNING f.decision_id,f.position_id)
			`+snapshotMetadataPairsSQL, bun.List(batch.inserted))
		return err
	}
	return nil
}

func syncMetadataPositions(ctx context.Context, tx bun.Tx, inserted, moved []uuid.UUID) error {
	var positions []struct {
		Album uuid.UUID
		Track uuid.UUID
	}
	if err := tx.NewRaw(`SELECT release_id AS album,track_id AS track FROM release_track WHERE id IN (?)`,
		bun.List(append(inserted, moved...))).Scan(ctx, &positions); err != nil {
		return err
	}
	var scope metadataEditionScope
	for _, p := range positions {
		scope.Albums = append(scope.Albums, p.Album)
		scope.Tracks = append(scope.Tracks, p.Track)
	}
	if err := lockMetadataEditionScope(ctx, tx, scope); err != nil {
		return err
	}
	var editions []uuid.UUID
	if err := tx.NewRaw(`SELECT DISTINCT binding_release_id FROM provider_local_track WHERE local_track_id IN (?)`,
		bun.List(scope.Tracks)).Scan(ctx, &editions); err != nil {
		return err
	}
	if err := checkMetadataOwners(ctx, tx, editions); err != nil {
		return err
	}
	if len(moved) != 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM metadata_edition_fresh WHERE position_id IN (?)`, bun.List(moved)); err != nil {
			return err
		}
	}
	if len(inserted) == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `WITH targets AS (
		SELECT e.decision_id,r.id AS position_id,r.track_id,e.provider_id
		FROM release_track r JOIN metadata_edition e ON e.release_id=r.release_id AND e.position_id IS NULL
		JOIN provider_local_release b ON (b.local_release_id,b.provider_id,b.provider_release_id)=
			(e.release_id,e.provider_id,e.provider_release_id) WHERE r.id IN (?)
	), covered AS (`+snapshotMetadataPairsSQL+` RETURNING position_id)
	INSERT INTO metadata_edition_fresh(position_id,decision_id)
	SELECT x.position_id,x.decision_id FROM targets x WHERE NOT EXISTS (
		SELECT FROM covered WHERE position_id=x.position_id
	) AND NOT EXISTS (
		SELECT FROM provider_local_track t WHERE t.provider_id=x.provider_id AND t.local_track_id=x.track_id
	) ORDER BY x.position_id`, bun.List(inserted))
	return err
}
