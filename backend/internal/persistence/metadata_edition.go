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
		ON CONFLICT (code) DO UPDATE SET priority=excluded.priority, enabled=excluded.enabled`, policy.Code, policy.Priority, policy.Enabled)
	if err != nil {
		return fmt.Errorf("set catalog policy: %w", err)
	}
	return nil
}

const boundAlbumEditionsFromSQL = `
    FROM provider_local_release b JOIN provider p ON p.id=b.provider_id
    JOIN provider_release r ON r.id=b.provider_release_id AND r.provider_id=b.provider_id
    WHERE b.local_release_id=? AND p.code IN ('musicbrainz','local')`

const boundPositionTrackSQL = `SELECT t.provider_track_id FROM release_track rt JOIN provider_local_track t ON t.local_track_id=rt.track_id
        WHERE rt.id=? AND rt.release_id=b.local_release_id AND t.provider_id=b.provider_id
        AND t.binding_release_id=b.provider_release_id`

const boundEditionsSQL = `SELECT p.code,b.provider_release_id,r.title` + boundAlbumEditionsFromSQL + `
    AND (?::uuid=?::uuid OR EXISTS (` + boundPositionTrackSQL + `))`

// SetMetadataEdition pins a bound edition for an album or a single position.
// A nil position addresses the album. A nil edition removes the pin.
func (repository *SetupManagerRepository) SetMetadataEdition(ctx context.Context, releaseID, positionID, providerReleaseID uuid.UUID) error {
	return repository.setMetadataEdition(ctx, releaseID, positionID, providerReleaseID, "")
}

// SetMetadataEditionIfCurrent requires the album-wide token from ReadMetadataSource.
func (repository *SetupManagerRepository) SetMetadataEditionIfCurrent(ctx context.Context, releaseID, positionID, providerReleaseID uuid.UUID, expected string) error {
	if expected == "" {
		return ErrPublicationAdmissionConflict
	}
	err := repository.setMetadataEdition(ctx, releaseID, positionID, providerReleaseID, expected)
	if deliverydiagnostic.IsContentionSQLState(deliverydiagnostic.SQLStateOf(err)) {
		return ErrCatalogPriorityBusy
	}
	return err
}

func (repository *SetupManagerRepository) setMetadataEdition(ctx context.Context, releaseID, positionID, providerReleaseID uuid.UUID, expected string) error {
	var options *sql.TxOptions
	if expected != "" {
		options = &sql.TxOptions{Isolation: sql.LevelReadCommitted}
	}
	return repository.db.RunInTx(ctx, options, func(ctx context.Context, tx bun.Tx) error {
		// A pin update otherwise locks metadata_edition before checking the
		// binding FK. Use the same binding order as bulk selection, including
		// the automatic choice that an unpin can restore.
		if expected != "" {
			if err := checkMetadataSource(ctx, tx, releaseID, positionID, expected); err != nil {
				return err
			}
		} else {
			var owner uuid.UUID
			if err := tx.NewRaw(`SELECT id FROM local_release WHERE id=?
            AND (?::uuid=?::uuid OR EXISTS (SELECT 1 FROM release_track WHERE id=? AND release_id=local_release.id))`, releaseID, positionID, uuid.Nil, positionID).Scan(ctx, &owner); err != nil {
				return err
			}
			if err := lockAlbumEditionBindings(ctx, tx, releaseID); err != nil {
				return err
			}
		}
		if providerReleaseID == uuid.Nil {
			// The first admission marks an existing album pin in the same
			// transaction as the attempt. DELETE sees that mark even if it
			// waited for a concurrent admission to commit.
			var admitted bool
			var provider, previous uuid.UUID
			err := tx.NewRaw(`DELETE FROM metadata_edition WHERE release_id=? AND pinned
                AND position_id IS NOT DISTINCT FROM NULLIF(?::uuid, ?::uuid)
                RETURNING admitted,provider_id,provider_release_id`, releaseID, positionID, uuid.Nil).Scan(ctx, &admitted, &provider, &previous)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			if admitted {
				saved, err := saveAutomaticEdition(ctx, tx, releaseID)
				if err != nil || saved != uuid.Nil {
					return err
				}
				// With no enabled alternative, remove the pin but retain
				// the admitted album's last edition for offline reads.
				_, err = tx.ExecContext(ctx, `INSERT INTO metadata_edition(release_id,provider_id,provider_release_id,pinned,admitted)
                    VALUES (?,?,?,false,true)`, releaseID, provider, previous)
				return err
			}
			return nil
		}
		return pinMetadataEdition(ctx, tx, releaseID, positionID, providerReleaseID)
	})
}

func checkMetadataSource(ctx context.Context, tx bun.Tx, releaseID, positionID uuid.UUID, expected string) error {
	// Serialize even the first pin through its binding FK, in the same order
	// as catalog confirmation. Later locks must not wait behind a writer
	// that already owns the album or a track and needs the binding.
	const bindings = `SELECT provider_release_id FROM provider_local_release
		WHERE local_release_id=? ORDER BY provider_release_id,provider_id FOR UPDATE`
	if _, err := tx.ExecContext(ctx, bindings, releaseID); err != nil {
		return err
	}
	// Default policies may have no row yet.
	if _, err := tx.ExecContext(ctx, `LOCK TABLE catalog_policy IN SHARE MODE NOWAIT`); err != nil {
		return err
	}
	// Parent locks fence new FK references. Revisit bindings after locking
	// their parent to include any added during the initial wait.
	var owner uuid.UUID
	if err := tx.NewRaw(`SELECT id FROM local_release WHERE id=? FOR UPDATE NOWAIT`, releaseID).Scan(ctx, &owner); err != nil {
		return err
	}
	for _, query := range []string{
		bindings + ` NOWAIT`,
		`SELECT id FROM release_track WHERE release_id=? ORDER BY id FOR UPDATE NOWAIT`,
		`SELECT id FROM local_track WHERE id IN (SELECT track_id FROM release_track WHERE release_id=?)
			ORDER BY id FOR UPDATE NOWAIT`,
		`SELECT release_id FROM metadata_edition WHERE release_id=? ORDER BY position_id FOR UPDATE NOWAIT`,
		`SELECT provider_track_id FROM provider_local_track WHERE local_track_id IN
			(SELECT track_id FROM release_track WHERE release_id=?) ORDER BY provider_track_id,provider_id FOR SHARE NOWAIT`,
	} {
		if _, err := tx.ExecContext(ctx, query, releaseID); err != nil {
			return err
		}
	}
	// READ COMMITTED gives this read a fresh snapshot after serialization.
	source, err := readMetadataSource(ctx, tx, releaseID)
	if err != nil {
		return err
	}
	if source.Token != expected {
		return ErrPublicationAdmissionConflict
	}
	if positionID != uuid.Nil {
		for _, track := range source.Tracks {
			if track.ID == positionID {
				return nil
			}
		}
		return sql.ErrNoRows
	}
	return nil
}

func pinMetadataEdition(ctx context.Context, tx bun.Tx, releaseID, positionID, providerReleaseID uuid.UUID) error {
	result, err := tx.ExecContext(ctx, `INSERT INTO metadata_edition(release_id,position_id,provider_id,provider_release_id,pinned,admitted)
		SELECT ?,NULLIF(?::uuid,?::uuid),p.id,b.provider_release_id,true,false
            FROM (`+boundEditionsSQL+`) b JOIN provider p ON p.code=b.code
            WHERE b.provider_release_id=?
            ON CONFLICT (release_id,position_id) DO UPDATE SET provider_id=excluded.provider_id,
			provider_release_id=excluded.provider_release_id,pinned=true`,
		releaseID, positionID, uuid.Nil, releaseID, positionID, uuid.Nil, positionID, providerReleaseID)
	if err != nil {
		return fmt.Errorf("pin metadata edition: %w", err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return ErrPublicationAdmissionConflict
	}
	return nil
}

// Rank the album once, independent of track coverage. A saved decision
// remains readable even when its catalog no longer accepts new requests.
const metadataEditionSQL = `SELECT p.code,b.provider_id,b.provider_release_id
	FROM provider_local_release b JOIN provider p ON p.id=b.provider_id
	JOIN (` + catalogPoliciesSQL + `) c ON c.code=p.code
	LEFT JOIN metadata_edition e ON e.release_id=b.local_release_id AND e.provider_id=b.provider_id
		AND (e.position_id IS NULL OR e.position_id=?) AND (e.pinned OR ?)
	WHERE b.local_release_id=? AND (e.release_id IS NOT NULL OR c.enabled)
	ORDER BY (e.position_id IS NOT NULL) DESC, (e.release_id IS NOT NULL) DESC,
		c.priority, p.code='local'
	LIMIT 1`

type metadataEdition struct {
	Code              string
	ProviderReleaseID uuid.UUID
	Disabled          bool
}

func readMetadataEdition(ctx context.Context, db bun.IDB, releaseID, positionID uuid.UUID) (metadataEdition, error) {
	return resolveMetadataEdition(ctx, db, releaseID, positionID, true)
}

func resolveMetadataEdition(ctx context.Context, db bun.IDB, releaseID, positionID uuid.UUID, includeSaved bool) (metadataEdition, error) {
	var choice metadataEdition
	err := db.NewRaw(`SELECT COALESCE(c.code,'') AS code, c.provider_release_id,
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
func admitMetadataEdition(ctx context.Context, tx bun.Tx, releaseID, positionID, expected uuid.UUID) error {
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
	current, err := readMetadataEdition(ctx, tx, releaseID, positionID)
	if err != nil {
		return err
	}
	if current.Disabled || current.ProviderReleaseID != expected {
		return ErrPublicationAdmissionConflict
	}
	return nil
}

