package service

import (
	"context"
	"errors"
	"os"

	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/metadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type metadataLyricsDelivery interface {
	ReadMetadataLyricsRequest(context.Context, *persistence.PublicationLyricsLookup) (*persistence.MetadataLyricsRequest, error)
	CompleteMetadataLyrics(context.Context, *persistence.PublicationLyricsLookup, int64, int, *persistence.PublicationPreparedLyrics) error
}

func (service *LibraryPublications) prepareMetadataLyrics(ctx context.Context, row *persistence.PublicationLyricsLookup, jobID int64, attempt int) error {
	repository, ok := service.repository.(metadataLyricsDelivery)
	if !ok {
		return errors.New("metadata lyrics delivery unavailable")
	}
	capture, err := repository.ReadMetadataLyricsRequest(ctx, row)
	if err != nil {
		return err
	}
	if capture == nil {
		return repository.CompleteMetadataLyrics(ctx, row, jobID, attempt, nil)
	}
	current := capture.Current
	request := PublicationLyricsResolutionRequest{Metadata: current.LyricsMatch, LyricsMode: current.LyricsMode}
	var measured float64
	if request.Metadata.Duration <= 0 {
		measured, err = measureMetadataLyricsCurrent(ctx, capture)
		if err != nil {
			return err
		}
		if measured <= 0 {
			return service.FailPublicationLyrics(ctx, row.OperationID, jobID, attempt, "lyrics_lookup_failed", deliverydiagnostic.Facts{})
		}
		request.Metadata.Duration = measured
		if capture.CanReuse && persistence.PublicationLyricsKey(request.Metadata, current.LyricsMode) == current.LyricsLookupKey {
			return repository.CompleteMetadataLyrics(ctx, row, jobID, attempt, &persistence.PublicationPreparedLyrics{
				Source: "none", KeepCurrent: true, MeasuredDuration: measured,
			})
		}
	}
	resolved, err := service.lyrics.withConfirmedReplies().ResolveWithEnabled(ctx, request, current.LRCLIBEnabled)
	if err != nil {
		return err
	}
	if resolved.LookupKey == "" {
		return errors.New("metadata lyrics lookup failed")
	}
	reply := persistence.PublicationPreparedLyrics{
		Source: resolved.Source, Lyrics: resolved.Lyrics, SHA256: resolved.SHA256, Mode: current.LyricsMode,
		LookupKey: resolved.LookupKey, WarningCode: resolved.WarningCode, MeasuredDuration: measured,
	}
	return repository.CompleteMetadataLyrics(ctx, row, jobID, attempt, &reply)
}

func measureMetadataLyricsCurrent(ctx context.Context, capture *persistence.MetadataLyricsRequest) (float64, error) {
	dir, file, err := copyAutomaticLyricsRetryCurrent(ctx, capture.Root, capture.Rewrite)
	if err != nil {
		return 0, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	observed, err := (metadata.Reader{}).Read(ctx, file, metadata.ReadRequest{Properties: true})
	if err != nil || observed.Properties == nil {
		return 0, err
	}
	return observed.Properties.Length.Seconds(), nil
}
