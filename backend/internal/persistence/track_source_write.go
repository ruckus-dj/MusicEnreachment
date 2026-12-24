package persistence

import (
	"context"

	"github.com/uptrace/bun"
)

func deleteTrackSources(ctx context.Context, tx bun.Tx, statement string, args ...any) (int, error) {
	result, err := trackSourceWrite(tx, statement, args...).Exec(ctx)
	if err != nil {
		return 0, err
	}
	count, err := result.RowsAffected()
	return int(count), err
}

// The statement snapshot alone cannot detect two concurrent last-link
// deletions. Apply each variant's net delta to the latest committed count;
// only the first write initializes it from the pre-write links.
func trackSourceWrite(db bun.IDB, statement string, args ...any) *bun.RawQuery {
	const links = `old.track_id AS before_track, new.track_id AS after_track,
		old.decision_method IS DISTINCT FROM new.decision_method AS method_changed,
		(to_jsonb(old) - 'updated_at') IS DISTINCT FROM (to_jsonb(new) - 'updated_at') AS changed`
	return db.NewRaw(artistSearchMutationCTEs(artistSearchTrackSourceMutation, statement, links)+`,
		affected_tracks AS (
			SELECT before_track AS id FROM artist_search_change WHERE changed AND before_track IS NOT NULL
			UNION SELECT after_track FROM artist_search_change WHERE changed AND after_track IS NOT NULL
		),
		manual_inputs AS (
			INSERT INTO manual_track_revision AS r(track_id) SELECT id FROM affected_tracks ORDER BY id
			ON CONFLICT (track_id) DO UPDATE SET revision=r.revision+1
		),
		releases AS (SELECT DISTINCT release_id FROM release_track WHERE track_id IN (SELECT id FROM affected_tracks)),
		variants AS (
			SELECT key, sum(delta) AS delta, bool_or(method_changed) AS detail
			FROM artist_search_change c CROSS JOIN LATERAL (VALUES (old_key,-1),(new_key,1)) v(key,delta)
			WHERE changed AND key IS NOT NULL GROUP BY key
		),
		counts AS (
			INSERT INTO track_source_visibility AS current_links(media_variant_id,links)
			SELECT key, (SELECT count(*) FROM track_source WHERE media_variant_id=key)+delta
			FROM variants WHERE delta<>0 ORDER BY key
			ON CONFLICT (media_variant_id) DO UPDATE SET links=current_links.links+
				(SELECT delta FROM variants WHERE key=excluded.media_variant_id)
			RETURNING media_variant_id,links
		),
		visibility AS (
			SELECT key, detail, COALESCE((links=0) <> (links-delta=0),false) AS toggled
			FROM variants LEFT JOIN counts ON media_variant_id=key
		),
		groups AS (
			SELECT DISTINCT l.group_id, v.toggled FROM visibility v
			JOIN incoming_group_member_media l ON l.media_variant_id=v.key
			WHERE v.toggled OR (v.detail AND v.key IN (
				SELECT old_key FROM artist_search_change WHERE old_key=new_key AND method_changed))
		),
		events(scope,id) AS (
			SELECT 'library-list',NULL::uuid WHERE EXISTS (SELECT FROM affected_tracks)
			UNION SELECT 'library-release',release_id FROM releases
			UNION SELECT 'library-artist',artist_id FROM release_artist JOIN releases USING (release_id)
			UNION SELECT 'incoming-group',group_id FROM groups
			UNION SELECT 'incoming-list',NULL::uuid WHERE EXISTS (SELECT FROM groups WHERE toggled)
			UNION SELECT 'incoming-count',NULL::uuid WHERE EXISTS (SELECT FROM groups WHERE toggled)
		)
		SELECT 1 FROM artist_search_change
		CROSS JOIN (SELECT count(pg_notify('`+DataChangeChannel+`',
			jsonb_strip_nulls(jsonb_build_object('scope',scope,'id',id))::text)) FROM events) wakes`, args...)
}
