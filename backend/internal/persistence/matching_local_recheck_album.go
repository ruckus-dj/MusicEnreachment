package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/uptrace/bun"
)

// ErrMatchingAlbumReview means the proposed replacement would lose coverage
// or override manual authority. Retain the incumbent with the provider evidence.
var ErrMatchingAlbumReview = errors.New("published album replacement requires review")

const matchingAlbumCurrentSQL = `SELECT EXISTS (
	SELECT 1 FROM release_track r JOIN track_publication p ON p.position_id=r.id
	JOIN publication_namespace_state n ON n.singleton AND n.output_epoch=p.epoch
	WHERE r.release_id=album.id
) FROM local_release album WHERE album.id=?`

// Freeze the set of positions and their CURRENT rows. The foreign keys
// require a key-share lock on the parent for new rows.
func lockMatchingAlbumCurrent(ctx context.Context, tx bun.Tx, releaseID uuid.UUID) (bool, error) {
	if err := lockMatchingAlbumRows(ctx, tx, []uuid.UUID{releaseID}); err != nil {
		return false, err
	}
	var published bool
	err := tx.NewRaw(matchingAlbumCurrentSQL, releaseID).Scan(ctx, &published)
	return published, err
}

func lockMatchingAlbumRows(ctx context.Context, tx bun.Tx, ids []uuid.UUID) error {
	return lockMatchingAlbumRowsWithWait(ctx, tx, ids, "", nil)
}

func lockMatchingAlbumRowsNowait(ctx context.Context, tx bun.Tx, ids []uuid.UUID) error {
	return lockMatchingAlbumRowsWithWait(ctx, tx, ids, " NOWAIT", ErrIncomingMatchConflict)
}

func lockMatchingAlbumRowsWithWait(ctx context.Context, tx bun.Tx, ids []uuid.UUID, wait string, missing error) error {
	return lockMatchingAlbumRowsForPlan(ctx, tx, ids, wait, missing, uuid.Nil)
}

