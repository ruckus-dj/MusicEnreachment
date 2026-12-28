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
		plans := make(map[uuid.UUID]catalogSelectionPlan)
		preview, err := readCatalogPriorityPreview(ctx, tx, plans)
		if err != nil {
			return err
		}
		if preview.Token != token {
			return ErrPublicationAdmissionConflict
		}
		// The initial lock set is a superset: a manual field may have
		// ruled out a switch only after checking the actual target tags.
		locked := make(map[uuid.UUID]bool, len(ids))
		for _, id := range ids {
			locked[id] = true
		}
		for _, album := range preview.Albums {
			if album.Reason != "change" {
				continue
			}
			if !locked[album.ReleaseID] {
				return ErrPublicationAdmissionConflict
			}
			if err := applyCatalogPriority(ctx, tx, album, source, plans[album.ReleaseID]); err != nil {
				return err
			}
			result.Applied++
		}
		if result.Applied == 0 {
			return ErrPublicationAdmissionConflict
		}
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
	return lockCatalogAlbums(ctx, tx, ids, sourceID, true)
}

func lockCatalogAlbums(ctx context.Context, tx bun.Tx, ids []uuid.UUID, sourceID uuid.UUID, requireEdition bool, extraEditions ...uuid.UUID) error {
	// Match album replacement's global binding order before taking any CURRENT
	// lock. Preview albums are already ordered by release ID.
	query := `SELECT provider_release_id FROM provider_local_release
		WHERE local_release_id IN (?) OR provider_release_id=ANY(ARRAY[?]::uuid[])
		ORDER BY provider_release_id,provider_id FOR UPDATE`
	if len(extraEditions) != 0 {
		query += " NOWAIT"
	}
	if _, err := tx.ExecContext(ctx, query, bun.List(ids), bun.List(extraEditions)); err != nil {
		return err
	}
	if err := lockMatchingAlbumRowsWithWait(ctx, tx, ids, " NOWAIT", ErrPublicationAdmissionConflict); err != nil {
		return err
	}
	if err := lockAlbumSelection(ctx, tx, ids, extraEditions...); err != nil {
		return err
	}
	var editions []uuid.UUID
	if err := tx.NewRaw(`SELECT provider_release_id FROM provider_local_release WHERE local_release_id IN (?)
		UNION SELECT provider_release_id FROM metadata_edition WHERE release_id IN (?) ORDER BY provider_release_id`,
		bun.List(ids), bun.List(ids)).Scan(ctx, &editions); err != nil {
		return err
	}
	if len(editions) == 0 && requireEdition {
		return ErrPublicationAdmissionConflict
	}
	if len(editions) != 0 {
		if err := lockCatalogEditionRows(ctx, tx, editions, sourceID); err != nil {
			return err
		}
	}
	// A binding inserted after the child-row scan could otherwise appear in
	// the projection and disappear before commit. Guard its immediate FK.
	if _, err := tx.ExecContext(ctx, `SELECT id FROM local_recording
		WHERE id IN (SELECT recording_id FROM release_track WHERE release_id IN (?))
		ORDER BY id FOR UPDATE NOWAIT`, bun.List(ids)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `SELECT m.provider_recording_id FROM provider_local_recording m
		WHERE m.local_recording_id IN (SELECT recording_id FROM release_track WHERE release_id IN (?))
		ORDER BY m.provider_recording_id FOR SHARE NOWAIT`, bun.List(ids)); err != nil {
		return err
	}
	if len(editions) != 0 {
		if err := lockMatchingLocalCatalogEvidenceTx(ctx, tx, editions, false); err != nil {
			return err
		}
	}
	// Reconciliation writers take the request before touching dirty scopes.
	_, err := tx.ExecContext(ctx, `SELECT q.position_id FROM publication_reconciliation_request q
		JOIN release_track r ON r.id=q.position_id JOIN publication_namespace_state n ON n.singleton AND n.output_epoch=q.output_epoch
		WHERE r.release_id IN (?) ORDER BY q.position_id FOR UPDATE OF q NOWAIT`, bun.List(ids))
	return err
}

