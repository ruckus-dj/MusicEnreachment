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

const publishedSecondaryOrMissing = `NOT EXISTS (SELECT FROM provider_local_release live WHERE live.local_release_id=d.release_id
		AND live.provider_id=p.id AND live.provider_release_id=d.provider_release_id)`

// Only real album credits and bindings qualify. A search hit or a partially
// matched incoming group is not an artist relationship.
const publishedArtistFrom = `
	FROM metadata_edition d
	JOIN release_artist a ON a.release_id=d.release_id
	JOIN provider_local_artist b ON b.local_artist_id=a.artist_id
	JOIN provider p ON p.id=b.provider_id
	WHERE d.position_id IS NULL
	AND ` + publishedSecondaryOrMissing + `
	AND EXISTS (SELECT FROM release_track r JOIN track_publication t ON t.position_id=r.id
		JOIN publication_namespace_state n ON n.singleton AND n.output_epoch=t.epoch
		WHERE r.release_id=d.release_id)`

const publishedArtistTargetsSQL = `SELECT DISTINCT d.release_id,b.binding_provider_key AS artist_mbid,p.id AS provider_id` +
	publishedArtistFrom + ` AND p.code='musicbrainz'
	AND b.binding_provider_key ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'`

const publishedLocalArtistsFrom = publishedArtistFrom + ` AND p.code='local'`

const publishedLocalTargetsSQL = `SELECT DISTINCT d.release_id,c.release_id AS edition_id` + publishedLocalArtistsFrom + `
	AND EXISTS (SELECT FROM provider_release_artist_credit credit WHERE credit.release_id=c.release_id
		AND credit.provider_id=p.id AND credit.present AND credit.artist_id=b.provider_artist_id)
	AND NOT EXISTS (SELECT FROM provider_local_release owner
		WHERE owner.provider_id=p.id AND owner.provider_release_id=c.release_id)
	AND NOT EXISTS (SELECT FROM metadata_edition e WHERE e.provider_id=p.id
		AND e.provider_release_id=c.release_id AND e.release_id<>d.release_id)`

const firstPublishedAtSQL = `SELECT min(t.validated_at) FROM release_track r
	JOIN track_publication t ON t.position_id=r.id
	JOIN publication_namespace_state n ON n.singleton AND n.output_epoch=t.epoch
	WHERE r.release_id=target.release_id`

