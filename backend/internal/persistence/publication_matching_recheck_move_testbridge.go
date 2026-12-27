//go:build integration

package persistence

import (
	"context"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// ReadMatchingRecheckMoveProtectionForTest stamps synthetic move receipts in
// the executor integration fixtures without duplicating the production digest.
func ReadMatchingRecheckMoveProtectionForTest(ctx context.Context, tx bun.Tx, release, position uuid.UUID) (string, error) {
	return readMatchingRecheckProtection(ctx, tx, release, position)
}

// ReleaseQueuedLocalFirstSelectionsForTest exercises the queued branch without resetting output.
func ReleaseQueuedLocalFirstSelectionsForTest(ctx context.Context, tx bun.Tx, epoch uuid.UUID) error {
	return releaseQueuedLocalFirstSelections(ctx, tx, epoch)
}

// LocalFirstSelectionCandidateForTest tests the grant before any selection locks are taken.
func LocalFirstSelectionCandidateForTest(album *PublicationAutoAlbumRequest, position uuid.UUID, source FirstPublicationSource) bool {
	layout, _ := localFirstSelectionCandidate(album, position, source.AssociationID, source.Selection)
	return layout != nil
}
