package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	mbcatalog "github.com/ruckus/MusicEnreachment/backend/internal/catalog/musicbrainz"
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

type ReleaseRematchLookup struct {
	OperationID uuid.UUID
	TargetMBID  uuid.UUID
}

func (service *LibraryReleaseRematch) Start(ctx context.Context, localID, oldMBID uuid.UUID, target *uuid.UUID, selected *string) (ReleaseRematchLookup, error) {
	if service == nil || service.library == nil || service.provider == nil {
		return ReleaseRematchLookup{}, ErrLibraryReleaseRematchUnavailable
	}
	if localID == uuid.Nil || oldMBID == uuid.Nil || (target == nil) == (selected == nil) {
		return ReleaseRematchLookup{}, ErrLibraryReleaseRematchInvalid
	}
	var config settings.MusicBrainzConfig
	if selected != nil {
		if service.settings == nil {
			return ReleaseRematchLookup{}, ErrLibraryReleaseRematchUnavailable
		}
		var err error
		config, err = service.settings.GetMusicBrainzConfig(ctx)
		if err != nil {
			return ReleaseRematchLookup{}, err
		}
		var website string
		if config.Mode == "self-hosted" {
			website = config.BaseURL
		}
		id, err := mbcatalog.ParseRematchTarget(*selected, website)
		if err != nil {
			return ReleaseRematchLookup{}, ErrLibraryReleaseRematchInvalid
		}
		target = &id
	}
	if *target == uuid.Nil || oldMBID == *target {
		return ReleaseRematchLookup{}, ErrLibraryReleaseRematchInvalid
	}
	if err := service.library.AuthorizeLibraryReleaseRematch(ctx, localID, oldMBID); err != nil {
		return ReleaseRematchLookup{}, err
	}
	var operation *persistence.Operation
	var err error
	if selected != nil {
		// Pin the source to the configuration that admitted the URL. Admission
		// checks this identity again under the configuration lock.
		operation, err = service.provider.startRematchCandidate(ctx, localID, oldMBID, *target, &config)
	} else {
		operation, err = service.provider.StartMusicBrainzRematchCandidate(ctx, localID, oldMBID, *target)
	}
	if err != nil {
		return ReleaseRematchLookup{}, fmt.Errorf("start library musicbrainz rematch candidate lookup: %w", err)
	}
	if operation == nil {
		return ReleaseRematchLookup{}, ErrLibraryReleaseRematchUnavailable
	}
	return ReleaseRematchLookup{OperationID: operation.ID, TargetMBID: *target}, nil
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
	candidate, err := service.library.ReadLibraryReleaseRematchCandidate(ctx, intent)
	if err != nil {
		return persistence.LibraryReleaseRematchCandidate{}, err
	}
	candidate.SuggestedAssignments = rematchSuggestions(candidate)
	candidate.Matching = nil
	return candidate, nil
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
