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

const artistReviewFrom = ` FROM (` + publishedArtistTargetsSQL + `) target
	JOIN provider_artist_discography list ON list.provider_id=target.provider_id
		AND list.artist_mbid::text=target.artist_mbid
	LEFT JOIN provider_local_release incumbent ON incumbent.local_release_id=target.release_id
		AND incumbent.provider_id=target.provider_id
	LEFT JOIN catalog_search_schedule schedule ON schedule.code='musicbrainz'
		AND schedule.release_id=target.release_id
	WHERE list.provider_source_id=? AND list.configuration_identity=?
	AND (incumbent.provider_release_id IS NULL OR incumbent.method='automatic')
	AND list.content_revision>0 AND list.last_verified_at IS NOT NULL`

const reviewedArtistSQL = `COALESCE(schedule.source_id=list.provider_source_id
	AND schedule.configuration_identity=list.configuration_identity
	AND target.artist_mbid=ANY(schedule.reviewed_artist_keys),false)`

// The first comparison belongs to the album/artist pair, not the list. An
// artist binding can appear long after another album populated the cache.
func (repository *ProviderCacheRepository) ReviewInitialArtist(ctx context.Context, source AutomaticFallbackProviderSource, now time.Time, score PublishedChangeScorer) error {
	var target artistTarget
	delta := MusicBrainzEditionDelta{Kind: "artist"}
	err := repository.db.NewRaw(`SELECT target.release_id,target.artist_mbid,list.content_revision,
		COALESCE(incumbent.binding_provider_key,'')`+artistReviewFrom+`
		AND list.pending_release_mbids='[]' AND NOT `+reviewedArtistSQL+`
		ORDER BY hashtextextended(target.release_id::text || target.artist_mbid, ?) LIMIT 1`,
		source.ID, source.ConfigurationIdentity, now.Unix()/60).Scan(ctx, &target.ReleaseID, &delta.ListMBID, &delta.Revision, &target.CurrentKey)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = repository.reviewArtistAlbum(ctx, source, target, delta, score)
	if PublishedEditionPending(err) {
		return nil
	}
	return err
}

// Only the first comparison reads the complete list. Missing projections
// resume existing enrichment, without restarting a live cursor on every sweep.
func initialArtistKeys(ctx context.Context, tx bun.Tx, source AutomaticFallbackProviderSource, delta MusicBrainzEditionDelta) ([]string, error) {
	var row struct {
		Keys           []string `bun:"release_mbids"`
		Missing, Renew bool
	}
	err := tx.NewRaw(`SELECT release_mbids, EXISTS (
			SELECT FROM jsonb_array_elements_text(d.release_mbids) AS key(mbid)
			WHERE NOT EXISTS (SELECT FROM provider_source_entity
				WHERE provider_source_id=d.provider_source_id AND entity_kind='release' AND provider_key=key.mbid
				AND content_revision>0 AND `+directReleaseTracksSQL+`)) AS missing,
		EXISTS (SELECT FROM provider_musicbrainz_enrichment
			WHERE provider_source_id=d.provider_source_id AND configuration_identity=d.configuration_identity
			AND predecessor_kind='discography' AND predecessor_mbid=d.artist_mbid
			AND content_revision=d.content_revision AND outstanding_deliveries='{}'::jsonb
			AND settled_at<=now()-? * interval '1 second') AS renew
		FROM provider_artist_discography d WHERE provider_source_id=? AND configuration_identity=?
		AND artist_mbid=? AND content_revision=? FOR UPDATE OF d`,
		musicBrainzTTLFailurePause.Seconds(), source.ID, source.ConfigurationIdentity, delta.ListMBID, delta.Revision).Scan(ctx, &row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrIncomingMatchConflict
	}
	if err != nil || !row.Missing {
		return row.Keys, err
	}
	artist, err := uuid.Parse(delta.ListMBID)
	if err != nil {
		return nil, err
	}
	if err := recordMusicBrainzEnrichmentIntentTx(ctx, tx, source.ID, source.ConfigurationIdentity, musicBrainzEnrichmentDiscography, artist, delta.Revision, row.Renew); err != nil {
		return nil, err
	}
	return nil, ErrMatchingRecordingCardsUnavailable
}

