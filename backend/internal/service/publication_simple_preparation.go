package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/metadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

// PublicationSimplePreparation contains only the dependencies needed to build
// and inspect a private candidate. It has no repository, delivery scope, or
// journal dependency; its caller owns the candidate paths and later installation.
type PublicationSimplePreparation struct {
	Commands       PublicationCommandRunner
	FFmpegPath     string
	FFprobePath    string
	Validator      PublicationStageValidator
	Metadata       PublicationMetadataWriter
	MetadataReader interface {
		Read(context.Context, string, metadata.ReadRequest) (metadata.Capture, error)
	}
	// PreparedLyrics is the durable preflight receipt for inputs that require
	// automatic lyrics resolution. Execution consumes it instead of performing
	// provider lookups or probing CURRENT itself.
	PreparedLyrics *persistence.PublicationPreparedLyrics
	CoverInput     *persistence.PublicationAttemptCoverInput
	// PrivateAudioInput is an already verified copy owned by the caller.
	PrivateAudioInput bool
	rememberScratch   func(context.Context, string) error
	preparedFiles     *preparedPublicationFiles
	// AudioCandidateLimit bounds staging transcodes; reaching it is an error,
	// never a successful truncated publication.
	AudioCandidateLimit int64
}

// PublicationSimplePreparationResult carries read-back evidence and a bounded
// lyrics projection for the committing caller to bind to its generation.
type PublicationSimplePreparationResult struct {
	Observation                   persistence.PublicationStageObservation
	PreservedAudioSHA256          string
	LyricsOutcome                 *persistence.PublicationLyricsOutcome
	LyricsResolution              *PublicationLyricsResolution
	SourceRepublishOptionalResult *persistence.PublicationSourceRepublishOptionalResult
	// Generation is intentionally left unset here; the committing caller binds it.
	InitialLyrics  *persistence.PublicationInitialLyricsProjection
	CoverEmbedding *persistence.PublicationCoverEmbeddingProjection
	// SourceRepublishCoverWarning retains only the frozen safe warning code.
	SourceRepublishCoverWarning string
}

