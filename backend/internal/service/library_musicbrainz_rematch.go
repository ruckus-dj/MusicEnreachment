package service

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func validMusicBrainzEntityRematch(kind string, localID, oldMBID, targetMBID uuid.UUID) bool {
	return (kind == "artist" || kind == "recording") && localID != uuid.Nil &&
		oldMBID != uuid.Nil && targetMBID != uuid.Nil && oldMBID != targetMBID
}

func (service *LibraryReleaseRematch) StartEntity(ctx context.Context, kind string, localID, oldMBID, targetMBID uuid.UUID) (uuid.UUID, error) {
	if service == nil || service.library == nil || service.provider == nil {
		return uuid.Nil, ErrLibraryReleaseRematchUnavailable
	}
	if !validMusicBrainzEntityRematch(kind, localID, oldMBID, targetMBID) {
		return uuid.Nil, ErrLibraryReleaseRematchInvalid
	}
	if err := service.library.AuthorizeLibraryMusicBrainzRematch(ctx, kind, localID, oldMBID); err != nil {
		return uuid.Nil, err
	}
	operation, err := service.provider.StartMusicBrainzEntityRematchCandidate(ctx, kind, localID, oldMBID, targetMBID)
	if err != nil {
		return uuid.Nil, fmt.Errorf("start library musicbrainz entity rematch candidate lookup: %w", err)
	}
	if operation == nil {
		return uuid.Nil, ErrLibraryReleaseRematchUnavailable
	}
	return operation.ID, nil
}

func (service *LibraryReleaseRematch) captureEntity(ctx context.Context, intent persistence.LibraryMusicBrainzRematchIntent) (persistence.LibraryMusicBrainzRematchIntent, error) {
	if service == nil || service.library == nil || service.provider == nil || service.settings == nil {
		return intent, ErrLibraryReleaseRematchUnavailable
	}
	if !validMusicBrainzEntityRematch(intent.Kind, intent.LocalID, intent.OldMBID, intent.TargetMBID) {
		return intent, ErrLibraryReleaseRematchInvalid
	}
	source, err := service.provider.ResolveCurrentMusicBrainzSource(ctx)
	if err != nil {
		return intent, err
	}
	hours, err := service.settings.GetMusicBrainzMetadataTTLHours(ctx)
	if err != nil {
		return intent, err
	}
	intent.Source = source
	intent.FreshAfter = time.Now().UTC().Add(-time.Duration(hours) * time.Hour)
	return intent, nil
}

func (service *LibraryReleaseRematch) EntityCandidate(ctx context.Context, intent persistence.LibraryMusicBrainzRematchIntent) (persistence.LibraryMusicBrainzRematchCandidate, error) {
	intent, err := service.captureEntity(ctx, intent)
	if err != nil {
		return persistence.LibraryMusicBrainzRematchCandidate{}, err
	}
	return service.library.ReadLibraryMusicBrainzRematchCandidate(ctx, intent)
}

func (service *LibraryReleaseRematch) ConfirmEntity(ctx context.Context, intent persistence.LibraryMusicBrainzRematchIntent, digest string) error {
	intent, err := service.captureEntity(ctx, intent)
	if err != nil {
		return err
	}
	return service.library.ConfirmLibraryMusicBrainzRematch(ctx, intent, digest)
}
