package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/uptrace/bun"
)

var ErrCatalogDisabled = errors.New("catalog is disabled")

func CheckCatalogEnabled(ctx context.Context, db bun.IDB, code string) error {
	var disabled bool
	if err := db.NewRaw(`SELECT EXISTS (SELECT 1 FROM catalog_policy WHERE code=? AND NOT enabled)`, code).Scan(ctx, &disabled); err != nil {
		return fmt.Errorf("check catalog policy: %w", err)
	}
	if disabled {
		return ErrCatalogDisabled
	}
	return nil
}

// SetCatalogPolicy only affects new decisions. Lower numbers rank first,
// with MusicBrainz before Local on a tie.
func (repository *SetupManagerRepository) SetCatalogPolicy(ctx context.Context, code string, priority int, enabled bool) error {
	return setCatalogPolicy(ctx, repository.db, CatalogPolicy{Code: code, Priority: priority, Enabled: enabled})
}

func setCatalogPolicy(ctx context.Context, db bun.IDB, policy CatalogPolicy) error {
	_, err := db.ExecContext(ctx, `INSERT INTO catalog_policy(code,priority,enabled) VALUES (?,?,?)
		ON CONFLICT (code) DO UPDATE SET priority=excluded.priority, enabled=excluded.enabled
		RETURNING pg_notify(?, '')`, policy.Code, policy.Priority, policy.Enabled, IncomingMatchingWakeChannel)
	if err != nil {
		return fmt.Errorf("set catalog policy: %w", err)
	}
	return nil
}

const boundAlbumEditionsFromSQL = `
    FROM provider_local_release b JOIN provider p ON p.id=b.provider_id
    JOIN provider_release r ON r.id=b.provider_release_id AND r.provider_id=b.provider_id
    WHERE b.local_release_id=? AND p.code IN ('musicbrainz','local')`

// bound_metadata_pair is the live candidate graph used by the snapshot writer.
const boundPositionTrackSQL = `SELECT t.provider_track_id FROM bound_metadata_pair t
        WHERE t.position_id=? AND t.release_id=b.local_release_id AND t.provider_id=b.provider_id
        AND t.provider_release_id=b.provider_release_id`

const boundEditionsSQL = `SELECT p.code,b.provider_release_id,r.title` + boundAlbumEditionsFromSQL + `
    AND (?::uuid=?::uuid OR EXISTS (` + boundPositionTrackSQL + `))`

// Direct pin and unpin callers also need the old (possibly offline) edition
// and every live successor before taking the decision row.
func lockMetadataSelection(ctx context.Context, tx bun.Tx, releaseID uuid.UUID) error {
	scope, err := albumMetadataScope(ctx, tx, []uuid.UUID{releaseID}, nil)
	if err != nil {
		return err
	}
	return lockMetadataEditionScope(ctx, tx, scope)
}

func setMetadataEditionTx(ctx context.Context, tx bun.Tx, releaseID, positionID, providerReleaseID uuid.UUID) error {
	if providerReleaseID != uuid.Nil {
		return pinMetadataEdition(ctx, tx, releaseID, positionID, providerReleaseID)
	}
	if err := lockMetadataSelection(ctx, tx, releaseID); err != nil {
		return err
	}
	// Wait for any first admission before deciding whether the album survives.
	var admitted bool
	var decision uuid.UUID
	err := tx.NewRaw(`SELECT decision_id,admitted FROM metadata_edition WHERE release_id=? AND pinned
		AND position_id IS NOT DISTINCT FROM NULLIF(?::uuid,?::uuid) FOR UPDATE`,
		releaseID, positionID, uuid.Nil).Scan(ctx, &decision, &admitted)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !admitted {
		return deleteMetadataEdition(ctx, tx, decision)
	}
	// Without an enabled successor the entire offline snapshot survives.
	_, err = writeMetadataEdition(ctx, tx, `UPDATE metadata_edition e SET pinned=false,
		provider_id=COALESCE(best.provider_id,e.provider_id),
		provider_release_id=COALESCE(best.provider_release_id,e.provider_release_id),
		decision_id=CASE WHEN best.provider_id IS NULL THEN e.decision_id ELSE gen_random_uuid() END
		FROM (VALUES (?::uuid)) target(release_id)
		LEFT JOIN LATERAL (`+rankBoundAlbumSQL+`) best ON true
		WHERE e.decision_id=?`, releaseID, decision)
	return err
}

