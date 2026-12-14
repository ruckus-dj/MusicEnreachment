package persistence

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// targets selects local catalog (kind, id) pairs. Position updates affect the
// containing release as well as other positions of its track and recording.
// An unbound provider change can wake the list even without local targets.
func notifyLibraryTargetQuery(ctx context.Context, tx bun.IDB, list, unbound bool, targets string, args ...any) error {
	return execLibraryNotifications(ctx, tx, `WITH targets(kind,id) AS (`+targets+`)`,
		append(args, list, unbound, DataChangeChannel)...)
}

func execLibraryNotifications(ctx context.Context, tx bun.IDB, targetCTEs string, args ...any) error {
	if _, err := tx.ExecContext(ctx, targetCTEs+`,
		positions AS (
			SELECT p.release_id,p.track_id,p.recording_id
			FROM release_track p JOIN targets t ON t.kind='position' AND t.id=p.id
		), releases AS (
			SELECT id FROM targets WHERE kind='release'
			UNION SELECT release_id FROM positions
			UNION SELECT p.release_id FROM release_track p JOIN targets t ON t.kind='recording' AND t.id=p.recording_id
			UNION SELECT p.release_id FROM release_track p JOIN targets t ON t.kind='track' AND t.id=p.track_id
			UNION SELECT p.release_id FROM release_track p JOIN positions s ON s.track_id=p.track_id
			UNION SELECT p.release_id FROM release_track p JOIN positions s ON s.recording_id=p.recording_id
		), changes(scope,id) AS (
			SELECT 'library-list'::text, NULL::uuid WHERE ? AND (? OR EXISTS (SELECT 1 FROM targets))
			UNION SELECT 'library-release', id FROM releases WHERE id IS NOT NULL
			UNION SELECT 'library-artist', id FROM targets WHERE kind='artist' AND id IS NOT NULL
			UNION SELECT 'library-artist', c.artist_id FROM release_artist c JOIN releases r ON r.id=c.release_id
		)
		SELECT pg_notify(?, CASE WHEN id IS NULL THEN jsonb_build_object('scope',scope)::text
			ELSE jsonb_build_object('scope',scope,'id',id)::text END)
		FROM changes`, args...); err != nil {
		return fmt.Errorf("notify library changes: %w", err)
	}
	return nil
}

func notifyLocalLibraryTargets(ctx context.Context, tx bun.Tx, kind string, ids ...uuid.UUID) error {
	if len(ids) == 0 {
		return nil
	}
	return notifyLibraryTargetQuery(ctx, tx, true, false,
		`SELECT ?::text, unnest(ARRAY[?]::uuid[])`, kind, bun.List(ids))
}

// statement and returning are trusted SQL from a mutation call site. The
// notification is part of the write statement: no affected targets means no
// invalidation, including when a credit insert loses ON CONFLICT DO NOTHING.
func writeLocalLibraryTargets(ctx context.Context, tx bun.IDB, list bool, statement, returning, targets string, args ...any) error {
	return execLibraryNotifications(ctx, tx, `WITH changed AS (`+statement+` RETURNING `+returning+`),
		targets(kind,id) AS (`+targets+`)`, append(args, list, false, DataChangeChannel)...)
}

func writeLocalLibraryOwner(ctx context.Context, tx bun.IDB, kind, statement string, args ...any) error {
	var visibleChange string
	switch kind {
	case "artist":
		visibleChange = `(old.name,old.metadata,old.metadata_revision,old.catalog_visible) IS DISTINCT FROM
			(new.name,new.metadata,new.metadata_revision,new.catalog_visible)`
	case "release":
		visibleChange = `(old.title,old.metadata,old.metadata_revision,old.primary_artist_id) IS DISTINCT FROM
			(new.title,new.metadata,new.metadata_revision,new.primary_artist_id)`
	case "recording", "track":
		visibleChange = `(old.title,old.metadata,old.metadata_revision) IS DISTINCT FROM
			(new.title,new.metadata,new.metadata_revision)`
	default:
		return fmt.Errorf("unknown local library owner %q", kind)
	}
	return writeLocalLibraryTargets(ctx, tx, true, statement, `COALESCE(new.id,old.id) AS id, `+visibleChange+` AS visible_change`,
		`SELECT ?::text,id FROM changed WHERE visible_change`, append(args, kind)...)
}

func writeLocalLibraryCredit(ctx context.Context, tx bun.Tx, ownerColumn, statement string, args ...any) error {
	// ownerColumn is one of release_id, recording_id or track_id, selected
	// by the caller from the known local credit tables.
	return writeLocalLibraryTargets(ctx, tx, true, statement, ownerColumn+` AS owner_id,artist_id`,
		`SELECT ?::text,owner_id FROM changed UNION SELECT 'artist',artist_id FROM changed`,
		append(args, strings.TrimSuffix(ownerColumn, "_id"))...)
}

func writeLocalLibraryMedium(ctx context.Context, tx bun.Tx, statement string, args ...any) error {
	return writeLocalLibraryTargets(ctx, tx, false, statement, `release_id`,
		`SELECT 'release',release_id FROM changed`, args...)
}
