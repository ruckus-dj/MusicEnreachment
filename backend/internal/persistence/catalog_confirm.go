package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

var ErrCatalogPriorityBusy = errors.New("catalog priority inputs are busy")

type CatalogPriorityConfirmation struct {
	Applied int `json:"applied"`
}

func catalogPriorityReceipt(ctx context.Context, db bun.IDB, requestID uuid.UUID, token string) (CatalogPriorityConfirmation, error) {
	var saved string
	var result CatalogPriorityConfirmation
	err := db.NewRaw(`SELECT token,applied FROM catalog_priority_receipt WHERE request_id=?`, requestID).Scan(ctx, &saved, &result.Applied)
	if err == nil && saved != token {
		return CatalogPriorityConfirmation{}, ErrPublicationAdmissionConflict
	}
	return result, err
}

func (repository *SetupManagerRepository) ConfirmCatalogPriorities(ctx context.Context, requestID uuid.UUID, token string) (CatalogPriorityConfirmation, error) {
	var result CatalogPriorityConfirmation
	if requestID == uuid.Nil || token == "" {
		return result, ErrPublicationAdmissionConflict
	}
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext(?))`, "catalog-priority:"+requestID.String()); err != nil {
			return err
		}
		var err error
		result, err = catalogPriorityReceipt(ctx, tx, requestID, token)
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := lockMatchingCatalogPolicies(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(?))`, "musicbrainz-config"); err != nil {
			return err
		}
		// Registration takes the exclusive membership lock. Keep a missing
		// configured source from appearing between discovery and application.
		var providerID uuid.UUID
		if err := tx.NewRaw(`SELECT id FROM provider WHERE code='musicbrainz'`).Scan(ctx, &providerID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrPublicationAdmissionConflict
			}
			return err
		}
		if err := tryLockProviderProjectionMembership(ctx, tx, providerID); err != nil {
			return err
		}
		// Discover only the lock scope. READ COMMITTED lets the subsequent
		// token read see a new pin or CURRENT inserted before the FK lock.
		source, available, err := CatalogMusicBrainzSource(ctx, tx)
		if err != nil {
			return err
		}
		rows, err := readCatalogPriorityRows(ctx, tx, source.ID)
		if err != nil {
			return err
		}
		var ids []uuid.UUID
		for _, row := range rows {
			if row.album().Reason == "change" {
				ids = append(ids, row.ReleaseID)
			}
		}
		if len(ids) == 0 {
			return ErrPublicationAdmissionConflict
		}
		if err := lockCatalogPriorityAlbums(ctx, tx, ids, source.ID); err != nil {
			return err
		}
		fence := catalogCardFence{sourceID: source.ID, missing: make(map[graphIdentity]bool)}
		if available {
			for batch := range slices.Chunk(ids, 100) {
				if err := fence.lock(ctx, tx, source, batch); err != nil {
					return err
				}
			}
		}
		preview, err := readCatalogPriorityPreview(ctx, tx)
		if err != nil {
			return err
		}
		if preview.Token != token {
			return ErrPublicationAdmissionConflict
		}
		var changed []CatalogPriorityAlbum
		for _, album := range preview.Albums {
			if album.Reason == "change" {
				changed = append(changed, album)
			}
		}
		if !slices.EqualFunc(ids, changed, func(id uuid.UUID, album CatalogPriorityAlbum) bool {
			return id == album.ReleaseID
		}) {
			return ErrPublicationAdmissionConflict
		}
		for _, album := range changed {
			if err := applyCatalogPriority(ctx, tx, album, source); err != nil {
				return err
			}
		}
		result.Applied = len(ids)
		if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_priority_receipt(request_id,token,applied) VALUES (?,?,?)`,
			requestID, token, result.Applied); err != nil {
			return err
		}
		return fence.verify(ctx, tx)
	})
	if deliverydiagnostic.IsContentionSQLState(deliverydiagnostic.SQLStateOf(err)) || errors.Is(err, ErrMatchingLocalCatalogLocked) {
		return CatalogPriorityConfirmation{}, ErrCatalogPriorityBusy
	}
	if err != nil {
		return CatalogPriorityConfirmation{}, fmt.Errorf("confirm catalog priorities: %w", err)
	}
	return result, nil
}

func lockCatalogPriorityAlbums(ctx context.Context, tx bun.Tx, ids []uuid.UUID, sourceID uuid.UUID) error {
	// Match album replacement's global binding order before taking any CURRENT
	// lock. Preview albums are already ordered by release ID.
	var editions []uuid.UUID
	if err := tx.NewRaw(`SELECT provider_release_id FROM provider_local_release
		WHERE local_release_id IN (?) ORDER BY provider_release_id,provider_id FOR UPDATE`, bun.List(ids)).Scan(ctx, &editions); err != nil {
		return err
	}
	if len(editions) == 0 {
		return ErrPublicationAdmissionConflict
	}
	if err := lockMatchingAlbumRows(ctx, tx, ids); err != nil {
		return err
	}
	// The preview excludes manual choices but preserves individual position pins.
	if err := lockMatchingAlbumAuthority(ctx, tx, ids); err != nil {
		return err
	}
	for _, query := range []string{
		`SELECT provider_track_id FROM provider_local_track WHERE binding_release_id IN (?) ORDER BY provider_track_id FOR SHARE NOWAIT`,
		`SELECT id FROM provider_release WHERE id IN (?) ORDER BY id FOR UPDATE NOWAIT`,
	} {
		if _, err := tx.ExecContext(ctx, query, bun.List(editions)); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `SELECT track_id FROM provider_source_release_track
		WHERE provider_source_id=? AND release_id IN (?) ORDER BY track_id FOR SHARE NOWAIT`, sourceID, bun.List(editions)); err != nil {
		return err
	}
	if err := lockMatchingLocalCatalogEvidenceTx(ctx, tx, editions, false); err != nil {
		return err
	}
	// Reconciliation writers take the request before touching dirty scopes.
	_, err := tx.ExecContext(ctx, `SELECT q.position_id FROM publication_reconciliation_request q
		JOIN release_track r ON r.id=q.position_id JOIN publication_namespace_state n ON n.singleton AND n.output_epoch=q.output_epoch
		WHERE r.release_id IN (?) ORDER BY q.position_id FOR UPDATE OF q NOWAIT`, bun.List(ids))
	return err
}

func applyCatalogPriority(ctx context.Context, tx bun.Tx, album CatalogPriorityAlbum, source catalogdb.Source) error {
	result, err := tx.ExecContext(ctx, `UPDATE metadata_edition e SET provider_id=b.provider_id,
		provider_release_id=b.provider_release_id FROM provider_local_release b
		WHERE e.release_id=? AND e.position_id IS NULL AND e.admitted AND NOT e.pinned
		AND e.provider_release_id=? AND b.local_release_id=e.release_id AND b.provider_release_id=?`,
		album.ReleaseID, album.Current.ProviderReleaseID, album.Proposed.ProviderReleaseID)
	if err != nil {
		return err
	}
	if count, err := result.RowsAffected(); err != nil || count != 1 {
		return ErrPublicationAdmissionConflict
	}
	return reconcileAlbumSelection(ctx, tx, album.ReleaseID, true, source)
}
