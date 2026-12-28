package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type publicationAssetRepository interface {
	ReadPublicationAssetPreparation(context.Context, uuid.UUID, int64, int) (*persistence.PublicationAssetPreparation, error)
	CommitPublicationAssetPreparation(context.Context, persistence.RiverInserter, persistence.PublicationDeliveryGuard, persistence.PublicationAssetCurrentInput, persistence.PublicationPreparedLyrics) (bool, error)
	GetInstallation(context.Context, uuid.UUID) (*persistence.ToolInstallation, error)
}

type publicationAssetSettings interface {
	GetOutputDirectory(context.Context) (string, bool, error)
	GetToolsDirectory(context.Context) (string, bool, error)
}

// PublicationAssetPreparer resolves lyrics outside the installation queue. It
// never claims a publication delivery or acquires its mutation locks.
type PublicationAssetPreparer struct {
	repository publicationAssetRepository
	river      persistence.RiverInserter
	lyrics     *PublicationLyricsResolver
	registry   publicationAssetSettings
	platform   tools.Platform
	commands   PublicationCommandRunner
}

func NewPublicationAssetPreparer(
	repository publicationAssetRepository, river persistence.RiverInserter, lyrics *PublicationLyricsResolver,
	registry publicationAssetSettings, platform tools.Platform, commands PublicationCommandRunner,
) *PublicationAssetPreparer {
	return &PublicationAssetPreparer{
		repository: repository, river: river, lyrics: lyrics,
		registry: registry, platform: platform, commands: commands,
	}
}

func (service *PublicationAssetPreparer) PreparePublicationAssets(ctx context.Context, operationID uuid.UUID, jobID int64, attempt int) error {
	if service == nil || service.repository == nil || service.river == nil || operationID == uuid.Nil || jobID <= 0 || attempt <= 0 {
		return errors.New("publication asset preparation dependencies or identity are incomplete")
	}
	capture, err := service.repository.ReadPublicationAssetPreparation(ctx, operationID, jobID, attempt)
	if err != nil {
		return fmt.Errorf("read publication asset preparation: %w", err)
	}
	if capture == nil {
		return nil // Already handed off or superseded.
	}
	var result persistence.PublicationPreparedLyrics
	switch input := capture.Input; {
	case capture.Current.InitialLyrics != nil:
		audio := persistence.PublicationAudioInput{AnalysedMetadata: capture.Current.Metadata, LyricsMatch: capture.Current.LyricsMatch}
		var tags map[string][]string
		if audio.AnalysedMetadata != nil {
			tags = cloneTagMap(audio.AnalysedMetadata.Tags)
		}
		acquisition, err := resolveInitialPublicationLyricsWithSetting(ctx, service.lyrics, *capture.Current.InitialLyrics,
			tags, audio.LyricsLookupMetadata(), capture.Current.LRCLIBEnabled, capture.Current.LyricsMode)
		if err != nil {
			return fmt.Errorf("prepare initial publication lyrics: %w", err)
		}
		result = persistence.PublicationPreparedLyrics{
			Mode: capture.Current.LyricsMode, Source: acquisition.Source, Lyrics: acquisition.Lyrics,
			SHA256: acquisition.SHA256, WarningCode: acquisition.WarningCode, LookupKey: acquisition.LookupKey,
		}
	case input.ProviderTags != nil && input.ProviderTags.Refresh != nil && input.ProviderTags.Refresh.MetadataRequestID != uuid.Nil:
		if capture.ApprovedLyrics == nil {
			return persistence.ErrPublicationAdmissionConflict
		}
		result = *capture.ApprovedLyrics
	case input.ProviderTags != nil && input.ProviderTags.CheckLyrics:
		result, err = service.prepareProviderTagLyrics(ctx, capture)
		if err != nil {
			return fmt.Errorf("prepare provider tag lyrics: %w", err)
		}
	case input.AutomaticLyricsRetry != nil:
		result, err = service.prepareAutomaticLyricsRetry(ctx, capture)
		if err != nil {
			return fmt.Errorf("prepare automatic publication lyrics retry: %w", err)
		}
	default:
		return errors.New("publication does not require lyrics preparation")
	}
	if _, err := service.repository.CommitPublicationAssetPreparation(ctx, service.river, capture.Guard, capture.Current, result); err != nil {
		return fmt.Errorf("handoff prepared publication: %w", err)
	}
	return nil
}
