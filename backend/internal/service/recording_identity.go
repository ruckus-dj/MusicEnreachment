package service

import (
	"context"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func (service *LibraryReleaseRematch) StartRecordingIdentityLookup(ctx context.Context, intent persistence.RecordingIdentityIntent) (uuid.UUID, error) {
	if service == nil || service.library == nil || service.provider == nil {
		return uuid.Nil, ErrLibraryReleaseRematchUnavailable
	}
	op, err := service.provider.StartRecordingIdentityLookup(ctx, intent)
	if err != nil {
		return uuid.Nil, err
	}
	if op == nil || op.ID == uuid.Nil {
		return uuid.Nil, ErrLibraryReleaseRematchUnavailable
	}
	return op.ID, nil
}

func (service *LibraryReleaseRematch) PreviewRecordingIdentity(ctx context.Context, intent persistence.RecordingIdentityIntent) (persistence.RecordingIdentityPreview, error) {
	if service == nil || service.library == nil {
		return persistence.RecordingIdentityPreview{}, ErrLibraryReleaseRematchUnavailable
	}
	return service.library.PreviewRecordingIdentity(ctx, intent, service.library)
}

// The repository resolves replay before inspecting live configuration or bindings.
func (service *LibraryReleaseRematch) ConfirmRecordingIdentity(ctx context.Context, command persistence.RecordingIdentityConfirmation) (persistence.RecordingIdentityReceipt, error) {
	if service == nil || service.library == nil {
		return persistence.RecordingIdentityReceipt{}, ErrLibraryReleaseRematchUnavailable
	}
	return service.library.ConfirmRecordingIdentity(ctx, command, service.library)
}

func (service *LibraryReleaseRematch) ReadRecordingIdentityReceipt(ctx context.Context, releaseID, requestID uuid.UUID) (persistence.RecordingIdentityReceipt, error) {
	if service == nil || service.library == nil {
		return persistence.RecordingIdentityReceipt{}, ErrLibraryReleaseRematchUnavailable
	}
	if releaseID == uuid.Nil || requestID == uuid.Nil {
		return persistence.RecordingIdentityReceipt{}, persistence.ErrRecordingIdentityInvalid
	}
	return service.library.ReadRecordingIdentityReceipt(ctx, releaseID, requestID)
}
