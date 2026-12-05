package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

var (
	ErrLibraryReleaseRematchUnavailable = errors.New("library musicbrainz rematch is unavailable")
	ErrLibraryReleaseRematchInvalid     = errors.New("library musicbrainz rematch selection is invalid")
)

// LibraryReleaseRematch coordinates explicit target acquisition and confirmed
// rematching. The repository owns the live binding, source and output fences.
type LibraryReleaseRematch struct {
	library  *persistence.LibraryRepository
	provider *ProviderFetchService
	settings *settings.Registry
}

func NewLibraryReleaseRematch(library *persistence.LibraryRepository, provider *ProviderFetchService, registry *settings.Registry) *LibraryReleaseRematch {
	return &LibraryReleaseRematch{library: library, provider: provider, settings: registry}
}

func (service *LibraryReleaseRematch) Start(ctx context.Context, localID, oldMBID, targetMBID uuid.UUID) (uuid.UUID, error) {
	if service == nil || service.library == nil || service.provider == nil {
		return uuid.Nil, ErrLibraryReleaseRematchUnavailable
	}
	if localID == uuid.Nil || oldMBID == uuid.Nil || targetMBID == uuid.Nil || oldMBID == targetMBID {
		return uuid.Nil, ErrLibraryReleaseRematchInvalid
	}
	if err := service.library.AuthorizeLibraryReleaseRematch(ctx, localID, oldMBID); err != nil {
		return uuid.Nil, err
	}
	operation, err := service.provider.StartMusicBrainzRematchCandidate(ctx, localID, oldMBID, targetMBID)
	if err != nil {
		return uuid.Nil, fmt.Errorf("start library musicbrainz rematch candidate lookup: %w", err)
	}
	if operation == nil {
		return uuid.Nil, ErrLibraryReleaseRematchUnavailable
	}
	return operation.ID, nil
}

func (service *LibraryReleaseRematch) capture(ctx context.Context, intent persistence.LibraryReleaseRematchIntent) (persistence.LibraryReleaseRematchIntent, error) {
	if service == nil || service.library == nil || service.provider == nil || service.settings == nil {
		return intent, ErrLibraryReleaseRematchUnavailable
	}
	if intent.LocalID == uuid.Nil || intent.OldMBID == uuid.Nil || intent.TargetMBID == uuid.Nil || intent.OldMBID == intent.TargetMBID {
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

func (service *LibraryReleaseRematch) Candidate(ctx context.Context, intent persistence.LibraryReleaseRematchIntent) (persistence.LibraryReleaseRematchCandidate, error) {
	intent, err := service.capture(ctx, intent)
	if err != nil {
		return persistence.LibraryReleaseRematchCandidate{}, err
	}
	return service.library.ReadLibraryReleaseRematchCandidate(ctx, intent)
}

func (service *LibraryReleaseRematch) Preview(ctx context.Context, intent persistence.LibraryReleaseRematchIntent) (string, error) {
	intent, err := service.capture(ctx, intent)
	if err != nil {
		return "", err
	}
	return service.library.PreviewLibraryReleaseRematch(ctx, intent)
}

func (service *LibraryReleaseRematch) Confirm(ctx context.Context, intent persistence.LibraryReleaseRematchIntent, confirmation persistence.LibraryReleaseRematchConfirmation) error {
	if confirmation.RequestID == uuid.Nil {
		return ErrLibraryReleaseRematchInvalid
	}
	intent, err := service.capture(ctx, intent)
	if err != nil {
		return err
	}
	return service.library.ConfirmLibraryReleaseRematch(ctx, intent, confirmation)
}
