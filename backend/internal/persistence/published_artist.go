package persistence

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// Only real album credits and bindings qualify. A search hit or a partially
// matched incoming group is not an artist relationship.
const publishedArtistFrom = `
	FROM metadata_edition d
	JOIN provider chosen ON chosen.id=d.provider_id
	JOIN release_artist a ON a.release_id=d.release_id
	JOIN provider_local_artist b ON b.local_artist_id=a.artist_id
	JOIN provider p ON p.id=b.provider_id
	WHERE d.position_id IS NULL
	AND EXISTS (SELECT FROM release_track r JOIN track_publication t ON t.position_id=r.id
		JOIN publication_namespace_state n ON n.singleton AND n.output_epoch=t.epoch
		WHERE r.release_id=d.release_id)
	AND NOT EXISTS (SELECT FROM provider_local_release link
		WHERE link.local_release_id=d.release_id AND link.provider_id=p.id)`

const publishedArtistTargetsSQL = `SELECT DISTINCT d.release_id,b.binding_provider_key AS artist_mbid,p.id AS provider_id` +
	publishedArtistFrom + ` AND chosen.code='local' AND p.code='musicbrainz'
	AND b.binding_provider_key ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'`

const publishedLocalTargetsSQL = `SELECT DISTINCT d.release_id,c.release_id AS edition_id` +
	publishedArtistFrom + ` AND chosen.code='musicbrainz' AND p.code='local'
	AND EXISTS (SELECT FROM provider_release_artist_credit credit WHERE credit.release_id=c.release_id
		AND credit.provider_id=p.id AND credit.present AND credit.artist_id=b.provider_artist_id)
	AND NOT EXISTS (SELECT FROM provider_local_release owner
		WHERE owner.provider_id=p.id AND owner.provider_release_id=c.release_id)`

const firstPublishedAtSQL = `SELECT min(t.validated_at) FROM release_track r
	JOIN track_publication t ON t.position_id=r.id
	JOIN publication_namespace_state n ON n.singleton AND n.output_epoch=t.epoch
	WHERE r.release_id=target.release_id`

func requestPublishedLocalChanges(ctx context.Context, tx bun.Tx, id uuid.UUID) error {
	// Preserve the obligation across a disabled period. Dispatch, not this
	// write, checks the policy. Do not disturb an unrelated full-search clock.
	_, err := tx.ExecContext(ctx, `INSERT INTO catalog_search_schedule(release_id,code,pending_local_editions,first_seen_at)
		SELECT target.release_id,'local',jsonb_build_object(?::text,?::text),(`+firstPublishedAtSQL+`)
		FROM (SELECT ?::uuid AS release_id) c CROSS JOIN LATERAL (`+publishedLocalTargetsSQL+`) target
		ORDER BY target.release_id
		ON CONFLICT (release_id,code) DO UPDATE SET
		pending_local_editions=catalog_search_schedule.pending_local_editions || excluded.pending_local_editions`,
		id.String(), uuid.NewString(), id)
	return err
}

type PublishedChangeScorer func(context.Context, string, PublishedAlbum) (PublishedSearchResult, error)

// A reservation is a wake, not a copy of the changes. Lock the exact batch
// through the decision. A concurrent Local write appends after the ACK.
func (repository *ProviderCacheRepository) ReviewPublishedLocalChanges(ctx context.Context, args PublishedSearchArgs, now time.Time, score PublishedChangeScorer) error {
	if args.Code != "local" || !args.LocalChanges {
		return ErrIncomingMatchConflict
	}
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		if err := lockPublishedCatalog(ctx, tx, args, nil); err != nil {
			return err
		}
		var batch string
		err := tx.NewRaw(`SELECT pending_local_editions::text FROM catalog_search_schedule
			WHERE release_id=? AND code='local' AND delivery_id=? AND retry_after>?
			AND NOT EXISTS (SELECT FROM catalog_policy WHERE code='local' AND NOT enabled)
			FOR UPDATE`, args.ReleaseID, args.DeliveryID, now).Scan(ctx, &batch)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrIncomingMatchConflict
		}
		if err != nil {
			return err
		}
		readIDs := func() ([]uuid.UUID, error) {
			var ids []uuid.UUID
			err := tx.NewRaw(`SELECT c.release_id FROM (SELECT jsonb_object_keys(?::jsonb)::uuid AS release_id) c
				CROSS JOIN LATERAL (`+publishedLocalTargetsSQL+`) target
				WHERE target.release_id=? ORDER BY c.release_id`, batch, args.ReleaseID).Scan(ctx, &ids)
			return ids, err
		}
		ids, err := readIDs()
		if err != nil {
			return err
		}
		if len(ids) != 0 {
			if err := lockMatchingLocalCatalogEvidenceTx(ctx, tx, ids, false); err != nil {
				return err
			}
			snapshot, err := readMatchingLocalSelectionSnapshotTx(ctx, tx, ids)
			if err != nil {
				return err
			}
			album, err := readPublishedCurrent(ctx, tx, args.ReleaseID)
			if err != nil {
				return err
			}
			album.Snapshot.Source.ProviderID = localProviderID
			album.Snapshot.Releases = snapshot.Releases
			result, err := score(ctx, args.Code, album)
			if err != nil {
				return err
			}
			if result.Target != uuid.Nil && !slices.Contains(ids, result.Target) {
				return ErrIncomingMatchConflict
			}
			if err := lockPublishedDestination(ctx, tx, args.ReleaseID, localProviderID, result.Target); err != nil {
				return err
			}
			current, err := readIDs()
			if err != nil {
				return err
			}
			if !slices.Equal(ids, current) {
				return ErrIncomingMatchConflict
			}
			if err := validatePublishedInputs(ctx, tx, args.ReleaseID, album); err != nil {
				return err
			}
			if err := addPublishedBindings(ctx, tx, args, localProviderID, album, result); err != nil {
				return err
			}
		}
		return writeCurrentMatchingRow(ctx, tx, "consume published Local changes",
			`UPDATE catalog_search_schedule SET pending_local_editions='{}',delivery_id=NULL,retry_after=NULL
			WHERE release_id=? AND code='local' AND delivery_id=? AND pending_local_editions=?::jsonb`,
			args.ReleaseID, args.DeliveryID, batch)
	})
}