func lockCatalogEditionRows(ctx context.Context, tx bun.Tx, editions []uuid.UUID, sourceID uuid.UUID) error {
	for _, query := range []string{
		`SELECT id FROM provider_release WHERE id IN (?) ORDER BY id FOR UPDATE NOWAIT`,
		`SELECT provider_track_id FROM provider_local_track WHERE binding_release_id IN (?) ORDER BY provider_track_id FOR SHARE NOWAIT`,
	} {
		if _, err := tx.ExecContext(ctx, query, bun.List(editions)); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `SELECT release_id FROM provider_source_release_artist_credit
		WHERE provider_source_id=? AND release_id IN (?) ORDER BY release_id,position FOR SHARE NOWAIT`,
		sourceID, bun.List(editions)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `SELECT track_id FROM provider_source_release_track
		WHERE provider_source_id=? AND release_id IN (?) ORDER BY track_id FOR SHARE NOWAIT`, sourceID, bun.List(editions)); err != nil {
		return err
	}
	return nil
}

func lockAlbumSelection(ctx context.Context, tx bun.Tx, ids []uuid.UUID, extraEditions ...uuid.UUID) error {
	if err := lockMatchingAlbumAuthority(ctx, tx, ids, extraEditions...); err != nil {
		return err
	}
	for _, query := range []string{
		`SELECT t.provider_track_id FROM provider_local_track t JOIN release_track r ON r.track_id=t.local_track_id
			WHERE r.release_id IN (?) ORDER BY t.provider_track_id FOR SHARE OF t NOWAIT`,
		`SELECT t.position_id FROM track_publication_attempt t JOIN release_track r ON r.id=t.position_id
			WHERE r.release_id IN (?) ORDER BY t.position_id FOR SHARE OF t NOWAIT`,
		`SELECT i.position_id FROM publication_prepared_install_permit i JOIN release_track r ON r.id=i.position_id
			WHERE r.release_id IN (?) ORDER BY i.position_id FOR SHARE OF i NOWAIT`,
		`SELECT decision_id FROM metadata_edition_track WHERE release_id IN (?) ORDER BY decision_id,position_id FOR UPDATE`,
		`SELECT f.position_id FROM metadata_edition_fresh f JOIN release_track r ON r.id=f.position_id
			WHERE r.release_id IN (?) ORDER BY f.position_id FOR UPDATE OF f NOWAIT`,
		`SELECT g.position_id FROM metadata_source_guard g JOIN release_track r ON r.id=g.position_id
			WHERE r.release_id IN (?) ORDER BY g.position_id FOR UPDATE OF g NOWAIT`,
	} {
		if _, err := tx.ExecContext(ctx, query, bun.List(ids)); err != nil {
			return err
		}
	}
	return nil
}

func applyCatalogPriority(ctx context.Context, tx bun.Tx, album CatalogPriorityAlbum, source catalogdb.Source, plan catalogSelectionPlan) error {
	_, err := writeMetadataEdition(ctx, tx, `UPDATE metadata_edition e SET provider_id=b.provider_id,
		provider_release_id=b.provider_release_id,decision_id=gen_random_uuid() FROM provider_local_release b
		WHERE e.release_id=? AND e.position_id IS NULL AND e.admitted AND NOT e.pinned
		AND e.provider_release_id=? AND b.local_release_id=e.release_id AND b.provider_release_id=?`,
		album.ReleaseID, album.Current.ProviderReleaseID, album.Proposed.ProviderReleaseID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPublicationAdmissionConflict
	}
	if err != nil {
		return err
	}
	if plan == nil {
		return reconcileAlbumSelection(ctx, tx, album.ReleaseID, albumPolicySwitch, source, nil)
	}
	for _, step := range plan {
		actual, err := readMetadataEdition(ctx, tx, album.ReleaseID, step.position)
		if err != nil {
			return err
		}
		if actual.Pinned || actual.ProviderID != step.choice.ProviderID || actual.ProviderReleaseID != step.choice.ProviderReleaseID ||
			actual.ProviderTrackID != step.choice.ProviderTrackID {
			return ErrPublicationAdmissionConflict
		}
		if err := step.apply(ctx, tx); err != nil {
			return err
		}
	}
	return nil
}
