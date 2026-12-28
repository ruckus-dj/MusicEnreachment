//go:build integration

package persistence

import (
	"context"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// SyncMetadataPositionsForTest applies the production snapshot rules to raw fixture positions.
var SyncMetadataPositionsForTest = syncMetadataPositions

// WriteCatalogBindingForTest keeps changes to an existing fixture graph on the catalog writer.
var WriteCatalogBindingForTest = writeCatalogBinding

// SetMetadataEdition pins a bound edition for an album or a single position.
// A nil position addresses the album. A nil edition removes the pin.
// Supplying the provider seeds an already admitted, unpinned album instead.
func (repository *SetupManagerRepository) SetMetadataEdition(ctx context.Context, releaseID, positionID, providerReleaseID uuid.UUID, admittedProvider ...uuid.UUID) error {
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var owner uuid.UUID
		if err := tx.NewRaw(`SELECT id FROM local_release WHERE id=?
			AND (?::uuid=?::uuid OR EXISTS (SELECT 1 FROM release_track WHERE id=? AND release_id=local_release.id))`,
			releaseID, positionID, uuid.Nil, positionID).Scan(ctx, &owner); err != nil {
			return err
		}
		// Lock bindings before metadata_edition in the same order as bulk selection.
		if err := lockAlbumEditionBindings(ctx, tx, releaseID); err != nil {
			return err
		}
		ids := []uuid.UUID{releaseID}
		if err := lockMatchingAlbumRows(ctx, tx, ids); err != nil {
			return err
		}
		if err := lockAlbumSelection(ctx, tx, ids); err != nil {
			return err
		}
		if len(admittedProvider) != 0 {
			if len(admittedProvider) != 1 || positionID != uuid.Nil {
				return ErrPublicationAdmissionConflict
			}
			_, err := writeMetadataEdition(ctx, tx, `INSERT INTO metadata_edition
				(release_id,provider_id,provider_release_id,pinned,admitted) VALUES (?,?,?,false,true)`,
				releaseID, admittedProvider[0], providerReleaseID)
			return err
		}
		return setMetadataEditionTx(ctx, tx, releaseID, positionID, providerReleaseID)
	})
}