func saveAutomaticEdition(ctx context.Context, tx bun.Tx, releaseID uuid.UUID) (uuid.UUID, error) {
	var saved uuid.UUID
	// Only first admissions contend for the album decision. Once admitted,
	// unrelated positions read it without updating or locking the row.
	// RETURNING reads the pre-statement snapshot. A matching winner saved
	// before admission is promoted in place and must not be ranked again.
	err := tx.NewRaw(`INSERT INTO metadata_edition AS e(release_id,provider_id,provider_release_id,pinned,admitted)
        SELECT ?,provider_id,provider_release_id,false,true FROM (`+metadataEditionSQL+`) choice
        WHERE NOT EXISTS (SELECT 1 FROM metadata_edition WHERE release_id=? AND position_id IS NULL AND admitted)
        ON CONFLICT (release_id,position_id) DO UPDATE SET admitted=true WHERE NOT e.admitted
        RETURNING CASE WHEN NOT pinned AND NOT EXISTS (
            SELECT FROM metadata_edition prior WHERE prior.release_id=e.release_id AND prior.position_id IS NULL
        ) THEN provider_release_id END`, releaseID, uuid.Nil, true, releaseID, releaseID).Scan(ctx, &saved)
	if errors.Is(err, sql.ErrNoRows) {
		return uuid.Nil, nil
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("save album metadata edition: %w", err)
	}
	return saved, nil
}