func lockMatchingAlbumRowsForPlan(ctx context.Context, tx bun.Tx, ids []uuid.UUID, wait string, missing error, movingFrom uuid.UUID) error {
	// A writer must lock every requested parent before inserting fences.
	// Discovery callers without a fence handle disappearance on re-read.
	var locked []uuid.UUID
	if err := tx.NewRaw(`SELECT id FROM local_release WHERE id IN (?) ORDER BY id FOR UPDATE`+wait,
		bun.List(ids)).Scan(ctx, &locked); err != nil {
		publishedDestinationFailure(ctx, "local_release", err)
		return fmt.Errorf("lock matching album: %w", err)
	}
	if missing != nil && len(locked) != len(ids) {
		requested := make(map[uuid.UUID]struct{}, len(ids))
		for _, id := range ids {
			requested[id] = struct{}{}
		}
		if len(locked) != len(requested) {
			return missing
		}
	}
	positions := `SELECT id FROM release_track WHERE release_id IN (?)`
	args := []any{bun.List(ids)}
	if movingFrom != uuid.Nil {
		// Keep predecessor keys stable but allow ordinary writes during planning.
		// Upgrade every other position now. The final album guard upgrades the
		// predecessors too, before the CURRENT, authority and slot proofs repeat.
		if _, err := tx.ExecContext(ctx, positions+` ORDER BY id FOR KEY SHARE`+wait, bun.List(ids)); err != nil {
			publishedDestinationFailure(ctx, "release_track", err)
			return fmt.Errorf("lock matching album: %w", err)
		}
		positions += ` AND (release_id<>? OR NOT EXISTS (
			SELECT FROM track_publication p WHERE p.position_id=release_track.id))`
		args = append(args, movingFrom)
	}
	if _, err := tx.ExecContext(ctx, positions+` ORDER BY id FOR UPDATE`+wait, args...); err != nil {
		publishedDestinationFailure(ctx, "release_track", err)
		return fmt.Errorf("lock matching album: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `SELECT p.position_id FROM track_publication p JOIN release_track r ON r.id=p.position_id
		WHERE r.release_id IN (?) ORDER BY p.position_id FOR SHARE OF p`+wait, bun.List(ids)); err != nil {
		publishedDestinationFailure(ctx, "track_publication", err)
		return fmt.Errorf("lock matching album: %w", err)
	}
	return nil
}

func readMatchingAlbumPolicy(ctx context.Context, tx bun.Tx, releaseID uuid.UUID, target *MatchingLocalRecheckTarget, lock bool) error {
	if lock {
		if err := lockMatchingAlbumRowsNowait(ctx, tx, []uuid.UUID{releaseID}); err != nil {
			return matchingDestinationError(err)
		}
	}
	if err := tx.NewRaw(matchingAlbumCurrentSQL, releaseID).Scan(ctx, &target.Published); err != nil {
		return err
	}
	if target.Published {
		if err := tx.NewRaw(`SELECT p.position_id,p.generation FROM track_publication p
			JOIN release_track r ON r.id=p.position_id JOIN publication_namespace_state n ON n.singleton AND n.output_epoch=p.epoch
			WHERE r.release_id=? ORDER BY p.position_id`, releaseID).Scan(ctx, &target.publications); err != nil {
			return err
		}
	}
	var pendingReview bool
	if err := tx.NewRaw(`SELECT `+activeAlbumReviewSQL+` FROM local_release album WHERE album.id=?`, releaseID).Scan(ctx, &pendingReview); err != nil || pendingReview {
		return err
	}
	if lock {
		if err := lockMatchingCatalogPolicies(ctx, tx); err != nil {
			return fmt.Errorf("lock Local recheck catalog policy: %w", err)
		}
	}
	var policies []CatalogPolicy
	if err := tx.NewRaw(catalogPoliciesSQL+` ORDER BY d.code`).Scan(ctx, &policies); err != nil {
		return err
	}
	if len(policies) != 2 || policies[0].Code != "local" || policies[1].Code != "musicbrainz" {
		return ErrIncomingMatchConflict
	}
	target.MusicBrainzPreferred = matchingAlbumPrefersMusicBrainz(policies[1], policies[0]) ||
		!target.Published && !policies[0].Enabled && policies[1].Enabled
	return nil
}

func matchingAlbumPrefersMusicBrainz(mb, local CatalogPolicy) bool {
	return mb.Enabled && mb.Priority <= local.Priority
}

type matchingAlbumSource struct {
	PositionID uuid.UUID
	Source     domain.MediaVariantID
}

type matchingAlbumCurrent struct {
	PositionID uuid.UUID             `bun:"position_id"`
	Source     domain.MediaVariantID `bun:"source_sha256"`
	Manual     bool                  `bun:"manual"`
}

const matchingManualOverrideSQL = `EXISTS (SELECT 1 FROM (VALUES (a.metadata),(r.metadata),(track.metadata),(recording.metadata)) AS owner(data)
			WHERE owner.data->'manual_matching_override'->'title_override' IS NOT NULL
				OR owner.data->'manual_matching_override'->'artist_overrides' IS NOT NULL)`

const matchingManualFieldsSQL = `EXISTS (SELECT 1 FROM (VALUES (a.metadata),(r.metadata),(track.metadata),(recording.metadata)) AS owner(data)
			WHERE EXISTS (SELECT 1 FROM jsonb_each(owner.data->'local_metadata'->'desired') AS field
					WHERE field.value->>'authority'='manual'))`

const matchingManualMetadataSQL = `(` + matchingManualOverrideSQL + ` OR ` + matchingManualFieldsSQL + `)`

const matchingManualSourcesSQL = `SELECT 1 FROM track_source s JOIN release_track r ON r.track_id=s.track_id
			WHERE r.release_id IN (?) AND s.decision_method='manual' AND s.selected
		UNION ALL SELECT 1 FROM position_source_authority a JOIN release_track r ON r.id=a.position_id
			WHERE r.release_id IN (?) AND a.mode='manual'`

func guardMatchingAlbumReplacement(ctx context.Context, tx bun.Tx, incumbent matchingLocalRecheckSnapshot,
	published bool, recheckID uuid.UUID, observation MatchingRecheckObservation, decision MatchingLayoutDecision, snapshot ProviderMatchingSnapshot,
) error {
	albums := []uuid.UUID{incumbent.LocalReleaseID}
	if id := observation.DestinationLocalReleaseID; id != uuid.Nil && id != incumbent.LocalReleaseID {
		albums = append(albums, id)
	}
	if decision.ProviderReleaseID == nil {
		return ErrIncomingMatchConflict
	}
	var movingFrom uuid.UUID
	if recheckID == uuid.Nil && published && observation.DestinationLocalReleaseID != incumbent.LocalReleaseID {
		movingFrom = incumbent.LocalReleaseID
	}
	if err := lockMatchingAlbumRowsForPlan(ctx, tx, albums, " NOWAIT", ErrIncomingMatchConflict, movingFrom); err != nil {
		return matchingDestinationError(err)
	}
	if id := observation.DestinationLocalReleaseID; id != uuid.Nil && id != incumbent.LocalReleaseID {
		// A second published album is outside the incumbent coverage proof.
		var published bool
		if err := tx.NewRaw(matchingAlbumCurrentSQL, id).Scan(ctx, &published); err != nil {
			return err
		}
		if err := guardLocalRecheckAttempts(ctx, tx, id, recheckID); err != nil {
			return err
		}
		if published {
			return ErrMatchingAlbumReview
		}
	}
	if err := guardMatchingAlbumAuthority(ctx, tx, albums, *decision.ProviderReleaseID); err != nil {
		return matchingDestinationError(err)
	}
	// An unpublished owner has no CURRENT projection to carry its manual
	// edits through a move or a return to the incoming review queue.
	var manual bool
	if err := tx.NewRaw(`SELECT EXISTS (SELECT FROM release_track r
		JOIN local_release a ON a.id=r.release_id JOIN local_track track ON track.id=r.track_id
		LEFT JOIN local_recording recording ON recording.id=r.recording_id
		WHERE r.release_id IN (?) AND NOT EXISTS (SELECT FROM track_publication p WHERE p.position_id=r.id AND p.epoch=?)
		AND `+matchingManualMetadataSQL+`)`, bun.List(albums), observation.Epoch).Scan(ctx, &manual); err != nil {
		return err
	}
	if manual {
		return ErrMatchingAlbumReview
	}
	var current []matchingAlbumCurrent
	if err := tx.NewRaw(`SELECT p.position_id,p.source_sha256,
		`+matchingManualMetadataSQL+` AS manual
		FROM track_publication p JOIN release_track r ON r.id=p.position_id
		JOIN local_release a ON a.id=r.release_id JOIN local_track track ON track.id=r.track_id
		LEFT JOIN local_recording recording ON recording.id=r.recording_id
		WHERE r.release_id=? AND p.epoch=?`,
		incumbent.LocalReleaseID, observation.Epoch).Scan(ctx, &current); err != nil {
		return err
	}
	if published != (len(current) != 0) {
		return ErrIncomingMatchConflict
	}
	slots := make(map[uuid.UUID]MatchingRecheckSlot)
	for _, release := range snapshot.Releases {
		if release.ID == *decision.ProviderReleaseID {
			for _, track := range release.Tracks {
				slots[track.ID] = MatchingRecheckSlot{Medium: track.Medium, Position: track.Position}
			}
		}
	}
	return validateMatchingAlbumCoverage(current, incumbent.Sources, decision.Assignments, slots, observation.DestinationSlots)
}

// Defaults have no row to lock until the first settings write.
func lockMatchingCatalogPolicies(ctx context.Context, tx bun.Tx) error {
	_, err := tx.ExecContext(ctx, `LOCK TABLE catalog_policy IN SHARE MODE`)
	return err
}

func lockMatchingAlbumAuthority(ctx context.Context, tx bun.Tx, albums []uuid.UUID, extraEditions ...uuid.UUID) error {
	// Some callers already own CURRENT. Never wait backwards for a binding.
	if _, err := tx.ExecContext(ctx, `SELECT provider_release_id FROM provider_local_release
		WHERE local_release_id IN (?) OR provider_release_id=ANY(ARRAY[?]::uuid[])
		ORDER BY provider_release_id,provider_id FOR UPDATE NOWAIT`, bun.List(albums), bun.List(extraEditions)); err != nil {
		publishedDestinationFailure(ctx, "provider_local_release", err)
		return err
	}
	scope, err := albumMetadataScope(ctx, tx, albums, extraEditions)
	if err != nil {
		return err
	}
	// Newly inserted fences also check their parents. Include assigned
	// tracks without positions before taking any track binding.
	if _, err := tx.ExecContext(ctx, `SELECT id FROM provider_release WHERE id=ANY(ARRAY[?]::uuid[])
		ORDER BY id FOR KEY SHARE NOWAIT`, bun.List(scope.Editions)); err != nil {
		publishedDestinationFailure(ctx, "provider_release", err)
		return err
	}
	if _, err := tx.ExecContext(ctx, `SELECT id FROM local_track WHERE id IN (
		SELECT track_id FROM release_track WHERE release_id IN (?)
		UNION SELECT local_track_id FROM provider_local_track WHERE binding_release_id=ANY(ARRAY[?]::uuid[])
	) ORDER BY id FOR UPDATE NOWAIT`, bun.List(albums), bun.List(scope.Editions)); err != nil {
		publishedDestinationFailure(ctx, "local_track", err)
		return err
	}
	for _, guard := range []struct{ target, query string }{
		{"track_source", `SELECT id FROM track_source WHERE track_id IN (SELECT track_id FROM release_track WHERE release_id IN (?)) ORDER BY id FOR SHARE NOWAIT`},
		{"local_recording", `SELECT id FROM local_recording WHERE id IN (SELECT recording_id FROM release_track WHERE release_id IN (?)) ORDER BY id FOR SHARE NOWAIT`},
	} {
		if _, err := tx.ExecContext(ctx, guard.query, bun.List(albums)); err != nil {
			publishedDestinationFailure(ctx, guard.target, err)
			return fmt.Errorf("lock album replacement authority: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `SELECT provider_track_id FROM provider_local_track
		WHERE local_track_id IN (SELECT track_id FROM release_track WHERE release_id IN (?))
			OR binding_release_id=ANY(ARRAY[?]::uuid[]) ORDER BY provider_track_id,provider_id FOR UPDATE NOWAIT`,
		bun.List(albums), bun.List(scope.Editions)); err != nil {
		publishedDestinationFailure(ctx, "provider_local_track", err)
		return err
	}
	if err := lockMetadataEditionScope(ctx, tx, scope); err != nil {
		return err
	}
	for _, guard := range []struct{ target, query string }{
		{"metadata_edition", `SELECT decision_id FROM metadata_edition WHERE release_id IN (?) ORDER BY decision_id FOR UPDATE`},
		{"metadata_edition_track", `SELECT position_id FROM metadata_edition_track WHERE release_id IN (?) ORDER BY decision_id,position_id FOR UPDATE`},
		{"position_source_authority", `SELECT a.position_id FROM position_source_authority a JOIN release_track r ON r.id=a.position_id
			WHERE r.release_id IN (?) ORDER BY a.position_id FOR SHARE OF a NOWAIT`},
	} {
		if _, err := tx.ExecContext(ctx, guard.query, bun.List(albums)); err != nil {
			publishedDestinationFailure(ctx, guard.target, err)
			return fmt.Errorf("lock album replacement authority: %w", err)
		}
	}
	return nil
}

func guardMatchingAlbumAuthority(ctx context.Context, tx bun.Tx, albums []uuid.UUID, extraEditions ...uuid.UUID) error {
	if err := lockMatchingAlbumAuthority(ctx, tx, albums, extraEditions...); err != nil {
		return err
	}
	var manual bool
	if err := tx.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM metadata_edition d WHERE d.release_id IN (?) AND (d.pinned OR `+matchingEditionGuardSQL+` OR NOT (`+acceptedEditionBoundSQL+`))
		UNION ALL `+matchingManualSourcesSQL+`
	)`, bun.List(albums), bun.List(albums), bun.List(albums)).Scan(ctx, &manual); err != nil {
		return err
	}
	if manual {
		return ErrMatchingAlbumReview
	}
	return nil
}

func validateMatchingAlbumCoverage(current []matchingAlbumCurrent, sources []matchingLocalRecheckSnapshotSource,
	assignments []MatchingLayoutDecisionAssignment, slots map[uuid.UUID]MatchingRecheckSlot, existing map[MatchingRecheckSlot]uuid.UUID,
) error {
	destinations := make(map[domain.MediaVariantID]MatchingRecheckSlot, len(assignments))
	for _, assignment := range assignments {
		slot, ok := slots[assignment.ProviderTrackID]
		if !ok {
			return ErrIncomingMatchConflict
		}
		destinations[assignment.FileMemberID] = slot
	}
	covered := make(map[matchingAlbumSource]MatchingRecheckSlot, len(sources))
	for _, source := range sources {
		if source.Capture.VariantID == nil {
			return ErrIncomingMatchConflict
		}
		slot, ok := destinations[*source.Capture.VariantID]
		key := matchingAlbumSource{PositionID: source.ReleaseTrackID, Source: source.MediaVariantID}
		if !ok {
			continue
		}
		if previous, found := covered[key]; found && previous != slot {
			return ErrMatchingAlbumReview
		}
		covered[key] = slot
	}
	owners := make(map[MatchingRecheckSlot]uuid.UUID, len(current))
	for _, position := range current {
		slot, ok := covered[matchingAlbumSource{PositionID: position.PositionID, Source: position.Source}]
		if !ok || owners[slot] != uuid.Nil && owners[slot] != position.PositionID {
			return ErrMatchingAlbumReview
		}
		// In-place reconciliation preserves manual fields. A move would
		// leave them behind on the previous library owners.
		if position.Manual && existing[slot] != position.PositionID {
			return ErrMatchingAlbumReview
		}
		owners[slot] = position.PositionID
	}
	return nil
}

func selectMatchingAlbumEdition(ctx context.Context, tx bun.Tx, releaseID, providerReleaseID uuid.UUID, published bool) error {
	_, err := writeMetadataEdition(ctx, tx, `INSERT INTO metadata_edition AS e(release_id,provider_id,provider_release_id,pinned,admitted)
		SELECT b.local_release_id,b.provider_id,b.provider_release_id,false,?
		FROM provider_local_release b JOIN provider p ON p.id=b.provider_id AND p.code='musicbrainz'
		WHERE b.local_release_id=? AND b.provider_release_id=?
		ON CONFLICT (release_id,position_id) DO UPDATE SET provider_id=excluded.provider_id,
			provider_release_id=excluded.provider_release_id,decision_id=excluded.decision_id,
			admitted=e.admitted OR excluded.admitted WHERE NOT e.pinned`, published, releaseID, providerReleaseID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrIncomingMatchConflict
	}
	if err != nil {
		return fmt.Errorf("select replacement album edition: %w", err)
	}
	return nil
}

// A live attempt owns its outcome even after a worker failure. Under the
// album locks no new attempt can appear. Only our own just-admitted moves
// may be present at the final fence.
func guardLocalRecheckAttempts(ctx context.Context, tx bun.Tx, releaseID, recheckID uuid.UUID) error {
	var busy bool
	if err := tx.NewRaw(`SELECT EXISTS (
		SELECT 1 FROM track_publication_attempt a JOIN release_track r ON r.id=a.position_id
		WHERE r.release_id=? AND NOT EXISTS (SELECT 1 FROM matching_local_recheck_publication p
			WHERE p.operation_id=a.operation_id AND p.recheck_id=?)
		UNION ALL SELECT 1 FROM publication_install_endpoint e JOIN release_track r ON r.id::text=e.endpoint_value
			WHERE r.release_id=? AND e.endpoint_kind='position'
	)`, releaseID, recheckID, releaseID).Scan(ctx, &busy); err != nil {
		return err
	}
	if busy {
		return fmt.Errorf("album %s has an unresolved publication: %w", releaseID, ErrIncomingMatchConflict)
	}
	return nil
}
