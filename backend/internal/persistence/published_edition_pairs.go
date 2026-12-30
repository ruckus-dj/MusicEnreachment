package persistence

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

// A missing pair has no track binding to follow. Start from the accepted
// release edges and keep only automatic secondary editions with CURRENT gaps.
func publishedDependencyEditions(ctx context.Context, tx bun.Tx, source ProviderSource, root ProviderSourceEntity) ([]catalogdb.MatchingRelease, error) {
	var recording, artist string
	if root.Kind == "recording" {
		recording = root.ProviderKey
	} else {
		artist = root.ProviderKey
	}
	var keys []string
	err := tx.NewRaw(`SELECT DISTINCT b.binding_provider_key FROM (`+publishedDependencyTracks+`) edge
		JOIN provider_local_release b ON b.provider_id=edge.provider_id AND b.provider_release_id=edge.release_id
		JOIN metadata_edition d ON d.release_id=b.local_release_id AND d.position_id IS NULL AND d.provider_release_id<>b.provider_release_id
		JOIN release_track r ON r.release_id=d.release_id
		JOIN track_publication t ON t.position_id=r.id
		JOIN publication_namespace_state n ON n.singleton AND n.output_epoch=t.epoch
		WHERE b.method='automatic' AND NOT EXISTS (SELECT FROM provider_local_track link
			WHERE link.provider_id=b.provider_id AND link.local_track_id=r.track_id)
		ORDER BY b.binding_provider_key`, source.ID, recording, artist != "", artist).Scan(ctx, &keys)
	if err != nil {
		return nil, err
	}
	var editions []catalogdb.MatchingRelease
	for _, key := range keys {
		snapshot, err := readCanonicalMatchingProjection(ctx, tx, source.Endpoint, source.ConfigurationIdentity, []string{key}, nil, false, false)
		if errors.Is(err, ErrMatchingCanonicalGraphUnavailable) {
			// Retain the key so a repaired Recording can reopen this gap.
			editions = append(editions, catalogdb.MatchingRelease{ProviderKey: key})
			continue
		}
		if err != nil {
			return nil, err
		}
		editions = append(editions, snapshot.Releases...)
	}
	return editions, nil
}

