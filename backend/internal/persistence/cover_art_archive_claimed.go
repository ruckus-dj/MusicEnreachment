package persistence

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// SaveClaimedCoverArtArchiveFront atomically accepts a verified front and
// settles its exact claim. It returns false for a stale claim or an original
// that could not be accepted.
func (repository *LibraryRepository) SaveClaimedCoverArtArchiveFront(ctx context.Context, release uuid.UUID, imageID string, token uuid.UUID, data []byte, mime string, observed *CoverArtArchiveResumeWitness) (bool, error) {
	return repository.saveClaimedCoverArtArchiveOriginal(ctx, release, imageID, token, data, mime, observed, true)
}

// SaveClaimedCoverArtArchiveImageData atomically accepts a verified numbered
// gallery original and settles its exact claim. An immutable different
// original is not an acceptance.
func (repository *LibraryRepository) SaveClaimedCoverArtArchiveImageData(ctx context.Context, release uuid.UUID, imageID string, token uuid.UUID, data []byte, mime string, observed *CoverArtArchiveResumeWitness) (bool, error) {
	if imageID == CoverArtOriginalUnresolvedFront {
		return false, errors.New("save claimed cover art archive image: image ID is required")
	}
	return repository.saveClaimedCoverArtArchiveOriginal(ctx, release, imageID, token, data, mime, observed, false)
}

// SaveClaimedUnprovenCoverArtArchiveFront consumes a live claim and stores a
// standalone front, without certifying a numbered original. An observed
// checkpoint is supplied only when the response contradicted it. A preferred
// Apple front makes the transaction a no-op.
func (repository *LibraryRepository) SaveClaimedUnprovenCoverArtArchiveFront(ctx context.Context, release uuid.UUID, claimID string, token uuid.UUID, data []byte, mime string, contradicted *CoverArtArchiveResumeWitness) (bool, error) {
	mime, digest, size, err := validateCoverArtArchiveBytes(data, mime)
	if err != nil {
		return false, fmt.Errorf("save claimed unproven cover art archive front: %w", err)
	}
	if err := validateCoverArtArchiveResumeWitness(contradicted, claimID, ""); err != nil {
		return false, fmt.Errorf("save claimed unproven cover art archive front: %w", err)
	}
	mbid := release.String()
	return repository.finishCoverArtOriginalRequest(ctx, release, claimID, token, CoverArtOriginalRequestConsumed, func(ctx context.Context, tx bun.Tx) (bool, error) {
		if err := saveCoverArtArchiveFrontTx(ctx, tx, mbid, "", data, mime, digest, size, true); err != nil {
			return false, err
		}
		if err := deleteObservedCoverArtArchiveResume(ctx, tx, release, contradicted); err != nil {
			return false, err
		}
		return false, repository.wakeAutomaticFirstCoverDemandTx(ctx, tx, automaticFirstCoverDemandKey{editionID: mbid})
	})
}

// SaveClaimedUnprovenCoverArtArchiveImageData consumes a live numbered claim
// and stores unproven bytes only for that same requested gallery image. It
// neither overwrites an immutable original nor deletes an unobserved
// checkpoint. An observed checkpoint is supplied only when contradicted.
func (repository *LibraryRepository) SaveClaimedUnprovenCoverArtArchiveImageData(ctx context.Context, release uuid.UUID, claimID, imageID string, token uuid.UUID, data []byte, mime string, contradicted *CoverArtArchiveResumeWitness) (bool, error) {
	if imageID == CoverArtOriginalUnresolvedFront || claimID != imageID {
		return false, errors.New("save claimed unproven cover art archive image: requested image does not match claim")
	}
	mime, digest, size, err := validateCoverArtArchiveBytes(data, mime)
	if err != nil {
		return false, fmt.Errorf("save claimed unproven cover art archive image: %w", err)
	}
	if err := validateCoverArtArchiveResumeWitness(contradicted, claimID, ""); err != nil {
		return false, fmt.Errorf("save claimed unproven cover art archive image: %w", err)
	}
	return repository.finishCoverArtOriginalRequest(ctx, release, claimID, token, CoverArtOriginalRequestConsumed, func(ctx context.Context, tx bun.Tx) (bool, error) {
		result, err := saveCoverArtArchiveImageDataTx(ctx, tx, release.String(), imageID, data, mime, digest, size, false)
		if err != nil {
			return false, err
		}
		if err := requireClaimedCoverArtWrite(result); err != nil {
			return false, err
		}
		return false, deleteObservedCoverArtArchiveResume(ctx, tx, release, contradicted)
	})
}

func (repository *LibraryRepository) saveClaimedCoverArtArchiveOriginal(ctx context.Context, release uuid.UUID, imageID string, token uuid.UUID, data []byte, mime string, observed *CoverArtArchiveResumeWitness, front bool) (bool, error) {
	mime, digest, size, err := validateCoverArtArchiveBytes(data, mime)
	if err != nil {
		return false, fmt.Errorf("save claimed cover art archive original: %w", err)
	}
	if err := validateCoverArtArchiveResumeWitness(observed, imageID, mime); err != nil {
		return false, fmt.Errorf("save claimed cover art archive original: %w", err)
	}
	mbid := release.String()
	return repository.finishCoverArtOriginalRequest(ctx, release, imageID, token, CoverArtOriginalRequestSucceeded, func(ctx context.Context, tx bun.Tx) (bool, error) {
		if front {
			if err := saveCoverArtArchiveFrontTx(ctx, tx, mbid, imageID, data, mime, digest, size, true); err != nil {
				return false, err
			}
			if err := repository.wakeAutomaticFirstCoverDemandTx(ctx, tx, automaticFirstCoverDemandKey{editionID: mbid}); err != nil {
				return false, err
			}
		} else if err := saveClaimedCoverArtArchiveGalleryTx(ctx, tx, mbid, imageID, data, mime, digest, size); err != nil {
			return false, err
		}
		return false, deleteObservedCoverArtArchiveResume(ctx, tx, release, observed)
	})
}

func saveClaimedCoverArtArchiveGalleryTx(ctx context.Context, tx bun.Tx, mbid, id string, data []byte, mime string, digest []byte, size int64) error {
	result, err := saveCoverArtArchiveImageDataTx(ctx, tx, mbid, id, data, mime, digest, size, true)
	if err != nil {
		return err
	}
	written, err := coverArtArchiveWriteApplied(result)
	if err != nil || written {
		return err
	}
	// A certified original is immutable. A concurrent exact winner accepts the
	// claim without rewriting that winner; a different winner does not.
	var existingMIME string
	var existingSHA []byte
	err = tx.NewRaw(`SELECT original_mime, sha256 FROM cover_art_archive_image
		WHERE release_mbid=? AND image_id=? AND original_mime IS NOT NULL`, mbid, id).Scan(ctx, &existingMIME, &existingSHA)
	if errors.Is(err, sql.ErrNoRows) {
		return errCoverArtOriginalNotApplied
	}
	if err != nil {
		return fmt.Errorf("inspect claimed gallery original: %w", err)
	}
	if existingMIME != mime || !bytes.Equal(existingSHA, digest) {
		return errCoverArtOriginalNotApplied
	}
	return nil
}

func requireClaimedCoverArtWrite(result sql.Result) error {
	written, err := coverArtArchiveWriteApplied(result)
	if err != nil {
		return err
	}
	if !written {
		return errCoverArtOriginalNotApplied
	}
	return nil
}