func requestPublishedLocalChanges(ctx context.Context, tx bun.Tx, id uuid.UUID) error {
	// Save can see no published target and still be in flight when the
	// first artist review starts. Take shared locks even in that case, then
	// discover targets in a new READ COMMITTED statement.
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext('published-local-artist'),hashtext(id::text))
		FROM (SELECT DISTINCT artist_id AS id FROM provider_release_artist_credit
			WHERE provider_id=? AND release_id=? AND present ORDER BY artist_id) credits ORDER BY id`, localProviderID, id); err != nil {
		return err
	}
	// Preserve the obligation across a disabled period. Dispatch, not this
	// write, checks the policy. Do not disturb an unrelated full-search clock.
	_, err := tx.ExecContext(ctx, `INSERT INTO catalog_search_schedule(release_id,code,pending_local_editions,first_seen_at)
		SELECT target.release_id,'local',jsonb_build_object(?::text,?::text),(`+firstPublishedAtSQL+`)
		FROM (SELECT ?::uuid AS release_id) c CROSS JOIN LATERAL (`+publishedLocalTargetsSQL+`) target
		ORDER BY target.release_id
		ON CONFLICT (release_id,code) DO UPDATE SET
		edition_score_outcomes=catalog_search_schedule.edition_score_outcomes-'wait:changes',
		pending_local_editions=catalog_search_schedule.pending_local_editions || excluded.pending_local_editions`,
		id.String(), uuid.NewString(), id)
	return err
}

type PublishedChangeScorer func(context.Context, string, PublishedAlbum) (PublishedSearchResult, error)

// A binding can disappear and be recreated between two sweeps. Invalidate
// only its previous review.
func resetPublishedArtist(ctx context.Context, tx bun.Tx, provider, artist, local uuid.UUID) error {
	// Manual rematches use optimistic reads. Take schedule locks only through
	// the writes, in release order, and preserve concurrent reviews of other keys.
	var affected []struct {
		ReleaseID uuid.UUID
		Code, Key string
	}
	err := tx.NewRaw(`SELECT s.release_id,s.code,k.key FROM catalog_search_schedule s
		JOIN provider p ON p.code=s.code
		JOIN provider_local_artist b ON b.provider_id=p.id
		CROSS JOIN LATERAL (SELECT CASE WHEN p.code='local' THEN b.provider_artist_id::text
			ELSE b.binding_provider_key END AS key) k
		WHERE p.id=? AND b.provider_artist_id=? AND b.local_artist_id=? AND k.key=ANY(s.reviewed_artist_keys)
		AND EXISTS (SELECT FROM release_artist a WHERE a.release_id=s.release_id AND a.artist_id=b.local_artist_id)
		ORDER BY s.release_id`, provider, artist, local).Scan(ctx, &affected)
	if err != nil {
		return err
	}
	for _, row := range affected {
		if _, err := tx.ExecContext(ctx, `UPDATE catalog_search_schedule SET reviewed_artist_keys=array_remove(reviewed_artist_keys,?::text)
			WHERE release_id=? AND code=?`, row.Key, row.ReleaseID, row.Code); err != nil {
			return err
		}
	}
	return nil
}

type publishedLocalBatch struct {
	Pending, Reviewed, Artists, Bindings string
	Incumbent                            uuid.UUID
	Manual                               bool
	IDs                                  []uuid.UUID `bun:"ids,type:jsonb"`
}

// Expand credits only for the reserved album. UNION folds a release shared by
// artists or present in pending into one comparison. Keep the revision map
// intact until ACK, even when a pending release also belongs to a first list.
func readPublishedLocalBatch(ctx context.Context, tx bun.Tx, args PublishedSearchArgs, now time.Time, lock bool) (publishedLocalBatch, error) {
	var batch publishedLocalBatch
	guard := ""
	if lock {
		guard = " ORDER BY b.provider_artist_id,a.position FOR SHARE OF b,a NOWAIT"
	}
	err := tx.NewRaw(`WITH work AS (
		SELECT pending_local_editions AS pending,reviewed_artist_keys AS reviewed,
			link.provider_release_id AS incumbent,COALESCE(link.method='manual',false) AS manual
		FROM catalog_search_schedule s LEFT JOIN provider_local_release link
			ON link.local_release_id=s.release_id AND link.provider_id=?
		WHERE s.release_id=? AND code='local' AND delivery_id=? AND retry_after>?
		AND NOT EXISTS (SELECT FROM catalog_policy WHERE code='local' AND NOT enabled)
	), artists AS (
		SELECT b.provider_artist_id AS id,b.local_artist_id,b.created_at`+publishedLocalArtistsFrom+`
		AND d.release_id=?`+guard+`
	), candidates AS (
		SELECT c.release_id FROM artists a JOIN provider_release_artist_credit c ON c.artist_id=a.id
		CROSS JOIN work w WHERE c.provider_id=? AND c.present AND NOT w.manual AND NOT (a.id::text=ANY(w.reviewed))
		UNION
		SELECT c.release_id FROM work w CROSS JOIN LATERAL jsonb_object_keys(w.pending) k(id)
		JOIN provider_release_artist_credit c ON c.release_id=k.id::uuid
		JOIN artists a ON a.id=c.artist_id WHERE c.provider_id=? AND c.present
	)
	SELECT incumbent,manual,pending::text AS pending,reviewed::text AS reviewed,
		CASE WHEN manual THEN reviewed ELSE ARRAY(SELECT DISTINCT id::text FROM artists ORDER BY 1) END::text AS artists,
		(SELECT COALESCE(jsonb_agg(jsonb_build_array(id,local_artist_id,created_at) ORDER BY id,local_artist_id),'[]') FROM artists)::text AS bindings,
		to_jsonb(ARRAY(SELECT release_id FROM candidates c WHERE NOT EXISTS (
			SELECT FROM provider_local_release b WHERE b.provider_id=? AND b.provider_release_id=c.release_id
			UNION ALL SELECT FROM metadata_edition e WHERE e.provider_release_id=c.release_id AND e.release_id<>?
		) ORDER BY release_id)) AS ids FROM work`, localProviderID, args.ReleaseID, args.DeliveryID, now, args.ReleaseID,
		localProviderID, localProviderID, localProviderID, args.ReleaseID).Scan(ctx, &batch)
	if errors.Is(err, sql.ErrNoRows) {
		return batch, ErrIncomingMatchConflict
	}
	return batch, err
}

// Lock the schedule last. A concurrent Local save either invalidates this
// batch or appends its new revision after this transaction commits.
func (repository *ProviderCacheRepository) ReviewPublishedLocalChanges(ctx context.Context, args PublishedSearchArgs, now time.Time, score PublishedChangeScorer) error {
	if args.Code != "local" || !args.LocalChanges || args.EditionEvent != uuid.Nil {
		return ErrIncomingMatchConflict
	}
	return runEditionTx(ctx, repository.db, nil, func(tx bun.Tx, attempt *editionAttempt) error {
		attempt.now = now
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		if err := lockPublishedCatalog(ctx, tx, args, nil); err != nil {
			return err
		}
		batch, err := readPublishedLocalBatch(ctx, tx, args, now, false)
		if err != nil {
			return err
		}
		attempt.pending = batch.Pending
		ids := batch.IDs
		if len(ids) != 0 && batch.Incumbent != uuid.Nil {
			ids = append(slices.Clone(ids), batch.Incumbent)
			slices.SortFunc(ids, compareMatchingUUIDs)
		}
		var album PublishedAlbum
		var result PublishedSearchResult
		if len(ids) != 0 {
			if err := lockMatchingLocalCatalogEvidenceTx(ctx, tx, ids, false); err != nil {
				return err
			}
			snapshot, err := readMatchingLocalSelectionSnapshotTx(ctx, tx, ids)
			if err != nil {
				return err
			}
			album, err = readPublishedCurrent(ctx, tx, args.ReleaseID)
			if err != nil {
				return err
			}
			album.Snapshot.Source.ProviderID = localProviderID
			album.Snapshot.Releases = snapshot.Releases
			for _, row := range snapshot.Releases {
				if row.ID == batch.Incumbent {
					album.CurrentKey = row.ProviderKey
				}
			}
			result, err = attempt.score(ctx, tx, args, MusicBrainzEditionDelta{}, album, score)
			if err != nil {
				return err
			}
			if result.Target != uuid.Nil && !slices.Contains(ids, result.Target) {
				return ErrIncomingMatchConflict
			}
		}
		var change secondaryReplacement
		if len(ids) != 0 && batch.Incumbent != uuid.Nil {
			change, err = result.replacement(album)
			if err != nil || change.old != batch.Incumbent {
				return ErrIncomingMatchConflict
			}
			err = change.lock(ctx, tx, args.ReleaseID, localProviderID)
		} else {
			err = lockPublishedDestination(ctx, tx, args.ReleaseID, localProviderID, result.Target)
		}
		if err != nil {
			return err
		}
		// Never wait for a Save while holding CURRENT. If the writer has
		// already committed, the separate read below sees its new releases.
		if batch.Artists != "{}" && batch.Artists != batch.Reviewed {
			var acquired []bool
			if err := tx.NewRaw(`SELECT pg_try_advisory_xact_lock(hashtext('published-local-artist'),hashtext(id::text))
				FROM unnest(?::uuid[]) AS artist(id) WHERE NOT (id=ANY(?::uuid[])) ORDER BY id`,
				batch.Artists, batch.Reviewed).Scan(ctx, &acquired); err != nil {
				return err
			}
			if slices.Contains(acquired, false) {
				return ErrIncomingMatchConflict
			}
		}
		current, err := readPublishedLocalBatch(ctx, tx, args, now, true)
		if err != nil {
			return err
		}
		if current.Pending != batch.Pending || current.Reviewed != batch.Reviewed || current.Manual != batch.Manual ||
			current.Bindings != batch.Bindings || current.Incumbent != batch.Incumbent || !slices.Equal(batch.IDs, current.IDs) {
			return ErrIncomingMatchConflict
		}
		if len(ids) != 0 {
			if err := validatePublishedInputs(ctx, tx, args.ReleaseID, album); err != nil {
				return err
			}
			if batch.Incumbent == uuid.Nil {
				err = addPublishedBindings(ctx, tx, args, localProviderID, album, result)
			} else {
				err = change.apply(ctx, tx, args, localProviderID, album.Snapshot)
			}
			if err != nil {
				return err
			}
		}
		err = writeCurrentMatchingRow(ctx, tx, "consume published Local changes",
			`UPDATE catalog_search_schedule SET pending_local_editions='{}',delivery_id=NULL,retry_after=NULL,
			reviewed_artist_keys=?::text[]
			WHERE release_id=? AND code='local' AND delivery_id=? AND pending_local_editions=?::jsonb AND reviewed_artist_keys=?::text[]`,
			batch.Artists, args.ReleaseID, args.DeliveryID, batch.Pending, batch.Reviewed)
		if errors.Is(err, errMatchingClaimLost) {
			return ErrIncomingMatchConflict
		}
		return err
	})
}
