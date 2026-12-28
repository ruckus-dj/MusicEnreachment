package persistence

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

var errPublishedCatalogBusy = fmt.Errorf("catalog promotion waiting for publication: %w", ErrIncomingMatchConflict)

type publishedCatalogPosition struct {
	PositionID uuid.UUID
	TrackID    uuid.UUID
	Overridden bool
}

// A previously occupied pair counts only if it passed this scoring round
// and still points at exactly the same track on the candidate edition.
func uncoveredPublishedPositions(current []publishedCatalogPosition, tracks map[uuid.UUID]uuid.UUID) []uuid.UUID {
	counts := make(map[uuid.UUID]int, len(tracks))
	for _, track := range tracks {
		counts[track]++
	}
	var lost []uuid.UUID
	for _, row := range current {
		if row.Overridden || row.TrackID == uuid.Nil || counts[row.TrackID] != 1 || tracks[row.PositionID] != row.TrackID {
			lost = append(lost, row.PositionID)
		}
	}
	return lost
}

// readCatalogPolicies orders both catalogs by priority, MusicBrainz first on ties.
func publishedCatalogPreferred(policies []CatalogPolicy, current, candidate string) bool {
	return len(policies) == 2 && policies[0].Enabled && policies[0].Code == candidate && policies[1].Code == current
}

// The search already holds policy, destination, CURRENT and authority locks.
// Rank even a disabled incumbent: disabling it cannot promote a lower catalog.
func promotePublishedCatalog(ctx context.Context, tx bun.Tx, args PublishedSearchArgs, current metadataEdition, target uuid.UUID, tracks map[uuid.UUID]uuid.UUID) error {
	policies, err := readCatalogPolicies(ctx, tx)
	if err != nil {
		return err
	}
	if !publishedCatalogPreferred(policies, current.Code, args.Code) {
		return nil
	}
	id := args.ReleaseID
	// A partial score is an intermediate discovery, not a failed switch.
	// Leave it open to a later fill without locking either projection.
	// lockMatchingAlbumRows holds FOR UPDATE on the album and every
	// release_track. Their immediate FKs fence new positions and attempts.
	// An in-flight first publication has no CURRENT row to join against.
	var eligible, publishing bool
	if err := tx.NewRaw(`SELECT d.admitted AND (`+acceptedEditionBoundSQL+`)
		AND NOT `+matchingEditionGuardSQL+` AND NOT (`+activeAlbumReviewSQL+`)
		AND (SELECT count(*) FROM release_track r JOIN track_publication p ON p.position_id=r.id
			JOIN publication_namespace_state n ON n.singleton AND n.output_epoch=p.epoch
			WHERE r.release_id=album.id)=?
		AND NOT EXISTS (SELECT FROM metadata_edition WHERE release_id=album.id AND pinned)
		AND NOT EXISTS (`+matchingManualSourcesSQL+`),
		EXISTS (SELECT FROM track_publication_attempt t JOIN release_track r ON r.id=t.position_id
			JOIN publication_namespace_state n ON n.singleton AND n.output_epoch=t.epoch
			WHERE r.release_id=album.id)
		FROM local_release album JOIN metadata_edition d ON d.release_id=album.id AND d.position_id IS NULL
		WHERE album.id=? AND d.provider_release_id=?`, len(tracks), id, id, id, current.ProviderReleaseID).
		Scan(ctx, &eligible, &publishing); err != nil || !eligible {
		return err
	}
	if publishing {
		// Roll back the new bindings together with the event acknowledgement.
		return errPublishedCatalogBusy
	}

	source, available, err := lockPublishedProjectionSource(ctx, tx, args.Code)
	if err != nil {
		return err
	}
	ids := []uuid.UUID{id}
	if err := lockCatalogPriorityAlbums(ctx, tx, ids, source.ID); err != nil {
		return err
	}
	var positions []publishedCatalogPosition
	if err := tx.NewRaw(`SELECT p.position_id,b.provider_track_id AS track_id,
		`+matchingManualOverrideSQL+` AS overridden
		`+albumSnapshotFromSQL+`
		LEFT JOIN provider_local_track b ON b.local_track_id=r.track_id AND b.binding_release_id=?
		WHERE a.id=? ORDER BY p.position_id`, target, id).Scan(ctx, &positions); err != nil {
		return err
	}
	if lost := uncoveredPublishedPositions(positions, tracks); len(lost) != 0 {
		return recordAlbumReview(ctx, tx, id, "replacement_blocked", lost...)
	}
	if len(positions) == 0 || len(positions) != len(tracks) {
		return ErrIncomingMatchConflict
	}
	fence := catalogCardFence{sourceID: source.ID, missing: make(map[graphIdentity]bool)}
	if available {
		if err := fence.lock(ctx, tx, source, ids); err != nil {
			return err
		}
	}
	var plan catalogSelectionPlan
	err = reconcileAlbumSelection(ctx, tx, id, albumPolicySwitch, source, &plan)
	if errors.Is(err, ErrPublicationAdmissionConflict) || errors.Is(err, ErrLocalOutputUnconfirmed) {
		return recordAlbumReview(ctx, tx, id, "replacement_blocked")
	}
	if err != nil {
		return err
	}
	album := CatalogPriorityAlbum{
		ReleaseID: id,
		Current:   &BoundMetadataEdition{Code: current.Code, ProviderReleaseID: current.ProviderReleaseID},
		Proposed:  &BoundMetadataEdition{Code: args.Code, ProviderReleaseID: target},
	}
	if err := applyCatalogPriority(ctx, tx, album, source, plan); err != nil {
		return err
	}
	return fence.verify(ctx, tx)
}

func lockPublishedProjectionSource(ctx context.Context, tx bun.Tx, code string) (catalogdb.Source, bool, error) {
	// Local scoring does not need the configured MusicBrainz source, but
	// projecting a Local recording can use its cards. Avoid waiting in reverse
	// lock order after acquiring CURRENT.
	if code == "local" {
		var locked bool
		if err := tx.NewRaw(`SELECT pg_try_advisory_xact_lock_shared(hashtext('musicbrainz-config'))`).Scan(ctx, &locked); err != nil {
			return catalogdb.Source{}, false, err
		}
		if !locked {
			return catalogdb.Source{}, false, ErrMatchingLocalCatalogLocked
		}
	}
	var mb uuid.UUID
	if err := tx.NewRaw(`SELECT id FROM provider WHERE code='musicbrainz'`).Scan(ctx, &mb); err != nil {
		return catalogdb.Source{}, false, err
	}
	if err := tryLockProviderProjectionMembership(ctx, tx, mb); err != nil {
		return catalogdb.Source{}, false, err
	}
	return CatalogMusicBrainzSource(ctx, tx)
}