type artistTarget struct {
	ReleaseID  uuid.UUID
	Reviewed   bool
	CurrentKey string
}

// Positive bindings are durable per album. A negative decision remains
// provisional until all targets have been checked and the list can be ACKed.
func (repository *ProviderCacheRepository) reviewArtistAlbum(ctx context.Context, source AutomaticFallbackProviderSource, target artistTarget, delta MusicBrainzEditionDelta, score PublishedChangeScorer) (*artistMiss, error) {
	id := target.ReleaseID
	args := PublishedSearchArgs{ReleaseID: id, Code: "musicbrainz", SourceID: source.ID, ConfigurationIdentity: source.ConfigurationIdentity}
	var waiting bool
	var negative *artistMiss
	err := runEditionTx(ctx, repository.db, nil, func(tx bun.Tx, attempt *editionAttempt) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		if err := lockPublishedCatalog(ctx, tx, args, &source); err != nil {
			return err
		}
		if err := CheckCatalogEnabled(ctx, tx, args.Code); err != nil {
			if errors.Is(err, ErrCatalogDisabled) {
				return ErrIncomingMatchConflict
			}
			return err
		}
		eligible := func() error {
			var ok bool
			err := tx.NewRaw(`SELECT EXISTS (SELECT 1`+artistReviewFrom+`
				AND target.release_id=? AND target.artist_mbid=? AND list.content_revision=?
				AND COALESCE(incumbent.binding_provider_key,'')=?
				AND `+reviewedArtistSQL+`=? AND (list.pending_release_mbids='[]')=?)`,
				source.ID, source.ConfigurationIdentity, id, delta.ListMBID, delta.Revision, target.CurrentKey, target.Reviewed, len(delta.Keys) == 0).Scan(ctx, &ok)
			if err == nil && !ok {
				return ErrIncomingMatchConflict
			}
			return err
		}
		keys := delta.Keys
		var err error
		if len(delta.Keys) != 0 {
			if err := delta.lockPending(ctx, tx, source.ID, source.ConfigurationIdentity); err != nil {
				return err
			}
		}
		if !target.Reviewed {
			keys, err = initialArtistKeys(ctx, tx, source, delta)
		}
		// A competing review can commit its mark while we wait for the list.
		// Read eligibility in a fresh statement after acquiring the row lock.
		if err != nil && err != ErrMatchingRecordingCardsUnavailable {
			return err
		}
		if eligibilityErr := eligible(); eligibilityErr != nil {
			return eligibilityErr
		}
		if target.CurrentKey != "" && len(keys) != 0 {
			keys = append(keys, target.CurrentKey)
			slices.Sort(keys)
			keys = slices.Compact(keys)
			if len(keys) == 1 {
				keys = nil
			}
		}
		if err == nil && len(keys) != 0 {
			err = ensurePublishedRecordings(ctx, tx, source.ID, source.ConfigurationIdentity, keys)
		}
		if err == ErrMatchingRecordingCardsUnavailable {
			waiting = true
			return nil
		}
		if err != nil {
			return err
		}
		album, err := readPublishedCurrent(ctx, tx, id)
		if err != nil {
			return err
		}
		var result PublishedSearchResult
		album.CurrentKey = target.CurrentKey
		if len(keys) > 0 {
			album.Snapshot, err = readCanonicalMatchingProjection(ctx, tx, source.Endpoint, source.ConfigurationIdentity, keys, nil, true, false)
			if err != nil {
				return err
			}
			if album.Snapshot.CanonicalDependencies == nil || album.Snapshot.Source.ID != source.ID || len(album.Snapshot.Releases) != len(keys) {
				return ErrIncomingMatchConflict
			}
			result, err = attempt.score(ctx, tx, args, delta, album, score)
			if err != nil {
				return err
			}
			if err := validateMatchingCanonicalDependenciesTx(ctx, tx, *album.Snapshot.CanonicalDependencies); err != nil {
				return err
			}
		}
		var change secondaryReplacement
		if target.CurrentKey != "" && len(keys) != 0 {
			change, err = result.replacement(album)
			if err != nil {
				return err
			}
			err = change.lock(ctx, tx, id, source.ProviderID)
		} else {
			err = lockPublishedDestination(ctx, tx, id, source.ProviderID, result.Target)
		}
		if err != nil {
			return err
		}
		if err := eligible(); err != nil {
			return err
		}
		if err := validatePublishedInputs(ctx, tx, id, album); err != nil {
			return err
		}
		if target.CurrentKey != "" {
			if err := change.apply(ctx, tx, args, source.ProviderID, album.Snapshot); err != nil {
				return err
			}
			return rememberArtist(ctx, tx, source, id, delta.ListMBID)
		}
		tracks, err := result.bindingTargets(album)
		if err != nil {
			return err
		}
		var occupied, owner uuid.UUID
		if len(tracks) != 0 {
			owner, err = publishedEditionOwner(ctx, tx, source.ProviderID, result.Target)
			if err != nil {
				return err
			}
			if owner == uuid.Nil || owner == id {
				if err := insertPublishedBindings(ctx, tx, args, source.ProviderID, result.Target, tracks); err != nil || target.Reviewed {
					return err
				}
				return rememberArtist(ctx, tx, source, id, delta.ListMBID)
			}
			occupied = result.Target
			attempt.keepPairs = len(delta.Keys) != 0
		}
		if len(delta.Keys) == 0 {
			return rememberArtist(ctx, tx, source, id, delta.ListMBID)
		}
		album.Snapshot = ProviderMatchingSnapshot{CanonicalDependencies: album.Snapshot.CanonicalDependencies}
		negative = &artistMiss{album: album, occupied: occupied, owner: owner}
		return nil
	})
	if err == nil && waiting {
		return nil, ErrMatchingRecordingCardsUnavailable
	}
	return negative, err
}