func pinMetadataEdition(ctx context.Context, tx bun.Tx, releaseID, positionID, providerReleaseID uuid.UUID) error {
	if err := lockMetadataSelection(ctx, tx, releaseID); err != nil {
		return err
	}
	_, err := writeMetadataEdition(ctx, tx, `INSERT INTO metadata_edition(release_id,position_id,provider_id,provider_release_id,pinned,admitted)
		SELECT ?,NULLIF(?::uuid,?::uuid),p.id,b.provider_release_id,true,false
            FROM (`+boundEditionsSQL+`) b JOIN provider p ON p.code=b.code
            WHERE b.provider_release_id=?
            ON CONFLICT (release_id,position_id) DO UPDATE SET provider_id=excluded.provider_id,
			provider_release_id=excluded.provider_release_id,pinned=true,decision_id=excluded.decision_id`,
		releaseID, positionID, uuid.Nil, releaseID, positionID, uuid.Nil, positionID, providerReleaseID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPublicationAdmissionConflict
	}
	if err != nil {
		return fmt.Errorf("pin metadata edition: %w", err)
	}
	return nil
}

// Both fragments are lateral to target. A saved decision with no pair
// still returns a row, including when its catalog has been disabled.
const acceptedMetadataPairSQL = `SELECT p.code,e.provider_id,e.provider_release_id,m.provider_track_id,
		e.decision_id,e.position_id AS scope_position_id,e.pinned,e.admitted,c.enabled
	FROM metadata_edition e JOIN provider p ON p.id=e.provider_id
	JOIN (` + catalogPoliciesSQL + `) c ON c.code=p.code
	LEFT JOIN metadata_edition_track m ON m.decision_id=e.decision_id AND m.position_id=target.position_id
	WHERE e.release_id=target.release_id AND (e.position_id IS NULL OR e.position_id=target.position_id)
		AND (e.pinned OR target.include_saved)
	ORDER BY e.position_id NULLS LAST LIMIT 1`

const rankBoundAlbumSQL = `SELECT p.code,b.provider_id,b.provider_release_id
	FROM provider_local_release b JOIN provider p ON p.id=b.provider_id
	JOIN (` + catalogPoliciesSQL + `) c ON c.code=p.code AND c.enabled
	WHERE b.local_release_id=target.release_id
	ORDER BY c.priority,p.code='local' LIMIT 1`

// Parameters in order: position (zero for album), include automatic, album.
// Rank before testing coverage. Only an absent decision permits live lookup.
const metadataEditionSQL = `SELECT choice.*
	FROM (VALUES (?::uuid,?::boolean,?::uuid)) target(position_id,include_saved,release_id)
	CROSS JOIN LATERAL (
		WITH saved AS (` + acceptedMetadataPairSQL + `)
		SELECT * FROM saved
		UNION ALL
		SELECT b.code,b.provider_id,b.provider_release_id,t.provider_track_id,NULL::uuid,NULL::uuid,false,false,true
		FROM (` + rankBoundAlbumSQL + `) b
		LEFT JOIN bound_metadata_pair t ON t.release_id=target.release_id AND t.position_id=target.position_id
			AND t.provider_id=b.provider_id AND t.provider_release_id=b.provider_release_id
		WHERE NOT EXISTS (SELECT FROM saved)
	) choice`

type metadataEdition struct {
	Code              string
	ProviderID        uuid.UUID
	ProviderReleaseID uuid.UUID
	ProviderTrackID   uuid.UUID // Zero for an album or an uncovered position.
	DecisionID        uuid.UUID // Zero for an unsaved candidate.
	ScopePositionID   uuid.UUID // Zero for album scope.
	Pinned            bool
	Admitted          bool
	Enabled           bool
	Disabled          bool // Only disabled candidates and no accepted decision.
	// Only identity preview can substitute the owner of an exact recording.
	// All nested edition readers (including genre resolution) see the same view.
	binding *recordingBindingView
}

func readMetadataEdition(ctx context.Context, db bun.IDB, releaseID, positionID uuid.UUID) (metadataEdition, error) {
	return resolveMetadataEdition(ctx, db, releaseID, positionID, true)
}

