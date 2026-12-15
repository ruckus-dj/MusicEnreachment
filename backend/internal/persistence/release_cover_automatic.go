package persistence

import (
	"context"
	"crypto/sha256"
	"errors"

	"github.com/google/uuid"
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
	_, err := repository.mutateReleaseCover(ctx, releaseID, revision, func(write *releaseCoverMutation) error {
		cover := write.current
		write.guardEdition(editionID.String(), ErrPublicationAlbumEditionChanged)
		if err := write.check(ctx, revision); err != nil {
			return err
		}
		if cover.Mode != "automatic" || cover.AcquisitionOwner != nil {
			return ErrReleaseCoverConflict
		}
		if cover.SelectedGeneration != nil {
			previous, err := readAutomaticFirstSourceCoverDecision(ctx, write.tx, releaseID)
			if err != nil {
				return err
			}
			if previous == nil || previous.SelectedGeneration != *cover.SelectedGeneration {
				return ErrReleaseCoverConflict
			}
		}
		write.guard(ErrPublicationAlbumArtworkChanged, `EXISTS (SELECT 1 `+automaticFirstCoverFrontRows+
			` AND r.front_status=? AND `+automaticFirstCoverFrontDigest+`=?)`, editionID, CoverArtArchiveFrontPresent, digest[:])
		return write.update(ctx, `selected_generation=?,
			selected_bytes=?,selected_mime=?,selected_sha256=?,selected_size=?,automatic_source_cover=NULL,warning=NULL`,
			uuid.New(), data, mime, digest[:], len(data))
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
// The binding is checked by the cover CAS and rechecked before commit.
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
	return repository.mutateReleaseCover(ctx, releaseID, revision, func(write *releaseCoverMutation) error {
		current := write.current
		if current.Mode != "automatic" || current.AcquisitionOwner != nil {
			return ErrReleaseCoverConflict
		}
		if expectedMBID != nil {
			write.guardEdition(*expectedMBID, ErrReleaseCoverConflict)
		}
		if len(data) == 0 {
			return write.update(ctx, `warning=?`, warning)
		}
		digest := sha256.Sum256(data)
		if current.SelectedGeneration != nil && string(current.SelectedSHA256) == string(digest[:]) && current.SelectedMIME != nil && *current.SelectedMIME == mime {
			if current.Warning == nil {
				return nil
			}
			return write.update(ctx, `warning=NULL`)
		}
		return write.update(ctx, `selected_generation=?,selected_bytes=?,selected_mime=?,selected_sha256=?,selected_size=?,warning=NULL`, uuid.New(), data, mime, digest[:], int64(len(data)))
	})
}
