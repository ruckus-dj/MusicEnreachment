package persistence

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/uptrace/bun"
)

// A delta is the entire unacknowledged set from one accepted list revision.
type MusicBrainzEditionDelta struct {
	Kind     string   `bun:"kind"`
	ListMBID string   `bun:"list_mbid"`
	Revision int64    `bun:"content_revision"`
	Keys     []string `bun:"pending_release_mbids"`
}

const currentEditionListsSQL = compilationGroupsSQL + `,
	lists AS (
		SELECT 'artist' AS kind,d.artist_mbid::text AS list_mbid,d.content_revision,d.pending_release_mbids
		FROM provider_artist_discography d JOIN current_source s
			ON s.id=d.provider_source_id AND s.configuration_identity=d.configuration_identity
		WHERE d.pending_release_mbids<>'[]'::jsonb
		UNION ALL
		SELECT 'release_group',l.group_mbid::text,l.content_revision,l.pending_release_mbids
		FROM provider_release_group_list l JOIN compilation_groups g
			ON g.source_id=l.provider_source_id AND g.configuration_identity=l.configuration_identity
			AND g.group_mbid=l.group_mbid::text
		WHERE l.pending_release_mbids<>'[]'::jsonb
	) `

// ReadyEditionDelta reads at most one complete list per sweep. Rotate the
// order so an unavailable projection cannot permanently block other lists.
func (repository *ProviderCacheRepository) ReadyEditionDelta(ctx context.Context, source AutomaticFallbackProviderSource, now time.Time) (*MusicBrainzEditionDelta, error) {
	var delta MusicBrainzEditionDelta
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		err := tx.NewRaw(currentEditionListsSQL+`
			SELECT * FROM lists l WHERE NOT EXISTS (
				SELECT FROM jsonb_array_elements_text(l.pending_release_mbids) AS key(mbid)
				WHERE NOT EXISTS (SELECT FROM provider_source_entity
					WHERE provider_source_id=? AND entity_kind='release' AND provider_key=key.mbid
					AND content_revision>0 AND `+directReleaseTracksSQL+`))
			ORDER BY hashtextextended(kind || list_mbid, ?) LIMIT 1`,
			source.ID, source.ConfigurationIdentity, source.ID, now.Unix()/60).Scan(ctx, &delta)
		if err != nil {
			return err
		}
		snapshot, err := readCanonicalMatchingProjection(ctx, tx, source.Endpoint, source.ConfigurationIdentity, delta.Keys, nil, true, true)
		if err != nil {
			return err
		}
		if snapshot.Source.ID != source.ID {
			return ErrMatchingCanonicalGraphUnavailable
		}
		return nil
	})
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrMatchingCanonicalGraphUnavailable) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// Projection reads can take time. Revalidate list membership and source
	// outside the repeatable-read snapshot before handing off to matching.
	var current bool
	err = repository.db.NewRaw(currentEditionListsSQL+`
		SELECT EXISTS (SELECT FROM lists WHERE kind=? AND list_mbid=? AND content_revision=?
			AND pending_release_mbids=to_jsonb(ARRAY[?]::text[]))`, source.ID, source.ConfigurationIdentity,
		delta.Kind, delta.ListMBID, delta.Revision, bun.List(delta.Keys)).Scan(ctx, &current)
	if err != nil || !current {
		return nil, err
	}
	return &delta, nil
}

// A concurrent list refresh or a configuration change leaves the entire
// newer set pending. A repeated delivery must be safe after a caller crash.
func (repository *ProviderCacheRepository) AcknowledgeEditionDelta(ctx context.Context, source AutomaticFallbackProviderSource, delta MusicBrainzEditionDelta) error {
	table, key := "provider_artist_discography", "artist_mbid"
	switch delta.Kind {
	case "release_group":
		table, key = "provider_release_group_list", "group_mbid"
	case "artist":
	default:
		return errors.New("unknown MusicBrainz edition list")
	}
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext('musicbrainz-config'))`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, currentEditionListsSQL+`
			UPDATE ? AS target SET pending_release_mbids='[]'::jsonb
			WHERE provider_source_id=? AND configuration_identity=? AND ?=?
			AND content_revision=? AND pending_release_mbids=to_jsonb(ARRAY[?]::text[])
			AND EXISTS (SELECT FROM lists WHERE kind=? AND list_mbid=?)`,
			source.ID, source.ConfigurationIdentity,
			bun.Ident(table), source.ID, source.ConfigurationIdentity, bun.Ident(key), delta.ListMBID,
			delta.Revision, bun.List(delta.Keys), delta.Kind, delta.ListMBID)
		return err
	})
}