func rememberArtist(ctx context.Context, tx bun.Tx, source AutomaticFallbackProviderSource, id uuid.UUID, mbid string) error {
	// Serialize the mark with deletion. A subsequent insert clears this key,
	// including when the artist returns before the next sweep.
	var bound uuid.UUID
	err := tx.NewRaw(`SELECT b.provider_artist_id FROM release_artist a JOIN provider_local_artist b
		ON b.local_artist_id=a.artist_id WHERE a.release_id=? AND b.provider_id=? AND b.binding_provider_key=?
		LIMIT 1 FOR SHARE OF a,b`, id, source.ProviderID, mbid).Scan(ctx, &bound)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrIncomingMatchConflict
	}
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO catalog_search_schedule AS s
		(release_id,code,source_id,configuration_identity,reviewed_artist_keys,first_seen_at)
		SELECT target.release_id,'musicbrainz',?,?,ARRAY[?]::text[],(`+firstPublishedAtSQL+`)
		FROM (SELECT ?::uuid AS release_id) target WHERE true
		ON CONFLICT (release_id,code) DO UPDATE SET source_id=excluded.source_id,
		configuration_identity=excluded.configuration_identity,
		delivery_id=CASE WHEN s.edition_reserved THEN s.delivery_id END,
		mb_river_job_id=NULL,
		retry_after=CASE WHEN s.edition_reserved THEN s.retry_after END,
		reviewed_artist_keys=CASE WHEN s.source_id=excluded.source_id AND s.configuration_identity=excluded.configuration_identity
			THEN array_append(array_remove(s.reviewed_artist_keys,?::text),?::text)
			ELSE excluded.reviewed_artist_keys END`, source.ID, source.ConfigurationIdentity, mbid, id, mbid, mbid)
	return err
}

func artistTargets(ctx context.Context, db bun.IDB, source AutomaticFallbackProviderSource, delta MusicBrainzEditionDelta) ([]artistTarget, error) {
	var targets []artistTarget
	err := db.NewRaw(`SELECT target.release_id,`+reviewedArtistSQL+` AS reviewed`+artistReviewFrom+`
		AND incumbent.provider_release_id IS NULL
		AND target.artist_mbid=? AND list.content_revision=? ORDER BY target.release_id`,
		source.ID, source.ConfigurationIdentity, delta.ListMBID, delta.Revision).Scan(ctx, &targets)
	return targets, err
}

// Called only after locking the destination and its existing binding.
func publishedEditionOwner(ctx context.Context, tx bun.Tx, provider, edition uuid.UUID) (uuid.UUID, error) {
	var owner uuid.UUID
	err := tx.NewRaw(`SELECT local_release_id FROM provider_local_release
		WHERE provider_id=? AND provider_release_id=?
		UNION SELECT release_id FROM metadata_edition WHERE provider_id=? AND provider_release_id=?`,
		provider, edition, provider, edition).Scan(ctx, &owner)
	if errors.Is(err, sql.ErrNoRows) {
		return uuid.Nil, nil
	}
	return owner, err
}

type artistMiss struct {
	album           PublishedAlbum
	occupied, owner uuid.UUID
}

type artistMisses map[artistTarget]*artistMiss

// ReviewUnboundArtists lets independent albums progress even when a failed
// incumbent blocks ACK. Negative decisions still require the normal ACK.
func (repository *ProviderCacheRepository) ReviewUnboundArtists(ctx context.Context, source AutomaticFallbackProviderSource, delta MusicBrainzEditionDelta, score PublishedChangeScorer) error {
	_, err := repository.reviewArtistDelta(ctx, source, delta, score)
	return err
}

func (repository *ProviderCacheRepository) reviewArtistDelta(ctx context.Context, source AutomaticFallbackProviderSource, delta MusicBrainzEditionDelta, score PublishedChangeScorer) (artistMisses, error) {
	targets, err := artistTargets(ctx, repository.db, source, delta)
	if err != nil {
		return nil, err
	}
	misses := make(artistMisses)
	err = processPublishedAlbums(ctx, targets, func(target artistTarget) error {
		miss, err := repository.reviewArtistAlbum(ctx, source, target, delta, score)
		if miss != nil {
			misses[target] = miss
		}
		return err
	})
	return misses, err
}

func (misses artistMisses) confirm(ctx context.Context, tx bun.Tx, source AutomaticFallbackProviderSource, delta MusicBrainzEditionDelta) error {
	targets, err := artistTargets(ctx, tx, source, delta)
	if err != nil {
		return err
	}
	if len(targets) != len(misses) {
		return ErrIncomingMatchConflict
	}
	var destinations publishedDestinations
	for _, target := range targets {
		miss := misses[target]
		if miss == nil {
			return ErrIncomingMatchConflict
		}
		if deps := miss.album.Snapshot.CanonicalDependencies; deps != nil {
			if err := validateMatchingCanonicalDependenciesTx(ctx, tx, *deps); err != nil {
				return err
			}
		}
		destinations.albums = append(destinations.albums, target.ReleaseID)
		destinations.editions = append(destinations.editions, miss.occupied)
	}
	if err := delta.lockDestinations(ctx, tx, source.ProviderID, destinations); err != nil {
		return err
	}
	for _, target := range targets {
		miss := misses[target]
		if miss.occupied != uuid.Nil {
			owner, err := publishedEditionOwner(ctx, tx, source.ProviderID, miss.occupied)
			if err != nil {
				return err
			}
			if owner != miss.owner {
				return ErrIncomingMatchConflict
			}
		}
		if err := validatePublishedInputs(ctx, tx, target.ReleaseID, miss.album); err != nil {
			return err
		}
	}
	current, err := artistTargets(ctx, tx, source, delta)
	if err != nil {
		return err
	}
	if !slices.Equal(targets, current) {
		return ErrIncomingMatchConflict
	}
	for _, target := range targets {
		if !target.Reviewed {
			if err := rememberArtist(ctx, tx, source, target.ReleaseID, delta.ListMBID); err != nil {
				return err
			}
		}
	}
	return nil
}