func resolveMetadataEdition(ctx context.Context, db bun.IDB, releaseID, positionID uuid.UUID, includeSaved bool) (metadataEdition, error) {
	var choice metadataEdition
	err := db.NewRaw(`SELECT COALESCE(c.code,'') AS code,c.provider_id,c.provider_release_id,c.provider_track_id,
  c.decision_id,c.scope_position_id,c.pinned,c.admitted,c.enabled,
  c.code IS NULL AND EXISTS (SELECT 1 FROM provider_local_release b JOIN provider p ON p.id=b.provider_id
   WHERE b.local_release_id=? AND p.code IN ('local','musicbrainz')) AS disabled
  FROM (VALUES (1)) seed LEFT JOIN (`+metadataEditionSQL+`) c ON true`, releaseID, positionID, includeSaved, releaseID).Scan(ctx, &choice)
	if err != nil {
		return metadataEdition{}, fmt.Errorf("read metadata edition: %w", err)
	}
	return choice, nil
}

// Freeze the album decision in the first admission transaction, even if the
// first position has its own pin. A failed admission rolls back the choice.
func admitMetadataEdition(ctx context.Context, tx bun.Tx, releaseID, positionID, expected uuid.UUID, expectedTrack ...uuid.UUID) error {
	// The unique album key arbitrates concurrent first admissions. At the
	// final read, ignore our own new row so that it cannot hide a change
	// of priority or availability made while the insert was in flight.
	inserted, err := saveAutomaticEdition(ctx, tx, releaseID)
	if err != nil {
		return err
	}
	if inserted != uuid.Nil {
		ranked, err := resolveMetadataEdition(ctx, tx, releaseID, uuid.Nil, false)
		if err != nil {
			return err
		}
		if ranked.ProviderReleaseID != inserted {
			return ErrPublicationAdmissionConflict
		}
	}
	// A merge or assignment can already own this gap while waiting for
	// our position. Close it even under a pin, without waiting backwards.
	if err := withMetadataCAS(ctx, tx, func() error {
		_, err := tx.ExecContext(ctx, `DELETE FROM metadata_edition_fresh WHERE position_id=?`, positionID)
		return err
	}); err != nil {
		return fmt.Errorf("close fresh metadata position: %w", firstEditionError(err))
	}
	current, err := readMetadataEdition(ctx, tx, releaseID, positionID)
	if err != nil {
		return err
	}
	// Omission is reserved for callers that only carry the album key.
	// An explicit zero asserts a gap, even if a live pair now exists.
	if current.Disabled || current.ProviderReleaseID != expected ||
		len(expectedTrack) > 1 || len(expectedTrack) == 1 && current.ProviderTrackID != expectedTrack[0] {
		return ErrPublicationAdmissionConflict
	}
	return nil
}

// A saved choice can be offline. Only a new decision needs a live owner
// and its version, observed in the same snapshot as the ranking.
type firstEditionChoice struct {
	ProviderID        uuid.UUID
	ProviderReleaseID uuid.UUID
	DecisionID        uuid.UUID
	Admitted          bool
	BindingVersion    string
	Revision          int64
}

func firstEditionError(err error) error {
	if err != nil && deliverydiagnostic.SQLStateOf(err) == "55P03" {
		return errors.Join(ErrPublicationAdmissionConflict, err)
	}
	return err
}

