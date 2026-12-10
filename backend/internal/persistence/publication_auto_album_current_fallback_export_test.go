//go:build integration

package persistence

import (
	"context"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

func RequestCurrentFallbackAutoAlbumForTest(ctx context.Context, repository *SetupManagerRepository, operationID, runID, groupID uuid.UUID) error {
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return err
		}
		if err := lockSourceFingerprintMutations(ctx, tx); err != nil {
			return err
		}
		return repository.requestAutoAlbumPublication(ctx, tx, operationID, runID, groupID)
	})
}

func ValidateCurrentFallbackAutoAlbumForTest(ctx context.Context, repository *SetupManagerRepository, request *PublicationAutoAlbumRequest) error {
	return ValidateCurrentFallbackAutoAlbumPositionForTest(ctx, repository, request, request.Scope[0])
}

func ValidateCurrentFallbackAutoAlbumPositionForTest(ctx context.Context, repository *SetupManagerRepository, request *PublicationAutoAlbumRequest, position PublicationAutoAlbumPosition) error {
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		source := position.Sources[0]
		return validatePublicationAutoAlbum(ctx, tx, PublicationAdmission{
			PositionID: position.PositionID, ExpectedReleaseID: request.ReleaseID, ExpectedEpoch: request.OutputEpoch,
			Source: &PublicationSourceSelection{WorkID: source.WorkID, MediaVariantID: source.MediaVariantID, LocationID: source.LocationID},
		}, request)
	})
}
