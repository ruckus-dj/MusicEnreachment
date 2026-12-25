package service

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/metadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type automaticLyricsRetryStageValidator interface {
	ValidateAutomaticLyricsRetry(context.Context, string, persistence.PublicationInputs, string) (PublicationStageObservation, error)
}

type nativeFlacArtworkMetadataWriter struct{}

func (nativeFlacArtworkMetadataWriter) WriteFlacTagsPreservingArtwork(ctx context.Context, path string, tags map[string][]string, before metadata.FlacArtworkSnapshot) (metadata.WriteResult, error) {
	return metadata.WriteFlacTagsPreservingArtwork(ctx, path, tags, before)
}

func optionalLyricsTags(mandatory map[string][]string, frozen *persistence.PublicationManualLyricsInput) (map[string][]string, string, error) {
	requested := cloneTagMap(mandatory)
	switch frozen.State {
	case "value":
		validated, err := lrclib.ValidateSyncedLyrics(frozen.Value)
		if err != nil || validated == "" || validated != frozen.Value {
			return nil, "", errors.New("frozen optional lyrics are not valid synced LRC")
		}
		requested["LYRICS"] = []string{frozen.Value}
		return requested, frozen.Value, nil
	case "explicit_empty":
		requested["LYRICS"] = []string{}
		return requested, "", nil
	default:
		return nil, "", fmt.Errorf("unsupported frozen optional lyrics state %q", frozen.State)
	}
}

func automaticLyricsRetryLookupInputs(capture metadata.Capture, probedDuration float64, match lrclib.Metadata) (map[string][]string, lrclib.Metadata) {
	tags := cloneTagMap(capture.Tags)
	for name := range tags {
		if strings.EqualFold(strings.TrimSpace(name), "LYRICS") {
			delete(tags, name)
		}
	}
	audio := persistence.PublicationAudioInput{
		LyricsMatch:      match,
		AnalysedMetadata: &persistence.PublicationAnalysedMetadata{Tags: tags, DurationSeconds: &probedDuration},
	}
	return tags, audio.LyricsLookupMetadata()
}