func refreshEditionPairs(ctx context.Context, tx bun.Tx, source ProviderSource, ticket ProviderRefreshTicket, editions []catalogdb.MatchingRelease) error {
	for _, before := range editions {
		snapshot, err := readCanonicalMatchingProjection(ctx, tx, source.Endpoint, source.ConfigurationIdentity, []string{before.ProviderKey}, nil, false, false)
		if errors.Is(err, ErrMatchingCanonicalGraphUnavailable) {
			continue
		}
		if err != nil {
			return err
		}
		after := snapshot.Releases[0]
		if before.ID != uuid.Nil && slices.EqualFunc(before.Tracks, after.Tracks, func(a, b catalogdb.MatchingReleaseTrack) bool {
			return a.ID == b.ID && !matchingTrackInputsChanged(a, b)
		}) {
			continue
		}
		for _, ref := range snapshot.CanonicalDependencies.Entities {
			if ref.Kind == "release" {
				if err := schedulePublishedEditionPairs(ctx, tx, after.ID, ticket, after.ProviderKey, ref.ContentRevision, ticket.recordingIdentity != nil); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// One secondary edition per album and catalog. Only a change to that
// edition can replace the event, independently of artist and search clocks.
func requestPublishedEditionPairs(ctx context.Context, tx bun.Tx, id uuid.UUID, ticket ProviderRefreshTicket, key string, revision int64) error {
	return schedulePublishedEditionPairs(ctx, tx, id, ticket, key, revision, false)
}

func schedulePublishedEditionPairs(ctx context.Context, tx bun.Tx, id uuid.UUID, ticket ProviderRefreshTicket, key string, revision int64, catalogMatchLookup bool) error {
	// Local has no content revision. Invalidate the previous event under
	// the writer lock even if no CURRENT position still needs a pair.
	if ticket.ProviderID == localProviderID {
		if _, err := tx.ExecContext(ctx, `UPDATE catalog_search_schedule SET
			delivery_id=CASE WHEN NOT edition_reserved THEN delivery_id END,
			retry_after=CASE WHEN NOT edition_reserved THEN retry_after END,
			edition_reserved=false,edition_event=NULL,edition_id=NULL
			WHERE code='local' AND edition_id=?`, id); err != nil {
			return err
		}
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO catalog_search_schedule AS s
		(release_id,code,first_seen_at,edition_event,edition_id,edition_source_id,edition_configuration,edition_revision)
		SELECT target.release_id,p.code,pub.first_at,?,b.provider_release_id,
			NULLIF(?::uuid,?),NULLIF(?,''),NULLIF(?::bigint,0)
		FROM provider_local_release b JOIN provider p ON p.id=b.provider_id
		JOIN metadata_edition target ON target.release_id=b.local_release_id AND target.position_id IS NULL
			AND target.provider_release_id<>b.provider_release_id
		JOIN LATERAL (
			SELECT min(t.validated_at) AS first_at FROM release_track r
			JOIN track_publication t ON t.position_id=r.id
			JOIN publication_namespace_state n ON n.singleton AND n.output_epoch=t.epoch
			LEFT JOIN provider_local_track link ON link.provider_id=b.provider_id AND link.local_track_id=r.track_id
			WHERE r.release_id=target.release_id HAVING bool_or(link.local_track_id IS NULL)
		) pub ON pub.first_at IS NOT NULL
		WHERE b.provider_id=? AND b.method='automatic' AND (
			(p.code='local' AND b.provider_release_id=?) OR (p.code='musicbrainz' AND b.binding_provider_key=?))
		ON CONFLICT (release_id,code) DO UPDATE SET
			delivery_id=CASE WHEN NOT s.edition_reserved THEN s.delivery_id END,
			mb_river_job_id=CASE WHEN NOT s.edition_reserved THEN s.mb_river_job_id END,
			retry_after=CASE WHEN NOT s.edition_reserved THEN s.retry_after END,
			edition_score_outcomes=s.edition_score_outcomes-'wait:pairs',
			edition_reserved=false,edition_event=excluded.edition_event,
			edition_id=excluded.edition_id,edition_source_id=excluded.edition_source_id,
			edition_configuration=excluded.edition_configuration,edition_revision=excluded.edition_revision`,
		uuid.New(), ticket.ProviderSourceID, uuid.Nil, ticket.ConfigurationIdentity, revision, ticket.ProviderID, id, key)
	if err == nil && catalogMatchLookup {
		// Use the actual M19 eligibility query, including the CURRENT gaps.
		// Roll back the event and graph together, preserving any prior event.
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 0 {
			return ErrCatalogMatchRefreshRequired
		}
	}
	return err
}

const publishedEditionPairsFrom = `
	FROM provider_local_release b JOIN metadata_edition d ON d.release_id=b.local_release_id
	WHERE s.edition_event IS NOT NULL AND COALESCE(policy.enabled,true)
	AND b.local_release_id=s.release_id AND b.provider_id=p.id AND b.provider_release_id=s.edition_id
	AND b.method='automatic' AND d.position_id IS NULL AND d.provider_release_id<>b.provider_release_id
	AND EXISTS (SELECT FROM release_track r JOIN track_publication t ON t.position_id=r.id
		JOIN publication_namespace_state n ON n.singleton AND n.output_epoch=t.epoch
		WHERE r.release_id=s.release_id)`

type publishedEditionChange struct {
	ProviderID, EditionID, ChosenID uuid.UUID
	Key, Endpoint                   string
	Revision                        int64
	Pinned                          bool
}

func readPublishedEditionChange(ctx context.Context, tx bun.Tx, args PublishedSearchArgs, now time.Time) (publishedEditionChange, error) {
	var change publishedEditionChange
	source, identity := args.sourceFields()
	err := tx.NewRaw(`SELECT p.id AS provider_id,s.edition_id,edition.*,
		COALESCE(src.endpoint,'') AS endpoint,COALESCE(s.edition_revision,0) AS revision
		FROM catalog_search_schedule s JOIN provider p ON p.code=s.code LEFT JOIN catalog_policy policy ON policy.code=p.code
		LEFT JOIN provider_source src ON src.id=s.edition_source_id AND src.provider_id=p.id
		CROSS JOIN LATERAL (SELECT b.binding_provider_key AS key,d.provider_release_id AS chosen_id,d.pinned`+publishedEditionPairsFrom+`) edition
		WHERE s.release_id=? AND s.code=? AND s.edition_reserved AND s.delivery_id=? AND s.retry_after>? AND s.edition_event=?
		AND s.edition_source_id IS NOT DISTINCT FROM ? AND s.edition_configuration IS NOT DISTINCT FROM ?`,
		args.ReleaseID, args.Code, args.DeliveryID, now, args.EditionEvent, source, identity).Scan(ctx, &change)
	if errors.Is(err, sql.ErrNoRows) {
		return change, ErrIncomingMatchConflict
	}
	return change, err
}

func (change publishedEditionChange) snapshot(ctx context.Context, tx bun.Tx, args PublishedSearchArgs) (ProviderMatchingSnapshot, error) {
	var snapshot ProviderMatchingSnapshot
	if args.Code == "local" {
		ids := []uuid.UUID{change.EditionID}
		if err := lockMatchingLocalCatalogEvidenceTx(ctx, tx, ids, false); err != nil {
			return snapshot, err
		}
		local, err := readMatchingLocalSelectionSnapshotTx(ctx, tx, ids)
		snapshot.Source.ProviderID = localProviderID
		snapshot.Releases = local.Releases
		return snapshot, err
	}
	snapshot, err := readCanonicalMatchingProjection(ctx, tx, change.Endpoint, args.ConfigurationIdentity, []string{change.Key}, nil, true, false)
	if err != nil {
		return snapshot, err
	}
	deps := snapshot.CanonicalDependencies
	if deps == nil || snapshot.Source.ID != args.SourceID {
		return snapshot, ErrIncomingMatchConflict
	}
	for _, ref := range deps.Entities {
		if ref.Kind == "release" && ref.ContentRevision != change.Revision || ref.Kind == "recording" && ref.Absent {
			return snapshot, ErrIncomingMatchConflict
		}
	}
	return snapshot, nil
}

// Lock evidence before CURRENT and take the schedule lock last. A later
// edition revision invalidates the entire write, including its acknowledgement.
func (repository *ProviderCacheRepository) ReviewPublishedEditionPairs(ctx context.Context, args PublishedSearchArgs, now time.Time, score PublishedChangeScorer) error {
	return runEditionTx(ctx, repository.db, nil, func(tx bun.Tx, attempt *editionAttempt) error {
		attempt.now = now
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		if err := lockPublishedCatalog(ctx, tx, args, nil); err != nil {
			return err
		}
		change, err := readPublishedEditionChange(ctx, tx, args, now)
		if err != nil {
			return err
		}
		snapshot, err := change.snapshot(ctx, tx, args)
		if errors.Is(err, ErrMatchingCanonicalGraphUnavailable) {
			return ErrIncomingMatchConflict
		}
		if err != nil {
			return err
		}
		if snapshot.Source.ProviderID != change.ProviderID || len(snapshot.Releases) != 1 || snapshot.Releases[0].ID != change.EditionID {
			return ErrIncomingMatchConflict
		}
		album, err := readPublishedCurrent(ctx, tx, args.ReleaseID)
		if err != nil {
			return err
		}
		album.Snapshot = snapshot
		result, err := attempt.score(ctx, tx, args, MusicBrainzEditionDelta{}, album, score)
		if err != nil {
			return err
		}
		if result.Target != uuid.Nil && result.Target != change.EditionID {
			return ErrIncomingMatchConflict
		}
		tracks, err := result.bindingTargets(album)
		if err != nil {
			return err
		}
		if deps := snapshot.CanonicalDependencies; deps != nil {
			if err := validateMatchingCanonicalDependenciesTx(ctx, tx, *deps); err != nil {
				if errors.Is(err, ErrMatchingCanonicalDependenciesStale) {
					return ErrIncomingMatchConflict
				}
				return err
			}
		}
		if err := lockPublishedDestination(ctx, tx, args.ReleaseID, change.ProviderID, change.EditionID); err != nil {
			return err
		}
		current, err := readPublishedEditionChange(ctx, tx, args, now)
		if err != nil {
			return err
		}
		if current != change {
			return ErrIncomingMatchConflict
		}
		if err := validatePublishedInputs(ctx, tx, args.ReleaseID, album); err != nil {
			return err
		}
		if len(tracks) != 0 {
			if err := insertPublishedBindings(ctx, tx, args, change.ProviderID, change.EditionID, tracks); err != nil {
				return err
			}
		}
		err = writeCurrentMatchingRow(ctx, tx, "consume published edition change",
			`UPDATE catalog_search_schedule SET delivery_id=NULL,mb_river_job_id=NULL,retry_after=NULL,edition_reserved=false,edition_event=NULL,
			edition_id=NULL,edition_source_id=NULL,edition_configuration=NULL,edition_revision=NULL
			WHERE release_id=? AND code=? AND delivery_id=? AND edition_event=?`,
			args.ReleaseID, args.Code, args.DeliveryID, args.EditionEvent)
		if errors.Is(err, errMatchingClaimLost) {
			return ErrIncomingMatchConflict
		}
		return err
	})
}

// The caller holds CURRENT, album authority and the automatic track lock.
// Existing pairs on either side are final, including those outside CURRENT.
func publishedPairFree(ctx context.Context, tx bun.Tx, position, provider, entity uuid.UUID) (bool, error) {
	var free bool
	err := tx.NewRaw(`SELECT EXISTS (
		SELECT FROM release_track r JOIN local_release a ON a.id=r.release_id
		JOIN local_track track ON track.id=r.track_id
		LEFT JOIN local_recording recording ON recording.id=r.recording_id
		WHERE r.id=? AND NOT `+matchingManualMetadataSQL+`
		AND NOT EXISTS (SELECT FROM track_source s WHERE s.track_id=r.track_id AND s.selected AND s.decision_method='manual')
		AND NOT EXISTS (SELECT FROM position_source_authority x WHERE x.position_id=r.id AND x.mode='manual')
		AND NOT EXISTS (SELECT FROM release_track other WHERE other.track_id=r.track_id AND other.id<>r.id)
		AND NOT EXISTS (SELECT FROM provider_local_track link WHERE link.provider_id=?
			AND (link.local_track_id=r.track_id OR link.provider_track_id=?)))`, position, provider, entity).Scan(ctx, &free)
	return free, err
}
