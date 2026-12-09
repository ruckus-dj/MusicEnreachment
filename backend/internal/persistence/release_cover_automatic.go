package persistence

import (
	"context"
	"crypto/sha256"
	"errors"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// SelectAutomaticFirstCover selects exactly the cached edition front. It
// never changes a manual or existing nonmatching effective selection.
func (repository *LibraryRepository) SelectAutomaticFirstCover(ctx context.Context, releaseID, editionID uuid.UUID, revision int64, data []byte, mime string) error {
	if editionID == uuid.Nil {
		return ErrPublicationAlbumEditionChanged
	}
	if err := validateNewReleaseCoverImage(uuid.New(), data, mime); err != nil {
		return err
	}
	digest := sha256.Sum256(data)
	_, err := repository.mutateReleaseCover(ctx, releaseID, revision, func(tx bun.Tx, cover ReleaseCover) error {
		mbid, linked, err := readReleaseMusicBrainzReleaseID(ctx, tx, releaseID, true)
		if err != nil {
			return err
		}
		if !linked || mbid != editionID.String() {
			return ErrPublicationAlbumEditionChanged
		}
		if cover.Mode != "automatic" || cover.AcquisitionOwner != nil {
			return ErrReleaseCoverConflict
		}
		if cover.SelectedGeneration != nil {
			previous, err := readAutomaticFirstSourceCoverDecision(ctx, tx, releaseID)
			if err != nil {
				return err
			}
			if previous == nil || previous.SelectedGeneration != *cover.SelectedGeneration {
				return ErrReleaseCoverConflict
			}
		}
		front, err := readAutomaticFirstCoverFront(ctx, tx, editionID)
		if err != nil {
			return err
		}
		if front.Status != CoverArtArchiveFrontPresent || string(front.Digest) != string(digest[:]) {
			return ErrPublicationAlbumArtworkChanged
		}
		_, err = tx.ExecContext(ctx, `UPDATE release_publication_cover SET revision=revision+1,selected_generation=?,
			selected_bytes=?,selected_mime=?,selected_sha256=?,selected_size=?,automatic_source_cover=NULL,warning=NULL,updated_at=now() WHERE release_id=?`,
			uuid.New(), data, mime, digest[:], len(data), releaseID)
		return err
	})
	return err
}

// RecordAutomaticReleaseCoverSelection commits a complete acquisition result.
// There is no intermediate owner to strand on worker cancellation: the durable
// reconciliation delivery may simply repeat the lookup after a failure.
func (repository *LibraryRepository) RecordAutomaticReleaseCoverSelection(ctx context.Context, releaseID uuid.UUID, revision int64, data []byte, mime string, warning *string) (ReleaseCover, error) {
	return repository.recordAutomaticReleaseCoverSelection(ctx, releaseID, revision, data, mime, warning, nil)
}

// RecordAutomaticReleaseCoverSelectionForMBID commits a provider image only if
// the release still points at the exact MusicBrainz release that produced it.
// The binding row is locked and compared in the same transaction as the cover
// CAS so a concurrent provider rebind cannot persist stale artwork.
func (repository *LibraryRepository) RecordAutomaticReleaseCoverSelectionForMBID(ctx context.Context, releaseID uuid.UUID, revision int64, data []byte, mime string, warning *string, expectedMBID string) (ReleaseCover, error) {
	if expectedMBID == "" {
		return ReleaseCover{}, errors.New("release cover provider MBID is required")
	}
	return repository.recordAutomaticReleaseCoverSelection(ctx, releaseID, revision, data, mime, warning, &expectedMBID)
}

func (repository *LibraryRepository) recordAutomaticReleaseCoverSelection(ctx context.Context, releaseID uuid.UUID, revision int64, data []byte, mime string, warning *string, expectedMBID *string) (ReleaseCover, error) {
	if len(data) > 0 {
		if err := validateNewReleaseCoverImage(uuid.New(), data, mime); err != nil {
			return ReleaseCover{}, err
		}
	}
	return repository.mutateReleaseCover(ctx, releaseID, revision, func(tx bun.Tx, current ReleaseCover) error {
		if current.Mode != "automatic" || current.AcquisitionOwner != nil {
			return ErrReleaseCoverConflict
		}
		if expectedMBID != nil {
			linkedMBID, linked, err := readReleaseMusicBrainzReleaseID(ctx, tx, releaseID, true)
			if err != nil {
				return err
			}
			if !linked || linkedMBID != *expectedMBID {
				return ErrReleaseCoverConflict
			}
		}
		if len(data) == 0 {
			_, err := tx.ExecContext(ctx, `UPDATE release_publication_cover SET revision=revision+1,warning=?,updated_at=now() WHERE release_id=?`, warning, releaseID)
			return err
		}
		digest := sha256.Sum256(data)
		if current.SelectedGeneration != nil && string(current.SelectedSHA256) == string(digest[:]) && current.SelectedMIME != nil && *current.SelectedMIME == mime {
			if current.Warning == nil {
				return nil
			}
			_, err := tx.ExecContext(ctx, `UPDATE release_publication_cover SET revision=revision+1,warning=NULL,updated_at=now() WHERE release_id=?`, releaseID)
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE release_publication_cover SET revision=revision+1,selected_generation=?,selected_bytes=?,selected_mime=?,selected_sha256=?,selected_size=?,warning=NULL,updated_at=now() WHERE release_id=?`, uuid.New(), data, mime, digest[:], int64(len(data)), releaseID)
		return err
	})
}