func saveAutomaticEdition(ctx context.Context, tx bun.Tx, releaseID uuid.UUID) (inserted uuid.UUID, err error) {
	defer func() { err = firstEditionError(err) }()
	var choice firstEditionChoice
	err = tx.NewRaw(`SELECT c.provider_id,c.provider_release_id,c.decision_id,c.admitted,
		b.xmin::text AS binding_version,r.revision
		FROM (`+metadataEditionSQL+`) c
		LEFT JOIN provider_local_release b ON c.decision_id IS NULL AND b.local_release_id=?
			AND b.provider_id=c.provider_id AND b.provider_release_id=c.provider_release_id
		LEFT JOIN catalog_edge_revision r ON r.scope='provider_release' AND r.owner_id=b.provider_release_id`,
		uuid.Nil, true, releaseID, releaseID).Scan(ctx, &choice)
	if errors.Is(err, sql.ErrNoRows) || err == nil && choice.Admitted {
		return uuid.Nil, nil
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("observe first metadata edition: %w", err)
	}
	// Both creation and promotion must wait for competing admissions at
	// the FIRST-only key, outside the short timeout on shared rows.
	if _, err := tx.ExecContext(ctx, `INSERT INTO metadata_edition_fence(first_album) VALUES (?)`, releaseID); err != nil {
		return uuid.Nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM metadata_edition_fence WHERE first_album=?`, releaseID); err != nil {
		return uuid.Nil, err
	}
	if choice.DecisionID == uuid.Nil {
		if err := tx.NewRaw(`SELECT decision_id FROM metadata_edition WHERE release_id=? AND position_id IS NULL`,
			releaseID).Scan(ctx, &choice.DecisionID); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return uuid.Nil, err
		}
	}
	if choice.DecisionID != uuid.Nil {
		// Merge may own the decision and need our position even when no
		// pair or fresh row exists. Promote only the observed decision.
		return uuid.Nil, withMetadataCAS(ctx, tx, func() error {
			_, err := writeMetadataEdition(ctx, tx, `UPDATE metadata_edition SET admitted=true
				WHERE decision_id=? AND NOT admitted`, choice.DecisionID)
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			var admitted bool
			if err := tx.NewRaw(`SELECT EXISTS (SELECT FROM metadata_edition
				WHERE release_id=? AND position_id IS NULL AND admitted)`, releaseID).Scan(ctx, &admitted); err != nil {
				return err
			}
			if !admitted {
				return ErrPublicationAdmissionConflict
			}
			return nil
		})
	}
	// Claim the binding before the shared album fence. Bound the remaining
	// writes together, including FK checks on sibling positions.
	var decision uuid.UUID
	err = withMetadataCAS(ctx, tx, func() error {
		if err := choice.claim(ctx, tx, releaseID); err != nil {
			return err
		}
		scope := metadataEditionScope{Albums: []uuid.UUID{releaseID}, Editions: []uuid.UUID{choice.ProviderReleaseID}}
		if err := lockMetadataEditionScope(ctx, tx, scope); err != nil {
			return err
		}
		var err error
		decision, err = writeMetadataEdition(ctx, tx, `INSERT INTO metadata_edition AS e
			(release_id,provider_id,provider_release_id,pinned,admitted) VALUES (?,?,?,false,true)
			ON CONFLICT (release_id,position_id) DO UPDATE SET admitted=true WHERE NOT e.admitted`,
			releaseID, choice.ProviderID, choice.ProviderReleaseID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	if err != nil {
		return uuid.Nil, fmt.Errorf("save album metadata edition: %w", err)
	}
	if decision == uuid.Nil {
		return uuid.Nil, nil
	}
	return choice.ProviderReleaseID, nil
}

// An in-flight writer can own the binding before advancing its catalog
// revision. Compare the tuple itself as well, without changing its method
// or emitting a semantic binding change.
func (choice firstEditionChoice) claim(ctx context.Context, tx bun.Tx, releaseID uuid.UUID) error {
	result, err := tx.ExecContext(ctx, `UPDATE provider_local_release b SET method=b.method
		FROM catalog_edge_revision r
		WHERE b.local_release_id=? AND b.provider_id=? AND b.provider_release_id=?
			AND b.xmin::text=? AND r.scope='provider_release' AND r.owner_id=b.provider_release_id AND r.revision=?`,
		releaseID, choice.ProviderID, choice.ProviderReleaseID, choice.BindingVersion, choice.Revision)
	if err != nil {
		return fmt.Errorf("claim album metadata binding: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrPublicationAdmissionConflict
	}
	return nil
}

// PostgreSQL lock_timeout has millisecond resolution. Keep the 1ms minimum
// confined to the conditional writes after album arbitration.
func withMetadataCAS(ctx context.Context, tx bun.Tx, write func() error) error {
	var timeout string
	if err := tx.NewRaw(`SHOW lock_timeout`).Scan(ctx, &timeout); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout='1ms'`); err != nil {
		return err
	}
	if err := write(); err != nil {
		// The caller must roll back the whole transaction on any conflict.
		return err
	}
	_, err := tx.ExecContext(ctx, `SELECT set_config('lock_timeout',?,true)`, timeout)
	return err
}