// PrepareSourceRepublish builds a fresh source-backed candidate using only the
// frozen v4 republish contract. CURRENT is a freshness witness, never an input.
func (preparation PublicationSimplePreparation) PrepareSourceRepublish(
	ctx context.Context,
	input persistence.PublicationInputs,
	inputPath, tempDir, outputPath string,
) (PublicationSimplePreparationResult, error) {
	if input.Version != persistence.PublicationSourceRepublishInputsVersion || input.Audio == nil || input.SourceRepublish == nil ||
		inputPath == "" || tempDir == "" || outputPath == "" || !filepath.IsAbs(inputPath) || !filepath.IsAbs(tempDir) || !filepath.IsAbs(outputPath) ||
		preparation.Commands == nil || preparation.Validator == nil || preparation.Metadata == nil || preparation.FFmpegPath == "" {
		return PublicationSimplePreparationResult{}, errors.New("source republish preparation dependencies or frozen inputs are incomplete")
	}
	input = input.Clone()
	if err := input.Validate(); err != nil {
		return PublicationSimplePreparationResult{}, fmt.Errorf("validate frozen source republish input: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return PublicationSimplePreparationResult{}, err
	}
	if _, err := os.Lstat(outputPath); err == nil {
		return PublicationSimplePreparationResult{}, errors.New("publication candidate output already exists")
	} else if !errors.Is(err, os.ErrNotExist) {
		return PublicationSimplePreparationResult{}, fmt.Errorf("inspect publication candidate output: %w", err)
	}
	if err := os.MkdirAll(tempDir, 0o700); err != nil {
		return PublicationSimplePreparationResult{}, fmt.Errorf("create publication temporary directory: %w", err)
	}
	facts := input.Audio.AudioFacts.AudioSourceFacts()
	if err := preparation.buildAudioCandidate(ctx, input.Format, facts, inputPath, outputPath); err != nil {
		return PublicationSimplePreparationResult{}, fmt.Errorf("build source republish candidate: %w", err)
	}
	if err := metadata.ClearArtwork(ctx, outputPath); err != nil {
		return PublicationSimplePreparationResult{}, fmt.Errorf("clear source artwork from republish candidate: %w", err)
	}

	republish := input.SourceRepublish
	tags := cloneTagMap(input.DesiredTags)
	if republish.Lyrics.State == "value" {
		tags["LYRICS"] = []string{republish.Lyrics.Text}
	} else {
		deleteTag(tags, "LYRICS")
	}
	var cover *metadata.Cover
	if republish.Cover.Derivation == "ready" {
		cover = &metadata.Cover{Data: append([]byte(nil), republish.Cover.PNG...), MIME: republish.Cover.MIME}
	}
	prepared := PublicationSimplePreparationResult{}
	receipt := persistence.PublicationSourceRepublishOptionalResult{
		LyricsOutcome: persistence.PublicationSourceRepublishLyricsNotRequested,
		CoverOutcome:  persistence.PublicationSourceRepublishCoverNotRequested,
	}
	if republish.Cover.Derivation == "optional_failure" {
		prepared.SourceRepublishCoverWarning = republish.Cover.Failure
		receipt.CoverOutcome = persistence.PublicationSourceRepublishCoverPreparationFailed
	}

	assetsWriter, supportsOptionalAssets := preparation.Metadata.(interface {
		WriteWithOptionalAssets(context.Context, string, map[string][]string, *metadata.Cover) (metadata.OptionalAssetsWriteResult, error)
	})
	if !supportsOptionalAssets {
		return PublicationSimplePreparationResult{}, errors.New("source republish optional-asset writer is unavailable")
	}
	writeResult, err := assetsWriter.WriteWithOptionalAssets(ctx, outputPath, tags, cover)
	if err != nil {
		return PublicationSimplePreparationResult{}, fmt.Errorf("write source republish candidate metadata and assets: %w", err)
	}
	rebuiltWithoutLyrics := false
	if republish.Lyrics.State == "value" && writeResult.LyricsStatus != metadata.OptionalLyricsVerified {
		deleteTag(tags, "LYRICS")
		writeResult, err = preparation.rebuildSourceRepublishCandidate(ctx, input, inputPath, outputPath, tags, cover)
		if err != nil {
			return PublicationSimplePreparationResult{}, fmt.Errorf("rebuild source republish candidate without optional lyrics: %w", err)
		}
		rebuiltWithoutLyrics = true
		prepared.LyricsOutcome = &persistence.PublicationLyricsOutcome{State: persistence.PublicationAssetAbsent}
	} else if republish.Lyrics.State == "value" {
		prepared.LyricsOutcome = &persistence.PublicationLyricsOutcome{State: persistence.PublicationAssetEmbedded, SHA256: republish.Lyrics.SHA256, Format: lrclib.LyricsFormat(republish.Lyrics.Text)}
	} else {
		prepared.LyricsOutcome = &persistence.PublicationLyricsOutcome{State: persistence.PublicationAssetAbsent}
	}
	if cover != nil && writeResult.CoverStatus != metadata.OptionalCoverVerified {
		warning, coverOutcome, warningErr := sourceRepublishCoverWarning(writeResult.CoverStatus)
		if warningErr != nil {
			return PublicationSimplePreparationResult{}, warningErr
		}
		prepared.SourceRepublishCoverWarning = warning
		receipt.CoverOutcome = coverOutcome
		if _, err := preparation.rebuildSourceRepublishCandidate(ctx, input, inputPath, outputPath, tags, nil); err != nil {
			return PublicationSimplePreparationResult{}, fmt.Errorf("rebuild source republish candidate without optional cover: %w", err)
		}
	}

	expectedCover := persistence.PublicationCoverOutcome{State: persistence.PublicationAssetAbsent}
	if cover != nil && prepared.SourceRepublishCoverWarning == "" {
		size := int64(len(cover.Data))
		expectedCover = persistence.PublicationCoverOutcome{
			State: persistence.PublicationAssetEmbedded, SHA256: republish.Cover.SHA256,
			MIME: republish.Cover.MIME, SizeBytes: &size,
		}
	}

	validator, ok := preparation.Validator.(interface {
		ValidateSourceRepublish(context.Context, string, persistence.PublicationInputs, persistence.PublicationCoverOutcome) (PublicationStageObservation, error)
	})
	if !ok {
		return PublicationSimplePreparationResult{}, errors.New("source republish candidate validator is unavailable")
	}
	observed, err := validator.ValidateSourceRepublish(ctx, outputPath, input, expectedCover)
	if err != nil {
		return PublicationSimplePreparationResult{}, fmt.Errorf("validate source republish candidate: %w", err)
	}
	assets, err := persistence.DecodePublicationAssetOutcomes(observed.Assets)
	if err != nil {
		return PublicationSimplePreparationResult{}, fmt.Errorf("decode final source-republish optional assets: %w", err)
	}
	if republish.Lyrics.State == "value" {
		switch {
		case assets.Lyrics.State == persistence.PublicationAssetEmbedded && assets.Lyrics.SHA256 == republish.Lyrics.SHA256 && assets.Lyrics.Format == lrclib.LyricsFormat(republish.Lyrics.Text):
			receipt.LyricsOutcome = persistence.PublicationSourceRepublishLyricsExactRoundTrip
			prepared.LyricsOutcome = &persistence.PublicationLyricsOutcome{State: persistence.PublicationAssetEmbedded, SHA256: republish.Lyrics.SHA256, Format: lrclib.LyricsFormat(republish.Lyrics.Text)}
		case assets.Lyrics.State == persistence.PublicationAssetAbsent && rebuiltWithoutLyrics:
			receipt.LyricsOutcome = persistence.PublicationSourceRepublishLyricsRebuiltWithoutLyrics
			prepared.LyricsOutcome = &persistence.PublicationLyricsOutcome{State: persistence.PublicationAssetAbsent}
		default:
			return PublicationSimplePreparationResult{}, errors.New("final source-republish lyrics readback does not match its preparation receipt")
		}
	}
	if republish.Cover.Derivation == "ready" {
		if assets.Cover.State == persistence.PublicationAssetEmbedded && assets.Cover.SHA256 == republish.Cover.SHA256 && assets.Cover.MIME == republish.Cover.MIME && assets.Cover.SizeBytes != nil && *assets.Cover.SizeBytes == republish.Cover.SizeBytes {
			receipt.CoverOutcome = persistence.PublicationSourceRepublishCoverVerified
			prepared.SourceRepublishCoverWarning = ""
		} else if assets.Cover.State != persistence.PublicationAssetAbsent || receipt.CoverOutcome == persistence.PublicationSourceRepublishCoverNotRequested {
			return PublicationSimplePreparationResult{}, errors.New("final source-republish cover readback does not match its preparation receipt")
		}
	}
	prepared.SourceRepublishOptionalResult = &receipt
	prepared.Observation = persistence.PublicationStageObservation{
		Version: 1, RelativePath: filepath.Base(outputPath), Ownership: observed.Ownership,
		PayloadSHA256: observed.SHA256, ActualAudio: observed.Audio, ActualMetadata: observed.Metadata,
		ActualAssets: observed.Assets, QualityPolicyVersion: observed.QualityPolicyVersion,
	}
	return prepared, nil
}

func (preparation PublicationSimplePreparation) rebuildSourceRepublishCandidate(
	ctx context.Context,
	input persistence.PublicationInputs,
	inputPath, outputPath string,
	tags map[string][]string,
	cover *metadata.Cover,
) (metadata.OptionalAssetsWriteResult, error) {
	if err := ctx.Err(); err != nil {
		return metadata.OptionalAssetsWriteResult{}, err
	}
	if runner, ok := preparation.Commands.(interface{ QuiescenceUnknown() bool }); ok && runner.QuiescenceUnknown() {
		return metadata.OptionalAssetsWriteResult{}, errors.New("source-republish command quiescence is unknown")
	}
	if err := os.Remove(outputPath); err != nil {
		return metadata.OptionalAssetsWriteResult{}, fmt.Errorf("remove failed source republish candidate: %w", err)
	}
	if err := preparation.buildAudioCandidate(ctx, input.Format, input.Audio.AudioFacts.AudioSourceFacts(), inputPath, outputPath); err != nil {
		return metadata.OptionalAssetsWriteResult{}, fmt.Errorf("rebuild source republish audio candidate: %w", err)
	}
	if err := metadata.ClearArtwork(ctx, outputPath); err != nil {
		return metadata.OptionalAssetsWriteResult{}, fmt.Errorf("clear source artwork from rebuilt candidate: %w", err)
	}
	if cover == nil {
		if _, err := preparation.Metadata.Write(ctx, outputPath, tags, nil); err != nil {
			return metadata.OptionalAssetsWriteResult{}, fmt.Errorf("write mandatory source republish tags: %w", err)
		}
		return metadata.OptionalAssetsWriteResult{LyricsStatus: metadata.OptionalLyricsNotRequested, CoverStatus: metadata.OptionalCoverNotRequested}, nil
	}
	assetsWriter, ok := preparation.Metadata.(interface {
		WriteWithOptionalAssets(context.Context, string, map[string][]string, *metadata.Cover) (metadata.OptionalAssetsWriteResult, error)
	})
	if !ok {
		return metadata.OptionalAssetsWriteResult{}, errors.New("source republish optional-asset writer is unavailable")
	}
	result, err := assetsWriter.WriteWithOptionalAssets(ctx, outputPath, tags, cover)
	if err != nil {
		return metadata.OptionalAssetsWriteResult{}, fmt.Errorf("write rebuilt source republish optional assets: %w", err)
	}
	return result, nil
}

func sourceRepublishCoverWarning(status metadata.OptionalCoverWriteStatus) (string, persistence.PublicationSourceRepublishCoverOutcome, error) {
	switch status {
	case metadata.OptionalCoverWriteFailed:
		return "cover_write_failed", persistence.PublicationSourceRepublishCoverWriteFailed, nil
	case metadata.OptionalCoverReadFailed:
		return "cover_read_failed", persistence.PublicationSourceRepublishCoverReadFailed, nil
	case metadata.OptionalCoverMismatch:
		return "cover_mismatch", persistence.PublicationSourceRepublishCoverMismatch, nil
	default:
		return "", "", errors.New("source-republish cover writer returned an unexpected outcome")
	}
}

// publicationCoverFromDerivative returns the receipt's already prepared
// embeddable PNG. A terminal unusable result means the optional cover is
// skipped; a pending result is an admission bug and must not silently publish
// without the selected cover.
func publicationCoverFromDerivative(receipt *persistence.PublicationAttemptCoverInput) (*metadata.Cover, error) {
	if receipt == nil || receipt.State != "value" {
		return nil, errors.New("publication cover receipt is incomplete")
	}
	switch receipt.Derivative.State {
	case persistence.PublicationCoverDerivativeReady:
		if receipt.Derivative.Size <= 0 || len(receipt.Derivative.Bytes) == 0 ||
			int64(len(receipt.Derivative.Bytes)) != receipt.Derivative.Size {
			return nil, errors.New("publication cover derivative is incomplete")
		}
		digest := sha256.Sum256(receipt.Derivative.Bytes)
		if !bytes.Equal(digest[:], receipt.Derivative.SHA256) {
			return nil, errors.New("publication cover derivative digest is invalid")
		}
		return &metadata.Cover{Data: append([]byte(nil), receipt.Derivative.Bytes...), MIME: "image/png"}, nil
	case persistence.PublicationCoverDerivativeUnusable:
		return nil, nil
	case "":
		return nil, persistence.ErrPublicationCoverDerivativePending
	default:
		return nil, errors.New("publication cover derivative state is invalid")
	}
}

// Prepare builds a fresh candidate at outputPath. For rewrites inputPath must
// already name the resolved current publication; its current bytes are copied
// to tempDir before transformation, never checked against frozen old identity.
func (preparation PublicationSimplePreparation) Prepare(
	ctx context.Context,
	input persistence.PublicationInputs,
	inputPath, tempDir, outputPath string,
) (PublicationSimplePreparationResult, error) {
	if input.Version != persistence.PublicationInputsVersion || (input.Rewrite == nil && input.Audio == nil) || inputPath == "" || tempDir == "" || outputPath == "" ||
		!filepath.IsAbs(inputPath) || !filepath.IsAbs(tempDir) || !filepath.IsAbs(outputPath) || preparation.Commands == nil ||
		preparation.Validator == nil || preparation.Metadata == nil || ((input.Format != publication.AudioFormatSource || input.Audio != nil) && preparation.FFmpegPath == "") {
		return PublicationSimplePreparationResult{}, errors.New("simple publication preparation dependencies or rewrite input are incomplete")
	}
	if input.InitialLyrics != nil || input.AutomaticLyricsRetry != nil {
		receipt := preparation.PreparedLyrics
		if receipt == nil {
			return PublicationSimplePreparationResult{}, errors.New("publication lyrics preflight receipt is unavailable")
		}
		if err := receipt.Validate(); err != nil {
			return PublicationSimplePreparationResult{}, fmt.Errorf("publication lyrics preflight receipt is invalid: %w", err)
		}
		if receipt.Source != "manual" && receipt.Lyrics != "" &&
			(input.InitialLyrics != nil && protectedLyrics(input.InitialLyrics.Desired) ||
				input.AutomaticLyricsRetry != nil && protectedLyrics(input.AutomaticLyricsRetry.Desired)) {
			return PublicationSimplePreparationResult{}, errors.New("automatic lyrics conflict with protected lyrics authority")
		}
		if receipt.Source == "manual" {
			if input.InitialLyrics == nil {
				return PublicationSimplePreparationResult{}, errors.New("manual first publication lyrics require frozen first publication authority")
			}
			var plan FirstPublicationLyricsPlan
			applyFirstPublicationManualLyrics(&plan, input.InitialLyrics.Desired)
			if plan.State != "value" || plan.Lyrics != receipt.Lyrics || plan.SHA256 != receipt.SHA256 {
				return PublicationSimplePreparationResult{}, errors.New("manual first publication lyrics do not match frozen authority")
			}
		}
		if receipt.Lyrics != "" && preparation.MetadataReader == nil {
			return PublicationSimplePreparationResult{}, errors.New("prepared publication lyrics require a metadata reader for read-back")
		}
	}
	if input.AutomaticLyricsRetry != nil && preparation.MetadataReader == nil {
		return PublicationSimplePreparationResult{}, errors.New("automatic lyrics retry requires a metadata reader for CURRENT validation")
	}
	if input.Audio != nil && preparation.CoverInput != nil && preparation.CoverInput.State == "value" && preparation.MetadataReader == nil {
		return PublicationSimplePreparationResult{}, errors.New("first-audio cover validation requires a metadata reader")
	}
	if input.ManualCover != nil && (preparation.CoverInput == nil || preparation.CoverInput.State != "value" || preparation.MetadataReader == nil) {
		return PublicationSimplePreparationResult{}, errors.New("manual cover rewrite requires its frozen cover receipt and a metadata reader")
	}
	if err := input.Validate(); err != nil {
		return PublicationSimplePreparationResult{}, fmt.Errorf("validate frozen publication input: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return PublicationSimplePreparationResult{}, err
	}
	if _, err := os.Lstat(outputPath); err == nil {
		return PublicationSimplePreparationResult{}, errors.New("publication candidate output already exists")
	} else if !errors.Is(err, os.ErrNotExist) {
		return PublicationSimplePreparationResult{}, fmt.Errorf("inspect publication candidate output: %w", err)
	}
	if err := os.MkdirAll(tempDir, 0o700); err != nil {
		return PublicationSimplePreparationResult{}, fmt.Errorf("create publication temporary directory: %w", err)
	}
	sourceFacts := inputAudioFacts(input)
	if input.Audio != nil && input.Format == publication.AudioFormatM4A && sourceFacts.Lossless != nil && *sourceFacts.Lossless && sourceFacts.Codec != "alac" && preparation.FFprobePath == "" {
		return PublicationSimplePreparationResult{}, errors.New("ALAC technical shape check requires pinned ffprobe")
	}
	tempInput := filepath.Join(tempDir, "current-input"+"."+string(sourceFacts.Container))
	if input.Audio != nil && preparation.PrivateAudioInput {
		tempInput = inputPath
	} else {
		if err := preparation.copyPreparationScratch(ctx, inputPath, tempInput); err != nil {
			return PublicationSimplePreparationResult{}, err
		}
	}
	facts := sourceFacts.AudioSourceFacts()
	if input.Rewrite != nil && input.Format == publication.AudioFormatSource {
		// Rewrites retain the current container and its artwork; a transform is
		// needed only when the requested format differs from the current one.
		if err := preparation.copyPreparationCandidate(ctx, tempInput, outputPath); err != nil {
			return PublicationSimplePreparationResult{}, fmt.Errorf("copy native publication candidate: %w", err)
		}
	} else {
		if err := preparation.buildAudioCandidate(ctx, input.Format, facts, tempInput, outputPath); err != nil {
			return PublicationSimplePreparationResult{}, fmt.Errorf("transform publication candidate: %w", err)
		}
	}
	if input.Audio != nil {
		if err := preparation.modifyCandidate(ctx, outputPath, func() error {
			return metadata.ClearArtwork(ctx, outputPath)
		}); err != nil {
			return PublicationSimplePreparationResult{}, fmt.Errorf("clear source artwork from first publication candidate: %w", err)
		}
	}
	tags := cloneTagMap(input.DesiredTags)
	prepared := PublicationSimplePreparationResult{}
	var manualCoverBaseline *metadata.Capture
	if input.ManualCover != nil {
		// This rewrite is cover-only: DesiredTags is the frozen metadata actually
		// published, not pending local authority. Refuse to apply any tag changes.
		capture, err := preparation.MetadataReader.Read(ctx, outputPath, metadata.ReadRequest{CoverInspection: true})
		if err != nil {
			return PublicationSimplePreparationResult{}, fmt.Errorf("read current publication before manual cover rewrite: %w", err)
		}
		if !equalTags(capture.Tags, tags) {
			return PublicationSimplePreparationResult{}, errors.New("current publication metadata changed before manual cover rewrite")
		}
		manualCoverBaseline = &capture
	}
	if input.ManualLyrics != nil {
		var err error
		var lyrics string
		tags, lyrics, err = optionalLyricsTags(tags, input.ManualLyrics)
		if err != nil {
			return PublicationSimplePreparationResult{}, err
		}
		if lyrics == "" {
			prepared.LyricsOutcome = &persistence.PublicationLyricsOutcome{State: persistence.PublicationAssetAbsent}
		} else {
			digest := sha256.Sum256([]byte(lyrics))
			prepared.LyricsOutcome = &persistence.PublicationLyricsOutcome{State: persistence.PublicationAssetEmbedded, SHA256: hex.EncodeToString(digest[:]), Format: "lrc"}
		}
	}
	if input.InitialLyrics != nil {
		acquisition := preparation.PreparedLyrics
		projection, err := simpleInitialLyricsProjection(input.InitialLyrics.ExpectedMetadataRevision, input.InitialLyrics.Desired, acquisition.Source, acquisition.SHA256, acquisition.WarningCode, persistence.PublicationInitialLyricsNotRequested, "")
		if err != nil {
			return PublicationSimplePreparationResult{}, err
		}
		projection.LookupKey = acquisition.LookupKey
		prepared.InitialLyrics = projection
		prepared.LyricsResolution = &PublicationLyricsResolution{Source: acquisition.Source, SHA256: acquisition.SHA256, WarningCode: acquisition.WarningCode}
		deleteTag(tags, "LYRICS")
		if acquisition.Source != "none" {
			tags["LYRICS"] = []string{acquisition.Lyrics}
			prepared.LyricsOutcome = &persistence.PublicationLyricsOutcome{State: persistence.PublicationAssetEmbedded, SHA256: acquisition.SHA256, Format: lrclib.LyricsFormat(acquisition.Lyrics)}
		} else {
			prepared.LyricsOutcome = &persistence.PublicationLyricsOutcome{State: persistence.PublicationAssetAbsent}
		}
	}
	if input.AutomaticLyricsRetry != nil {
		// The desired tags are the frozen non-lyrics CURRENT metadata captured at
		// admission. Re-read the private copy of CURRENT so execution cannot
		// silently overwrite metadata that changed after preflight; the duration
		// probe and provider lookup intentionally stay in preflight.
		capture, err := preparation.MetadataReader.Read(ctx, tempInput, metadata.ReadRequest{CoverInspection: true})
		if err != nil {
			return PublicationSimplePreparationResult{}, fmt.Errorf("read current publication metadata: %w", err)
		}
		currentTags := cloneTagMap(capture.Tags)
		deleteTag(currentTags, "LYRICS")
		if !equalTags(currentTags, input.DesiredTags) {
			return PublicationSimplePreparationResult{}, errors.New("current publication metadata changed before automatic lyrics retry")
		}
		resolved := preparation.PreparedLyrics
		prepared.LyricsResolution = &PublicationLyricsResolution{Source: resolved.Source, SHA256: resolved.SHA256, WarningCode: resolved.WarningCode}
		outcome := persistence.PublicationAutomaticLyricsRetryNoResult
		if resolved.Lyrics != "" {
			tags["LYRICS"] = []string{resolved.Lyrics}
			prepared.LyricsOutcome = &persistence.PublicationLyricsOutcome{State: persistence.PublicationAssetEmbedded, SHA256: resolved.SHA256, Format: lrclib.LyricsFormat(resolved.Lyrics)}
			outcome = persistence.PublicationOptionalLyricsExactRoundTrip
		} else {
			delete(tags, "LYRICS")
			prepared.LyricsOutcome = &persistence.PublicationLyricsOutcome{State: persistence.PublicationAssetAbsent}
		}
		projection, err := simpleInitialLyricsProjection(input.AutomaticLyricsRetry.ExpectedMetadataRevision, input.AutomaticLyricsRetry.Desired, resolved.Source, resolved.SHA256, resolved.WarningCode, outcome, "")
		if err != nil {
			return PublicationSimplePreparationResult{}, err
		}
		projection.LookupKey = resolved.LookupKey
		prepared.InitialLyrics = projection
	}
	nativeFlacOutput := input.Format == publication.AudioFormatSource && facts.Container == publication.AudioContainerFLAC
	writeTags := func() error {
		if nativeFlacOutput {
			snapshot, snapshotErr := metadata.SnapshotFlacArtwork(ctx, outputPath)
			if snapshotErr != nil {
				return snapshotErr
			}
			nativeWriter, ok := preparation.Metadata.(publicationFlacArtworkMetadataWriter)
			if !ok {
				nativeWriter = nativeFlacArtworkMetadataWriter{}
			}
			return preparation.modifyCandidate(ctx, outputPath, func() error {
				_, err := nativeWriter.WriteFlacTagsPreservingArtwork(ctx, outputPath, tags, snapshot)
				return err
			})
		}
		return preparation.modifyCandidate(ctx, outputPath, func() error {
			_, err := preparation.Metadata.Write(ctx, outputPath, tags, nil)
			return err
		})
	}
	// Rebuild only this private candidate from the copied input. This bounded
	// path has no journal or acknowledgement protocol.
	rebuildWithoutLyrics := func() error {
		if err := preparation.removeCandidateForRebuild(ctx, outputPath); err != nil {
			return fmt.Errorf("remove initial publication candidate after optional lyrics failure: %w", err)
		}
		if input.Rewrite != nil && input.Format == publication.AudioFormatSource {
			if err := preparation.copyPreparationCandidate(ctx, tempInput, outputPath); err != nil {
				return fmt.Errorf("rebuild initial publication candidate without lyrics: %w", err)
			}
		} else if err := preparation.buildAudioCandidate(ctx, input.Format, facts, tempInput, outputPath); err != nil {
			return fmt.Errorf("rebuild initial publication candidate without lyrics: %w", err)
		}
		deleteTag(tags, "LYRICS")
		if err := writeTags(); err != nil {
			return fmt.Errorf("write initial publication candidate without lyrics: %w", err)
		}
		return nil
	}
	lyricsRebuiltWithoutLyrics := false
	manualInitialLyrics := input.InitialLyrics != nil && preparation.PreparedLyrics.Source == "manual"
	markRebuiltWithoutLyrics := func() {
		prepared.LyricsOutcome = &persistence.PublicationLyricsOutcome{State: persistence.PublicationAssetAbsent}
		if prepared.InitialLyrics != nil {
			prepared.InitialLyrics.Outcome = persistence.PublicationOptionalLyricsRebuiltWithoutLyrics
			prepared.InitialLyrics.OutcomeWarningCode = "readback_mismatch"
			prepared.InitialLyrics.LookupKey = ""
		}
	}
	if input.ManualCover == nil {
		writeErr := writeTags()
		// The generic writer treats LYRICS as mandatory. Outside native FLAC,
		// a lyrics-only write failure must not sink the mandatory tags: rebuild
		// the candidate and retain the prepared metadata without optional text.
		// An explicit manual value is not optional.
		if writeErr != nil && (input.InitialLyrics != nil || input.AutomaticLyricsRetry != nil) && !manualInitialLyrics && !nativeFlacOutput &&
			prepared.LyricsOutcome != nil && prepared.LyricsOutcome.State == persistence.PublicationAssetEmbedded {
			if err := rebuildWithoutLyrics(); err != nil {
				return PublicationSimplePreparationResult{}, err
			}
			markRebuiltWithoutLyrics()
			lyricsRebuiltWithoutLyrics = true
			writeErr = nil
		}
		if writeErr != nil {
			return PublicationSimplePreparationResult{}, fmt.Errorf("write publication candidate metadata: %w", writeErr)
		}
	}
	if (input.InitialLyrics != nil || input.AutomaticLyricsRetry != nil) && !lyricsRebuiltWithoutLyrics && prepared.LyricsOutcome != nil && prepared.LyricsOutcome.State == persistence.PublicationAssetEmbedded {
		readback, readErr := preparation.MetadataReader.Read(ctx, outputPath, metadata.ReadRequest{})
		wanted := tags["LYRICS"]
		if readErr != nil || len(wanted) != 1 || len(readback.Tags["LYRICS"]) != 1 || readback.Tags["LYRICS"][0] != wanted[0] {
			if manualInitialLyrics {
				if readErr != nil {
					return PublicationSimplePreparationResult{}, fmt.Errorf("read back manual first publication lyrics: %w", readErr)
				}
				return PublicationSimplePreparationResult{}, errors.New("manual first publication lyrics did not round-trip exactly")
			}
			if err := rebuildWithoutLyrics(); err != nil {
				return PublicationSimplePreparationResult{}, err
			}
			markRebuiltWithoutLyrics()
		} else if prepared.InitialLyrics != nil {
			prepared.InitialLyrics.Outcome = persistence.PublicationOptionalLyricsExactRoundTrip
		}
	} else if input.InitialLyrics != nil && !lyricsRebuiltWithoutLyrics && prepared.InitialLyrics != nil {
		prepared.InitialLyrics.Outcome = persistence.PublicationInitialLyricsNotRequested
	}
	var firstAudioCoverExpected *persistence.PublicationCoverOutcome
	if (input.Audio != nil || input.ManualCover != nil) && preparation.CoverInput != nil && preparation.CoverInput.State == "value" {
		receipt := preparation.CoverInput
		if input.ManualCover != nil && (receipt.ReleaseID != input.ManualCover.ReleaseID || receipt.Revision != input.ManualCover.AuthorityRevision || receipt.Mode != input.ManualCover.AuthorityMode || receipt.Generation == nil || *receipt.Generation != input.ManualCover.SelectedGeneration) {
			return PublicationSimplePreparationResult{}, errors.New("manual cover receipt does not match frozen release authority")
		}
		var baselineCapture metadata.Capture
		if manualCoverBaseline != nil {
			baselineCapture = *manualCoverBaseline
		} else {
			var readErr error
			baselineCapture, readErr = preparation.MetadataReader.Read(ctx, outputPath, metadata.ReadRequest{CoverInspection: true})
			if readErr != nil {
				return PublicationSimplePreparationResult{}, fmt.Errorf("read first-audio cover baseline: %w", readErr)
			}
		}
		baselineAssets, assetsErr := ObservePublicationAssets(baselineCapture)
		if assetsErr != nil {
			return PublicationSimplePreparationResult{}, fmt.Errorf("observe first-audio cover baseline: %w", assetsErr)
		}
		baseline := filepath.Join(tempDir, "cover-baseline."+string(sourceFacts.Container))
		if err := preparation.copyPreparationScratch(ctx, outputPath, baseline); err != nil {
			return PublicationSimplePreparationResult{}, err
		}
		cover, err := publicationCoverFromDerivative(receipt)
		if err != nil {
			return PublicationSimplePreparationResult{}, err
		}
		// The receipt binds one terminal derivative. Execution reads those bytes
		// and never runs the native cover transform again; an unusable result
		// keeps the existing optional-cover warning path.
		var writeResult metadata.OptionalAssetsWriteResult
		if cover == nil {
			writeResult.CoverStatus = metadata.OptionalCoverWriteFailed
		} else if input.ManualCover != nil {
			coverOnlyWriter, ok := preparation.Metadata.(interface {
				WriteCoverOnly(context.Context, string, *metadata.Cover) (metadata.OptionalAssetsWriteResult, error)
			})
			if !ok {
				return PublicationSimplePreparationResult{}, errors.New("cover-only publication writer is unavailable")
			}
			err = preparation.modifyCandidate(ctx, outputPath, func() error {
				var writeErr error
				writeResult, writeErr = coverOnlyWriter.WriteCoverOnly(ctx, outputPath, cover)
				return writeErr
			})
		} else {
			optionalWriter, ok := preparation.Metadata.(interface {
				WriteWithOptionalAssets(context.Context, string, map[string][]string, *metadata.Cover) (metadata.OptionalAssetsWriteResult, error)
			})
			if !ok {
				return PublicationSimplePreparationResult{}, errors.New("optional publication cover writer is unavailable")
			}
			err = preparation.modifyCandidate(ctx, outputPath, func() error {
				var writeErr error
				writeResult, writeErr = optionalWriter.WriteWithOptionalAssets(ctx, outputPath, tags, cover)
				return writeErr
			})
		}
		if err != nil {
			return PublicationSimplePreparationResult{}, fmt.Errorf("write publication candidate optional assets: %w", err)
		}
		outcome, warning := "verified", ""
		switch writeResult.CoverStatus {
		case metadata.OptionalCoverVerified:
		case metadata.OptionalCoverWriteFailed:
			outcome, warning = "write_failed", "cover_write_failed"
		case metadata.OptionalCoverReadFailed:
			outcome, warning = "read_failed", "cover_read_failed"
		case metadata.OptionalCoverMismatch:
			outcome, warning = "mismatch", "cover_mismatch"
		default:
			return PublicationSimplePreparationResult{}, errors.New("optional publication cover outcome is missing")
		}
		if input.ManualCover != nil {
			// Some metadata implementations classify an optional lyrics mismatch
			// without returning an error. Lyrics are mandatory preserved state for
			// cover-only rewrites, so never install that mutation.
			readback, readErr := preparation.MetadataReader.Read(ctx, outputPath, metadata.ReadRequest{})
			if readErr != nil || !equalTags(readback.Tags, baselineCapture.Tags) {
				outcome, warning = "mismatch", "cover_mismatch"
			}
		}
		if warning != "" {
			if err := preparation.removeCandidateForRebuild(ctx, outputPath); err != nil {
				return PublicationSimplePreparationResult{}, err
			}
			if err := preparation.copyPreparationCandidate(ctx, baseline, outputPath); err != nil {
				return PublicationSimplePreparationResult{}, fmt.Errorf("restore candidate after optional cover failure: %w", err)
			}
		}
		requestedGeneration := *receipt.Generation
		if input.ManualCover != nil {
			requestedGeneration = input.ManualCover.SelectedGeneration
		}
		projection := &persistence.PublicationCoverEmbeddingProjection{
			ReceiptReleaseID: receipt.ReleaseID, ReceiptRevision: receipt.Revision, ReceiptMode: receipt.Mode,
			RequestedGeneration: requestedGeneration, RequestedSHA256: hex.EncodeToString(receipt.SHA256),
			Outcome: outcome, WarningCode: warning,
		}
		preparedCoverOutcome := baselineAssets.Cover
		if outcome == "verified" {
			digest := sha256.Sum256(cover.Data)
			size := int64(len(cover.Data))
			projection.EmbeddedSHA256 = hex.EncodeToString(digest[:])
			projection.EmbeddedMIME = cover.MIME
			projection.EmbeddedSize = &size
			preparedCoverOutcome = persistence.PublicationCoverOutcome{
				State: persistence.PublicationAssetEmbedded, SHA256: projection.EmbeddedSHA256,
				MIME: projection.EmbeddedMIME, SizeBytes: &size,
			}
		}
		prepared.CoverEmbedding = projection
		if input.Audio != nil {
			firstAudioCoverExpected = &preparedCoverOutcome
		}
	}
	validationInput := input.Clone()
	if input.AutomaticLyricsRetry == nil {
		validationInput.DesiredTags = tags
	}
	var observed PublicationStageObservation
	var err error
	if input.AutomaticLyricsRetry != nil {
		lyrics := ""
		if values := tags["LYRICS"]; len(values) == 1 {
			lyrics = values[0]
		}
		validator, ok := preparation.Validator.(automaticLyricsRetryStageValidator)
		if !ok {
			return PublicationSimplePreparationResult{}, errors.New("automatic lyrics candidate validator is unavailable")
		}
		observed, err = validator.ValidateAutomaticLyricsRetry(ctx, outputPath, validationInput, lyrics)
	} else if firstAudioCoverExpected != nil {
		validator, ok := preparation.Validator.(interface {
			ValidateFirstAudioCover(context.Context, string, persistence.PublicationInputs, persistence.PublicationCoverOutcome) (PublicationStageObservation, error)
		})
		if !ok {
			return PublicationSimplePreparationResult{}, errors.New("first-audio cover candidate validator is unavailable")
		}
		observed, err = validator.ValidateFirstAudioCover(ctx, outputPath, validationInput, *firstAudioCoverExpected)
	} else {
		observed, err = preparation.Validator.Validate(ctx, outputPath, validationInput)
	}
	if err != nil {
		return PublicationSimplePreparationResult{}, fmt.Errorf("validate publication candidate: %w", err)
	}
	if input.Format == publication.AudioFormatM4A && input.Audio != nil && input.Audio.AudioFacts.Lossless != nil && *input.Audio.AudioFacts.Lossless && input.Audio.AudioFacts.Codec != "alac" {
		if err := validateALACCandidate(ctx, preparation.Commands, preparation.FFprobePath, tempInput, outputPath, input.Audio.AudioFacts); err != nil {
			return PublicationSimplePreparationResult{}, err
		}
	}
	prepared.Observation = persistence.PublicationStageObservation{
		Version:              1,
		RelativePath:         filepath.Base(outputPath),
		Ownership:            observed.Ownership,
		PayloadSHA256:        observed.SHA256,
		ActualAudio:          observed.Audio,
		ActualMetadata:       observed.Metadata,
		ActualAssets:         observed.Assets,
		QualityPolicyVersion: observed.QualityPolicyVersion,
	}
	if prepared.LyricsOutcome != nil {
		assets := persistence.PublicationAssetOutcomes{Version: persistence.PublicationAssetOutcomesVersion, Lyrics: *prepared.LyricsOutcome}
		if input.AutomaticLyricsRetry != nil {
			assets.Cover = input.AutomaticLyricsRetry.CurrentAssets.Cover
		} else if len(prepared.Observation.ActualAssets) != 0 {
			observedAssets, decodeErr := persistence.DecodePublicationAssetOutcomes(prepared.Observation.ActualAssets)
			if decodeErr != nil {
				return PublicationSimplePreparationResult{}, fmt.Errorf("decode observed publication assets: %w", decodeErr)
			}
			if observedAssets.Lyrics.State != prepared.LyricsOutcome.State || observedAssets.Lyrics.SHA256 != prepared.LyricsOutcome.SHA256 || observedAssets.Lyrics.Format != prepared.LyricsOutcome.Format {
				return PublicationSimplePreparationResult{}, errors.New("observed publication lyrics do not match the prepared outcome")
			}
			assets = observedAssets
		} else {
			return PublicationSimplePreparationResult{}, errors.New("publication validator omitted required asset observations")
		}
		prepared.Observation.ActualAssets, _ = json.Marshal(assets)
	}
	return prepared, nil
}

// validateALACCandidate checks the candidate's technical audio shape against the
// private source with ffprobe only. It neither decodes PCM nor compares hashes.
func validateALACCandidate(ctx context.Context, commands PublicationCommandRunner, ffprobePath, sourcePath, candidatePath string, facts persistence.PersistedAudioFacts) error {
	sourceAnalysis, err := publicationALACTechnicalAnalysis(ctx, commands, ffprobePath, sourcePath, facts.Container)
	if err != nil {
		return err
	}
	sourceFacts, ok := publicationALACStream(sourceAnalysis, facts.StreamIndex)
	if !ok {
		return errors.New("ALAC technical check could not identify the selected private source stream")
	}
	if err := validateALACSourceShape(sourceFacts, facts); err != nil {
		return err
	}
	candidateAnalysis, err := publicationALACTechnicalAnalysis(ctx, commands, ffprobePath, candidatePath, publication.AudioContainerM4A)
	if err != nil {
		return err
	}
	if len(candidateAnalysis.Streams) != 1 {
		return errors.New("ALAC candidate must contain exactly one audio stream")
	}
	candidateFacts := candidateAnalysis.Streams[0]
	if candidateFacts.CodecName == nil || *candidateFacts.CodecName != "alac" {
		return errors.New("ALAC candidate technical probe did not identify ALAC")
	}
	if err := compareALACShapes(sourceFacts, candidateFacts); err != nil {
		return err
	}
	return validateALACStreamDuration(sourceFacts, candidateFacts, facts)
}

// alacDurationToleranceMS absorbs millisecond rounding in reported stream
// timestamps without allowing a demonstrably shortened candidate.
const alacDurationToleranceMS = 50

// errALACCandidateStreamShortened identifies a candidate whose selected stream
// is shorter than the native FLAC source stream beyond the rounding tolerance.
var errALACCandidateStreamShortened = errors.New("ALAC candidate stream duration is shorter than the private FLAC source")

// validateALACStreamDuration rejects a candidate whose selected stream is
// clearly shorter than the native FLAC source stream. It only compares durations
// the probe reported for the selected streams of a native FLAC source; container
// durations and other streams are never substituted because edit lists and
// unrelated tracks can disagree with the decoded audio length.
func validateALACStreamDuration(source, candidate SourceTechnicalAudioStream, facts persistence.PersistedAudioFacts) error {
	if facts.Container != publication.AudioContainerFLAC || facts.Codec != "flac" {
		return nil
	}
	if source.DurationMS == nil || candidate.DurationMS == nil || *source.DurationMS <= 0 || *candidate.DurationMS <= 0 {
		return nil
	}
	if *source.DurationMS > *candidate.DurationMS && *source.DurationMS-*candidate.DurationMS > alacDurationToleranceMS {
		return errALACCandidateStreamShortened
	}
	return nil
}

func publicationALACStream(analysis SourceTechnicalAnalysis, index int) (SourceTechnicalAudioStream, bool) {
	var selected SourceTechnicalAudioStream
	found := false
	for _, stream := range analysis.Streams {
		if stream.Index != nil && *stream.Index == int64(index) {
			if found {
				return SourceTechnicalAudioStream{}, false
			}
			selected = stream
			found = true
		}
	}
	return selected, found
}

func validateALACSourceShape(source SourceTechnicalAudioStream, frozen persistence.PersistedAudioFacts) error {
	if source.Index == nil || source.CodecName == nil || source.Channels == nil || source.SampleRateHz == nil || source.BitsPerSample == nil || source.ChannelLayout == nil || strings.TrimSpace(*source.ChannelLayout) == "" {
		return errors.New("private source probe lacks required ALAC preservation facts")
	}
	if *source.CodecName != frozen.Codec {
		return errors.New("private source codec differs from frozen audio facts")
	}
	if frozen.Channels != nil && *source.Channels != int64(*frozen.Channels) || frozen.BitDepth != nil && *source.BitsPerSample != int64(*frozen.BitDepth) || frozen.SampleRate != nil && *source.SampleRateHz != int64(*frozen.SampleRate) || frozen.ChannelLayout != "" && *source.ChannelLayout != frozen.ChannelLayout {
		return errors.New("private source audio shape differs from frozen facts")
	}
	return nil
}

func compareALACShapes(source, candidate SourceTechnicalAudioStream) error {
	if candidate.Channels == nil || candidate.SampleRateHz == nil || candidate.BitsPerSample == nil || candidate.ChannelLayout == nil || strings.TrimSpace(*candidate.ChannelLayout) == "" {
		return errors.New("ALAC candidate probe lacks required audio preservation facts")
	}
	if *source.Channels != *candidate.Channels || *source.SampleRateHz != *candidate.SampleRateHz || *source.BitsPerSample != *candidate.BitsPerSample || *source.ChannelLayout != *candidate.ChannelLayout {
		return errors.New("ALAC candidate channel layout, count, rate, or depth differs from private source")
	}
	return nil
}

func buildSimpleAudioCandidate(
	ctx context.Context,
	commands PublicationCommandRunner,
	ffmpegPath string,
	format publication.AudioPublicationFormat,
	facts publication.AudioSourceFacts,
	inputPath, outputPath string,
) error {
	return (PublicationSimplePreparation{Commands: commands, FFmpegPath: ffmpegPath}).buildAudioCandidate(ctx, format, facts, inputPath, outputPath)
}

func (preparation PublicationSimplePreparation) buildAudioCandidate(
	ctx context.Context,
	format publication.AudioPublicationFormat,
	facts publication.AudioSourceFacts,
	inputPath, outputPath string,
) error {
	plan, err := publication.PlanAudioTransform(format, facts)
	if err != nil {
		return fmt.Errorf("plan publication audio transform: %w", err)
	}
	args, err := plan.FFmpegArgs(inputPath, outputPath, facts.StreamIndex, facts.Container)
	if err != nil {
		return err
	}
	if preparation.AudioCandidateLimit > 0 {
		args = append(args[:len(args)-1], "-fs", strconv.FormatInt(preparation.AudioCandidateLimit, 10), outputPath)
	}
	command, runErr := preparation.Commands.Run(ctx, preparation.FFmpegPath, args...)
	if !command.QuiescenceEstablished {
		return errors.Join(runErr, errors.New("publication transform quiescence was not established"))
	}
	if runErr != nil {
		return runErr
	}
	if err := preparation.rememberCreatedCandidate(ctx, outputPath); err != nil {
		return err
	}
	if preparation.AudioCandidateLimit > 0 {
		info, err := os.Stat(outputPath)
		if err != nil {
			return fmt.Errorf("measure publication staging file: %w", err)
		}
		if info.Size() >= preparation.AudioCandidateLimit {
			return errors.New("publication candidate exceeds the preparation size limit")
		}
	}
	return nil
}

func deleteTag(tags map[string][]string, name string) {
	for key := range tags {
		if strings.EqualFold(strings.TrimSpace(key), name) {
			delete(tags, key)
		}
	}
}

func simpleInitialLyricsProjection(
	metadataRevision int64,
	desired *librarymetadata.FieldValue,
	source, digest, resolutionWarning, outcome, outcomeWarning string,
) (*persistence.PublicationInitialLyricsProjection, error) {
	projection := &persistence.PublicationInitialLyricsProjection{
		Version: persistence.PublicationInitialLyricsVersion, Source: source, SHA256: digest, Outcome: outcome,
		ResolutionWarningCode: resolutionWarning, OutcomeWarningCode: outcomeWarning,
		AuthorityMetadataRevision: metadataRevision, AuthorityState: string(librarymetadata.StateAbsent),
		Authority: string(librarymetadata.AuthorityAutomatic), AuthorityProvenance: string(librarymetadata.ProvenanceSourceMetadata),
	}
	if desired != nil {
		projection.AuthorityState = string(desired.State)
		projection.Authority = string(desired.Authority)
		projection.AuthorityProvenance = string(desired.Provenance.Kind)
		frozen, err := json.Marshal(desired)
		if err != nil {
			return nil, fmt.Errorf("encode frozen initial lyrics authority: %w", err)
		}
		fingerprint := sha256.Sum256(frozen)
		projection.AuthorityFingerprintSHA256 = hex.EncodeToString(fingerprint[:])
	}
	return projection, nil
}

func copyCurrentPublication(source, destination string, record ...func(fs.FileInfo) error) (resultErr error) {
	sourceFile, err := os.Open(source)
	if err != nil {
		return fmt.Errorf("open current publication for rewrite: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, sourceFile.Close()) }()
	info, err := sourceFile.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return errors.Join(errors.New("current publication rewrite input is not a regular file"), err)
	}
	output, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("create current publication temporary input: %w", err)
	}
	_, copyErr := io.Copy(output, sourceFile)
	syncErr := output.Sync()
	if err := finishPublicationPreparationCopy(output, errors.Join(copyErr, syncErr), record); err != nil {
		return fmt.Errorf("copy current publication to temporary input: %w", err)
	}
	return nil
}
