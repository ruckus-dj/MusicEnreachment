package persistence

import (
	"context"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

type metadataEditionScope struct {
	Albums   []uuid.UUID
	Editions []uuid.UUID
	Tracks   []uuid.UUID
}

// Use writing fences even for missing edges. An older repeatable-read
// snapshot must lose instead of accepting an owner it can no longer see.
func lockMetadataEditionScope(ctx context.Context, tx bun.Tx, scope metadataEditionScope) error {
	return lockMetadataFences(ctx, tx, scope, scope.Editions)
}

func lockMetadataFences(ctx context.Context, tx bun.Tx, scope metadataEditionScope, accepted []uuid.UUID) error {
	if len(scope.Albums) != 0 {
		if _, err := tx.ExecContext(ctx, `INSERT INTO metadata_edition_fence(album)
			SELECT DISTINCT id FROM unnest(ARRAY[?]::uuid[]) a(id) ORDER BY id
			ON CONFLICT (album) DO UPDATE SET album=excluded.album`, bun.List(scope.Albums)); err != nil {
			return err
		}
	}
	if len(scope.Editions) != 0 {
		if _, err := tx.ExecContext(ctx, `INSERT INTO metadata_edition_fence(edition)
			SELECT DISTINCT id FROM unnest(ARRAY[?]::uuid[]) e(id) ORDER BY id
			ON CONFLICT (edition) DO UPDATE SET edition=excluded.edition`, bun.List(scope.Editions)); err != nil {
			return err
		}
	}
	// A separate statement sees assignments committed while waiting for
	// the edition. Include tracks without any local position.
	if len(scope.Tracks)+len(accepted) == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO metadata_edition_fence(track)
		SELECT id FROM (
			SELECT unnest(ARRAY[?]::uuid[]) AS id
			UNION SELECT local_track_id FROM provider_local_track WHERE binding_release_id=ANY(ARRAY[?]::uuid[])
		) t WHERE id IS NOT NULL ORDER BY id
		ON CONFLICT (track) DO UPDATE SET track=excluded.track`, bun.List(scope.Tracks), bun.List(accepted))
	return err
}

// Only accepted editions restrict live owners. Project distinct album
// claims under the fence. Two different owners violate metadata_edition_owner
// in PostgreSQL, including when the original album is now detached.
func checkMetadataOwners(ctx context.Context, tx bun.Tx, editions []uuid.UUID) error {
	if len(editions) == 0 {
		return nil
	}
	// One decision witnesses each claim. Its FK removes the claim on a
	// cascade. If another pin survives, the next projection elects it.
	_, err := tx.ExecContext(ctx, `WITH accepted AS (
		SELECT DISTINCT ON (provider_release_id,release_id) provider_release_id AS edition,
			release_id AS album,provider_id,decision_id FROM metadata_edition
		WHERE provider_release_id IN (?) ORDER BY provider_release_id,release_id,decision_id
	), owners AS (
		SELECT edition,album FROM accepted
		UNION SELECT a.edition,b.local_release_id FROM accepted a
			JOIN provider_local_release b ON b.provider_release_id=a.edition
		UNION SELECT a.edition,r.release_id FROM accepted a JOIN provider_local_track t ON t.binding_release_id=a.edition
			JOIN release_track r ON r.track_id=t.local_track_id
	)
	INSERT INTO metadata_edition_claim(edition,album,provider_id,decision_id)
	SELECT o.edition,o.album,w.provider_id,w.decision_id FROM owners o
	JOIN LATERAL (
		SELECT provider_id,decision_id FROM accepted a WHERE a.edition=o.edition
		ORDER BY (a.album=o.album) DESC,decision_id LIMIT 1
	) w ON true
	WHERE NOT EXISTS (SELECT FROM metadata_edition_claim c WHERE c.edition=o.edition AND c.album=o.album)
	ORDER BY o.edition,o.album`, bun.List(editions))
	return err
}

func albumMetadataScope(ctx context.Context, tx bun.Tx, albums, extra []uuid.UUID) (metadataEditionScope, error) {
	scope := metadataEditionScope{Albums: albums}
	err := tx.NewRaw(`SELECT provider_release_id FROM provider_local_release WHERE local_release_id IN (?)
		UNION SELECT provider_release_id FROM metadata_edition WHERE release_id IN (?)
		UNION SELECT id FROM unnest(ARRAY[?]::uuid[]) t(id) WHERE id IS NOT NULL ORDER BY provider_release_id`,
		bun.List(albums), bun.List(albums), bun.List(extra)).Scan(ctx, &scope.Editions)
	if err != nil {
		return scope, err
	}
	err = tx.NewRaw(`SELECT DISTINCT track_id FROM release_track WHERE release_id IN (?) ORDER BY track_id`,
		bun.List(albums)).Scan(ctx, &scope.Tracks)
	return scope, err
}
