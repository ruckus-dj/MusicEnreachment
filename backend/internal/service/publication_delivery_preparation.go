package service

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/metadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

func (executor *PublicationExecutor) simplePublicationPreparation(
	ctx context.Context,
	attempt *persistence.TrackPublicationAttempt,
	input persistence.PublicationInputs,
	guard persistence.PublicationDeliveryGuard,
	commands *simplePublicationTrackingRunner,
) (PublicationSimplePreparation, error) {
	resolver := NewPublicationPinnedToolsResolver(executor.repository, simplePublicationToolCommands{runner: commands}, executor.platform)
	toolPair, validTools, err := resolver.Resolve(ctx, guard, input.Tools)
	if err != nil || !validTools {
		return PublicationSimplePreparation{}, errors.Join(err, errors.New("pinned publication tools are unavailable"))
	}
	validator := executor.stageValidator
	if validator == nil {
		real := RealPublicationStageValidator{
			MetadataReader: metadata.Reader{}, Tools: NewGuardedPublicationPinnedTools(resolver, guard),
		}
		if runner, ok := commands.PublicationCommandRunner().(PublicationFileCommandRunner); ok {
			real.Probe = func(ctx context.Context, executable string, input sourcefs.RegularFile, container publication.AudioContainer) ([]byte, error) {
				demuxer, _ := publication.InputDemuxer(container)
				request, err := tools.BuildPublicationFileCommandRequest(executable, demuxer, nil)
				if err != nil {
					return nil, err
				}
				var output []byte
				err = input.Borrow(ctx, func(file *os.File) error {
					request.Input = file
					result, err := runner.RunFile(ctx, request)
					output = result.Output
					return err
				})
				return output, err
			}
		}
		if input.ManualLyrics != nil {
			validator = simpleManualLyricsValidator{validator: real}
		} else {
			validator = real
		}
	}
	writer := executor.metadata
	if writer == nil {
		writer = metadata.Writer{}
	}
	var coverInput *persistence.PublicationAttemptCoverInput
	if (input.Audio != nil && input.AudioUpgrade == nil && input.SourceRepublish == nil) || input.ManualCover != nil {
		receipt, found, readErr := executor.repository.PublicationAttemptCoverInputForDelivery(ctx, guard)
		if readErr != nil {
			return PublicationSimplePreparation{}, fmt.Errorf("read frozen publication cover receipt: %w", readErr)
		}
		if input.ManualCover != nil && !found {
			return PublicationSimplePreparation{}, errors.New("manual cover receipt is unavailable")
		}
		if found {
			coverInput = &receipt
		}
	}
	lyrics := attempt.PreparedLyrics
	if attempt.CurrentFirstStart != nil {
		lyrics = &attempt.CurrentFirstStart.Lyrics
	}
	return PublicationSimplePreparation{
		Commands: commands.PublicationCommandRunner(), FFmpegPath: toolPair.FFmpeg, FFprobePath: toolPair.FFprobe,
		Validator: validator, Metadata: writer, MetadataReader: metadata.Reader{},
		PreparedLyrics: lyrics, CoverInput: coverInput,
	}, nil
}
