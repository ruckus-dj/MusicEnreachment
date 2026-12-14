package persistence

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// PublicationObsoleteOutputCandidate binds the observed CURRENT publication to
// the exact namespace claim needed to prepare cleanup before filesystem install.
type PublicationObsoleteOutputCandidate struct {
	Publication      TrackPublication
	NamespaceClaimID uuid.UUID
}

// ReadPublicationObsoleteOutputCandidate reads old CURRENT and its file claim
// while verifying the delivery guard. It performs no filesystem I/O.
func (repository *SetupManagerRepository) ReadPublicationObsoleteOutputCandidate(ctx context.Context, guard PublicationDeliveryGuard, nextRelativePath string) (*PublicationObsoleteOutputCandidate, error) {
	if err := validatePublicationDeliveryGuard(guard); err != nil {
		return nil, err
	}
	if !frozenPublicationRelativePath(nextRelativePath) {
		return nil, errors.New("read publication obsolete output candidate: invalid next path")
	}
	var candidate *PublicationObsoleteOutputCandidate
	err := repository.db.RunInTx(ctx, publicationStartSnapshotOptions(), func(ctx context.Context, tx bun.Tx) error {
		delivery, err := readLivePublicationDelivery(ctx, tx, guard, "read publication obsolete output candidate", true)
		if err != nil || delivery == nil || delivery.Attempt.ExpectedGeneration == nil {
			return err
		}
		attempt := &delivery.Attempt
		if nextRelativePath == "" {
			return nil
		}
		var current TrackPublication
		if err := tx.NewSelect().Model(&current).Where("position_id=?", attempt.PositionID).Scan(ctx); err != nil {
			return fmt.Errorf("read publication obsolete output candidate: read current publication: %w", err)
		}
		if current.Generation != *attempt.ExpectedGeneration || current.RelativePath == nextRelativePath {
			return nil
		}
		var namespaceClaim PublicationNamespaceClaim
		if err := tx.NewSelect().Model(&namespaceClaim).Where("epoch=? AND relative_path=? AND node_kind='file' AND owner_position_id=?", current.Epoch, current.RelativePath, current.PositionID).Scan(ctx); err != nil {
			return fmt.Errorf("read publication obsolete output candidate: read file claim: %w", err)
		}
		var reserved bool
		if err := tx.NewRaw(`SELECT EXISTS(SELECT 1 FROM publication_namespace_reservation WHERE namespace_claim_id=? AND position_id=? AND generation=?)`, namespaceClaim.ID, current.PositionID, current.Generation).Scan(ctx, &reserved); err != nil {
			return fmt.Errorf("read publication obsolete output candidate: check reservation: %w", err)
		}
		if !reserved {
			return nil
		}
		candidate = &PublicationObsoleteOutputCandidate{Publication: current, NamespaceClaimID: namespaceClaim.ID}
		return nil
	})
	return candidate, err
}

func validateObsoletePublicationOutputCleanup(proof *ObsoletePublicationOutputCleanupAdmission, previous *TrackPublication, attempt *TrackPublicationAttempt, nextRelativePath string) error {
	if previous == nil || previous.RelativePath == nextRelativePath {
		if proof != nil {
			return errors.New("commit publication result: unexpected obsolete output cleanup proof")
		}
		return nil
	}
	if proof == nil {
		return errors.New("commit publication result: superseded output cleanup proof is required")
	}
	var ownership PublicationCurrentOwnership
	if err := decodeStrictJSON(previous.Ownership, &ownership); err != nil || ownership.Version != PublicationCurrentOwnershipVersion {
		return errors.New("commit publication result: current output ownership is invalid")
	}
	identity := ownership.Identity
	if identity.SizeBytes == nil || *identity.SizeBytes < 0 || identity.MTime == nil ||
		proof.Epoch != previous.Epoch || proof.PositionID != previous.PositionID || proof.Generation != previous.Generation ||
		proof.RelativePath != previous.RelativePath || proof.FileSize != *identity.SizeBytes || proof.ModifiedAt.UnixMicro() != *identity.MTime ||
		proof.NamespaceClaimID == uuid.Nil {
		return errors.New("commit publication result: obsolete output cleanup proof does not match CURRENT")
	}
	if attempt == nil || proof.PositionID != attempt.PositionID || proof.Generation == attempt.CandidateGeneration {
		return errors.New("commit publication result: obsolete output cleanup proof has invalid generation")
	}
	return nil
}
