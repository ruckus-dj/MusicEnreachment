package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/metadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

// PublicationStageProbe is injectable to make validation independent of a
// particular ffprobe installation in tests.
type PublicationStageProbe func(context.Context, string, sourcefs.RegularFile, publication.AudioContainer) ([]byte, error)

// RealPublicationStageValidator validates only a completed, private stage file.
// Tool paths are resolved from the frozen publication contract.
type RealPublicationStageValidator struct {
	providerLyrics *persistence.PublicationPreparedLyrics
	Tools          PublicationPinnedTools
	MetadataReader interface {
		Read(context.Context, string, metadata.ReadRequest) (metadata.Capture, error)
	}
	Probe PublicationStageProbe
}

// errPublicationStageMismatch marks only deterministic content mismatches. It is
// intentionally not used for I/O, tool, cancellation, or adapter failures.
var errPublicationStageMismatch = errors.New("publication stage content mismatch")

type publicationStageValidationMode uint8

const (
	publicationStageGeneric publicationStageValidationMode = iota
	publicationStageProviderTags
	publicationStageSourceRepublish
)

func publicationStageMismatch(message string) error {
	return fmt.Errorf("%w: %s", errPublicationStageMismatch, message)
}

func (validator RealPublicationStageValidator) Validate(ctx context.Context, stagePath string, input persistence.PublicationInputs) (result PublicationStageObservation, resultErr error) {
	return validator.validate(ctx, stagePath, input, nil, nil, publicationStageGeneric)
}

// ValidateProviderTags requires exclusive provider authority when validating a
// private provider-tag candidate.
func (validator RealPublicationStageValidator) ValidateProviderTags(ctx context.Context, stagePath string, input persistence.PublicationInputs, receipt *persistence.PublicationPreparedLyrics) (PublicationStageObservation, error) {
	if input.Version != persistence.PublicationProviderTagInputsVersion || input.ProviderTags == nil {
		return PublicationStageObservation{}, errors.New("provider-tag validation requires exclusive provider authority")
	}
	validator.providerLyrics = receipt
	return validator.validate(ctx, stagePath, input, nil, nil, publicationStageProviderTags)
}

// ValidateSourceRepublish validates only a private candidate against its frozen
// source-republish inputs. It does not make v4 executable through Validate.
func (validator RealPublicationStageValidator) ValidateSourceRepublish(
	ctx context.Context,
	stagePath string,
	input persistence.PublicationInputs,
	expectedCover persistence.PublicationCoverOutcome,
) (PublicationStageObservation, error) {
	input = input.Clone()
	if input.Version != persistence.PublicationSourceRepublishInputsVersion || input.SourceRepublish == nil || input.Audio == nil {
		return PublicationStageObservation{}, errors.New("source-republish validation requires exclusive v4 source authority")
	}
	for key := range input.DesiredTags {
		if strings.EqualFold(strings.TrimSpace(key), "LYRICS") {
			return PublicationStageObservation{}, errors.New("source-republish mandatory tags must exclude optional lyrics")
		}
	}
	plannedCover := input.SourceRepublish.Cover
	coverAbsent := expectedCover.State == persistence.PublicationAssetAbsent && expectedCover.SHA256 == "" && expectedCover.MIME == "" && expectedCover.SizeBytes == nil
	coverEmbedded := plannedCover.Derivation == "ready" && expectedCover.State == persistence.PublicationAssetEmbedded && expectedCover.SHA256 == plannedCover.SHA256 && expectedCover.MIME == plannedCover.MIME && expectedCover.SizeBytes != nil && *expectedCover.SizeBytes == plannedCover.SizeBytes
	if !coverAbsent && !coverEmbedded || plannedCover.Derivation != "ready" && !coverAbsent {
		return PublicationStageObservation{}, errors.New("source-republish cover outcome is not authorized by frozen derivative")
	}
	return validator.validate(ctx, stagePath, input, nil, &expectedCover, publicationStageSourceRepublish)
}

// ValidateFirstAudioCover validates the first-audio candidate against the
// independently observed result of its cover attempt (or baseline fallback).
func (validator RealPublicationStageValidator) ValidateFirstAudioCover(ctx context.Context, stagePath string, input persistence.PublicationInputs, expected persistence.PublicationCoverOutcome) (PublicationStageObservation, error) {
	return validator.validate(ctx, stagePath, input, nil, &expected, publicationStageGeneric)
}

func (validator RealPublicationStageValidator) ValidateAutomaticLyricsRetry(ctx context.Context, stagePath string, input persistence.PublicationInputs, lyrics string) (PublicationStageObservation, error) {
	if input.AutomaticLyricsRetry == nil || input.ManualLyrics != nil {
		return PublicationStageObservation{}, errors.New("automatic retry validation requires retry authority")
	}
	return validator.validate(ctx, stagePath, input, &lyrics, nil, publicationStageGeneric)
}

func (validator RealPublicationStageValidator) validate(ctx context.Context, stagePath string, input persistence.PublicationInputs, retryLyrics *string, firstAudioCover *persistence.PublicationCoverOutcome, mode publicationStageValidationMode) (result PublicationStageObservation, resultErr error) {
	if !input.SupportsExecution() && mode != publicationStageProviderTags && mode != publicationStageSourceRepublish {
		return PublicationStageObservation{}, fmt.Errorf("publication inputs version %d does not support execution", input.Version)
	}
	if err := ctx.Err(); err != nil {
		return PublicationStageObservation{}, err
	}
	if !filepath.IsAbs(stagePath) || filepath.Clean(stagePath) != stagePath {
		return PublicationStageObservation{}, errors.New("publication stage path must be absolute")
	}
	if err := input.Validate(); err != nil {
		return PublicationStageObservation{}, fmt.Errorf("invalid frozen publication input: %w", err)
	}
	openStage := func() (sourcefs.RegularFile, error) {
		parent, err := sourcefs.NewOpener().OpenRoot(ctx, filepath.Dir(stagePath))
		if err != nil {
			return nil, err
		}
		file, openErr := parent.OpenRegular(ctx, filepath.Base(stagePath))
		if err := errors.Join(openErr, parent.Close()); err != nil {
			if file != nil {
				err = errors.Join(err, file.Close())
			}
			return nil, err
		}
		return file, nil
	}
	file, err := openStage()
	if err != nil {
		return PublicationStageObservation{}, fmt.Errorf("open publication stage: %w", err)
	}
	defer func() {
		if err := file.Close(); err != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("close publication validation file: %w", err))
		}
	}()
	before, err := file.Stat(ctx)
	if err != nil || !before.Mode().IsRegular() {
		return PublicationStageObservation{}, errors.Join(err, errors.New("publication stage is not a regular file"))
	}
	probe := validator.Probe
	if validator.Tools == nil {
		return PublicationStageObservation{}, errors.New("publication pinned tools are unavailable")
	}
	executable, err := validator.Tools.Executable(ctx, input.Tools, "ffprobe")
	if err != nil {
		return PublicationStageObservation{}, fmt.Errorf("resolve pinned ffprobe: %w", err)
	}
	plan, err := publicationStageAudioPlan(input, inputAudioFacts(input))
	if err != nil {
		return PublicationStageObservation{}, fmt.Errorf("plan publication stage probe container: %w", err)
	}
	if probe == nil {
		probe = func(ctx context.Context, executable string, file sourcefs.RegularFile, container publication.AudioContainer) ([]byte, error) {
			ffprobe, err := tools.NewFFProbe(executable)
			if err != nil {
				return nil, err
			}
			demuxer, _ := publication.InputDemuxer(container)
			return ffprobe.ProbePublicationTechnicalFile(ctx, file, demuxer)
		}
	}
	raw, err := probe(ctx, executable, file, plan.OutputContainer)
	if err != nil {
		return PublicationStageObservation{}, fmt.Errorf("probe publication stage: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return PublicationStageObservation{}, err
	}
	audio, err := ParseSourceTechnicalAnalysis(raw)
	if err != nil {
		if errors.Is(err, ErrSourceTechnicalMalformed) {
			return PublicationStageObservation{}, publicationStageMismatch("technical probe output is malformed")
		}
		return PublicationStageObservation{}, fmt.Errorf("parse publication stage probe: %w", err)
	}
	if retryLyrics != nil {
		if err := validateAutomaticLyricsRetryTopology(raw, input.AutomaticLyricsRetry.CurrentAssets.Cover); err != nil {
			return PublicationStageObservation{}, err
		}
	}
	facts := inputAudioFacts(input)
	if len(audio.Streams) != 1 {
		return PublicationStageObservation{}, publicationStageMismatch("publication stage must contain exactly one audio stream")
	}
	actual := audio.Streams[0]
	if actual.CodecName == nil || strings.TrimSpace(*actual.CodecName) == "" {
		return PublicationStageObservation{}, publicationStageMismatch("publication stage audio codec is missing")
	}
	actualCodec := *actual.CodecName
	if audio.Container.Name == nil || strings.TrimSpace(*audio.Container.Name) == "" {
		return PublicationStageObservation{}, publicationStageMismatch("publication stage container is missing")
	}
	actualContainer := *audio.Container.Name
	expectedCodec := facts.Codec
	if plan.Action == publication.AudioCodecALAC {
		expectedCodec = "alac"
	}
	if plan.Action == publication.AudioCodecAAC {
		expectedCodec = "aac"
	}
	if actualCodec != expectedCodec {
		return PublicationStageObservation{}, publicationStageMismatch("publication stage audio codec does not match the frozen plan")
	}
	if !publicationContainerMatches(actualContainer, plan.OutputContainer) {
		return PublicationStageObservation{}, publicationStageMismatch("publication stage container does not match the frozen plan")
	}
	if facts.Channels != nil && (actual.Channels == nil || *actual.Channels != int64(*facts.Channels)) {
		return PublicationStageObservation{}, publicationStageMismatch("publication stage channel count does not match the frozen plan")
	}
	if plan.Action == publication.AudioCodecALAC && facts.ChannelLayout != "" && (actual.ChannelLayout == nil || *actual.ChannelLayout != facts.ChannelLayout) {
		return PublicationStageObservation{}, publicationStageMismatch("publication stage channel layout does not match the frozen lossless plan")
	}
	if !publicationStageSampleRateMatches(facts.SampleRate, actual.SampleRateHz) {
		return PublicationStageObservation{}, publicationStageMismatch("publication stage sample rate does not match the frozen plan")
	}
	if facts.Lossless != nil && *facts.Lossless && facts.BitDepth != nil && (actual.BitsPerSample == nil || *actual.BitsPerSample != int64(*facts.BitDepth)) {
		return PublicationStageObservation{}, publicationStageMismatch("publication stage bit depth does not preserve the frozen lossless plan")
	}
	if validator.MetadataReader == nil {
		return PublicationStageObservation{}, errors.New("publication metadata reader is unavailable")
	}
	request := metadata.ReadRequest{CoverInspection: true}
	capture, err := validator.MetadataReader.Read(ctx, stagePath, request)
	if err != nil {
		return PublicationStageObservation{}, fmt.Errorf("read publication stage metadata: %w", err)
	}
	if retryLyrics == nil {
		if input.AudioUpgrade != nil || input.ProviderTags != nil {
			var witnesses []persistence.PublicationArtworkWitness
			if input.AudioUpgrade != nil {
				witnesses = input.AudioUpgrade.Current.ArtworkInventory
			} else {
				witnesses = input.ProviderTags.Current.ArtworkInventory
			}
			artwork, artworkErr := metadata.ReadArtworkSnapshot(ctx, stagePath)
			if artworkErr != nil {
				return PublicationStageObservation{}, fmt.Errorf("read audio-upgrade publication artwork: %w", artworkErr)
			}
			inventory := artwork.ArtworkInventory()
			if !equalAudioUpgradeArtworkWitnesses(witnesses, inventory) {
				return PublicationStageObservation{}, publicationStageMismatch("audio-upgrade stage artwork inventory does not match current publication")
			}
			if err := validateAudioUpgradeTopology(raw, inventory); err != nil {
				return PublicationStageObservation{}, publicationStageMismatch(err.Error())
			}
		} else if mode == publicationStageSourceRepublish {
			assets, assetErr := ObservePublicationAssets(capture)
			if assetErr != nil {
				return PublicationStageObservation{}, fmt.Errorf("observe source-republish publication assets: %w", assetErr)
			}
			if firstAudioCover == nil || assets.Cover.State != firstAudioCover.State || assets.Cover.SHA256 != firstAudioCover.SHA256 || assets.Cover.MIME != firstAudioCover.MIME || !samePublicationOptionalInt64(assets.Cover.SizeBytes, firstAudioCover.SizeBytes) {
				return PublicationStageObservation{}, publicationStageMismatch("source-republish cover does not match the independently observed write outcome")
			}
			if err := validateFirstAudioCoverTopology(raw, plan.OutputContainer, assets.Cover); err != nil {
				return PublicationStageObservation{}, publicationStageMismatch(err.Error())
			}
		} else if firstAudioCover != nil {
			assets, assetErr := ObservePublicationAssets(capture)
			if assetErr != nil {
				return PublicationStageObservation{}, fmt.Errorf("observe first-audio publication assets: %w", assetErr)
			}
			if assets.Cover.State != firstAudioCover.State || assets.Cover.SHA256 != firstAudioCover.SHA256 || assets.Cover.MIME != firstAudioCover.MIME || !samePublicationOptionalInt64(assets.Cover.SizeBytes, firstAudioCover.SizeBytes) {
				return PublicationStageObservation{}, publicationStageMismatch("first-audio cover readback does not match the requested outcome")
			}
			if err := validateFirstAudioCoverTopology(raw, plan.OutputContainer, assets.Cover); err != nil {
				return PublicationStageObservation{}, publicationStageMismatch(err.Error())
			}
		} else if input.IntentKind == "rewrite" && input.Format == publication.AudioFormatSource {
			assets, assetErr := ObservePublicationAssets(capture)
			if assetErr != nil {
				return PublicationStageObservation{}, fmt.Errorf("observe publication stage assets: %w", assetErr)
			}
			if err := validateNativeRewriteTopology(raw, assets.Cover); err != nil {
				if isPlainTagOnlyRewriteInput(input) || isManualCoverOnlyRewriteInput(input) {
					return PublicationStageObservation{}, publicationStageMismatch(err.Error())
				}
				return PublicationStageObservation{}, err
			}
		} else if err := validatePublicationTopology(raw); err != nil {
			return PublicationStageObservation{}, err
		}
	}
	expectedTags := input.DesiredTags
	var expectedAssets persistence.PublicationAssetOutcomes
	if input.ProviderTags != nil {
		expectedTags, expectedAssets, err = input.ProviderOutput(validator.providerLyrics)
		if err != nil {
			return PublicationStageObservation{}, err
		}
	}
	actualTags := capture.Tags
	if mode == publicationStageSourceRepublish {
		expectedTags = cloneTagMap(input.DesiredTags)
		actualTags = cloneTagMap(capture.Tags)
		deleteTag(expectedTags, "LYRICS")
		deleteTag(actualTags, "LYRICS")
	}
	if retryLyrics != nil {
		expectedTags = cloneTagMap(input.DesiredTags)
		if *retryLyrics != "" {
			expectedTags["LYRICS"] = []string{*retryLyrics}
		}
	}
	if !equalTags(actualTags, expectedTags) {
		return PublicationStageObservation{}, publicationStageMismatch("publication stage metadata does not match requested tags")
	}
	if err := ctx.Err(); err != nil {
		return PublicationStageObservation{}, err
	}
	digest, err := digestObservedPublicationFile(ctx, file)
	if err != nil {
		return PublicationStageObservation{}, fmt.Errorf("hash publication stage: %w", err)
	}
	current, err := openStage()
	if err != nil {
		return PublicationStageObservation{}, fmt.Errorf("reopen publication stage: %w", err)
	}
	after, statErr := current.Stat(ctx)
	openedAfter, openStatErr := file.Stat(ctx)
	if err := errors.Join(statErr, openStatErr, current.Close()); err != nil {
		return PublicationStageObservation{}, err
	}
	if !samePublicationCandidateMeasurement(before, after) || !samePublicationCandidateMeasurement(openedAfter, after) {
		return PublicationStageObservation{}, errors.New("publication stage version changed during validation")
	}
	if err := ctx.Err(); err != nil {
		return PublicationStageObservation{}, err
	}
	lossless, knownLossless := publicationCodecLossless(actualCodec)
	if !knownLossless {
		return PublicationStageObservation{}, publicationStageMismatch("publication stage codec losslessness is unknown")
	}
	if actual.Index == nil || *actual.Index < 0 || int64(int(*actual.Index)) != *actual.Index {
		return PublicationStageObservation{}, publicationStageMismatch("publication stage audio stream index is missing or out of range")
	}
	actualAudioFacts, err := persistedPublicationStageAudioFacts(int(*actual.Index), actualCodec, lossless, actual.Channels, actual.ChannelLayout, actual.BitRate, actual.BitsPerSample, actual.SampleRateHz, plan.OutputContainer)
	if err != nil {
		return PublicationStageObservation{}, publicationStageMismatch(err.Error())
	}
	if input.Version == persistence.PublicationAudioUpgradeInputsVersion {
		if input.AudioUpgrade == nil || publication.CompareQuality(audioUpgradeQualityCandidate(actualAudioFacts), audioUpgradeQualityCandidate(input.AudioUpgrade.Current.AudioFacts)) != publication.QualityBetter {
			return PublicationStageObservation{}, publicationStageMismatch("publication audio-upgrade stage quality is not strictly better than current")
		}
	}
	actualAudio, err := json.Marshal(struct {
		Version int                             `json:"version"`
		Facts   persistence.PersistedAudioFacts `json:"facts"`
	}{Version: 1, Facts: actualAudioFacts})
	if err != nil {
		return PublicationStageObservation{}, fmt.Errorf("encode publication stage audio facts: %w", err)
	}
	actualMetadata, _ := json.Marshal(map[string]any{"version": 1, "tags": capture.Tags})
	size, mtime := after.Size(), fileversion.NormalizeMTime(after.ModTime()).UnixMicro()
	result = PublicationStageObservation{Ownership: persistence.ArtifactOwnership{ExpectedSize: &size, ExpectedMTime: &mtime}, Audio: actualAudio, Metadata: actualMetadata, SHA256: digest}
	assets, err := ObservePublicationAssets(capture)
	if err != nil {
		return PublicationStageObservation{}, fmt.Errorf("observe publication stage assets: %w", err)
	}
	if mode == publicationStageSourceRepublish {
		cover := input.SourceRepublish.Cover
		if cover.Derivation == "ready" && firstAudioCover != nil && firstAudioCover.State == persistence.PublicationAssetEmbedded {
			size := cover.SizeBytes
			if assets.Cover.State != persistence.PublicationAssetEmbedded || assets.Cover.SHA256 != cover.SHA256 || assets.Cover.MIME != cover.MIME || !samePublicationOptionalInt64(assets.Cover.SizeBytes, &size) {
				return PublicationStageObservation{}, publicationStageMismatch("source-republish cover does not match frozen derivative")
			}
		} else if assets.Cover.State != persistence.PublicationAssetAbsent || firstAudioCover == nil || firstAudioCover.State != persistence.PublicationAssetAbsent {
			return PublicationStageObservation{}, publicationStageMismatch("source-republish candidate contains an unplanned cover")
		}
		lyrics := input.SourceRepublish.Lyrics
		if lyrics.State == "value" {
			readbackLyrics := capture.Tags["LYRICS"]
			if assets.Lyrics.State == persistence.PublicationAssetEmbedded && (assets.Lyrics.SHA256 != lyrics.SHA256 || assets.Lyrics.Format != lrclib.LyricsFormat(lyrics.Text) || len(readbackLyrics) != 1 || readbackLyrics[0] != lyrics.Text) {
				return PublicationStageObservation{}, publicationStageMismatch("source-republish lyrics do not match frozen text")
			}
			if assets.Lyrics.State != persistence.PublicationAssetEmbedded && assets.Lyrics.State != persistence.PublicationAssetAbsent {
				return PublicationStageObservation{}, publicationStageMismatch("source-republish lyrics have an invalid optional outcome")
			}
		} else if assets.Lyrics.State != persistence.PublicationAssetAbsent {
			return PublicationStageObservation{}, publicationStageMismatch("source-republish candidate contains unplanned lyrics")
		}
	}
	if retryLyrics != nil && (assets.Cover.State != input.AutomaticLyricsRetry.CurrentAssets.Cover.State || assets.Cover.SHA256 != input.AutomaticLyricsRetry.CurrentAssets.Cover.SHA256 || assets.Cover.MIME != input.AutomaticLyricsRetry.CurrentAssets.Cover.MIME || !sameOptionalPublicationSize(assets.Cover.SizeBytes, input.AutomaticLyricsRetry.CurrentAssets.Cover.SizeBytes)) {
		return PublicationStageObservation{}, errors.New("automatic retry changed the verified current cover")
	}
	if input.Version == persistence.PublicationAudioUpgradeInputsVersion && input.AudioUpgrade != nil && !reflect.DeepEqual(assets, input.AudioUpgrade.Current.Assets) {
		return PublicationStageObservation{}, publicationStageMismatch("audio-upgrade stage assets do not match current publication")
	}
	if input.ProviderTags != nil && !reflect.DeepEqual(assets, expectedAssets) {
		return PublicationStageObservation{}, errors.New("provider-tag stage assets do not match current publication")
	}
	result.Assets, err = json.Marshal(assets)
	if err != nil {
		return PublicationStageObservation{}, fmt.Errorf("encode publication stage assets: %w", err)
	}
	result.QualityPolicyVersion = input.QualityPolicyVersion
	return result, nil
}

func digestObservedPublicationFile(ctx context.Context, file sourcefs.RegularFile) (string, error) {
	hash := sha256.New()
	err := file.Borrow(ctx, func(native *os.File) error {
		_, err := io.Copy(hash, inspectionContextReader{ctx: ctx, reader: native})
		return err
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), ctx.Err()
}

func samePublicationOptionalInt64(left, right *int64) bool {
	return left == nil && right == nil || left != nil && right != nil && *left == *right
}

func sameOptionalPublicationSize(left, right *int64) bool {
	return left == nil && right == nil || left != nil && right != nil && *left == *right
}

func publicationStageSampleRateMatches(expected *int, actual *int64) bool {
	return expected == nil || actual != nil && *actual == int64(*expected)
}

func publicationStageAudioPlan(input persistence.PublicationInputs, facts persistence.PersistedAudioFacts) (publication.AudioTransformPlan, error) {
	format := input.Format
	if input.Rewrite != nil {
		// A rewrite republishes the already-encoded artifact. Preserve its
		// verified codec/container rather than applying the requested format a
		// second time (which could cause another lossy encode).
		format = publication.AudioFormatSource
	}
	return publication.PlanAudioTransform(format, facts.AudioSourceFacts())
}

func publicationContainerMatches(probeName string, expected publication.AudioContainer) bool {
	for _, name := range strings.Split(probeName, ",") {
		name = strings.TrimSpace(name)
		switch expected {
		case publication.AudioContainerMKA:
			if name == "matroska" || name == "webm" {
				return true
			}
		case publication.AudioContainerM4A:
			if name == "mov" || name == "mp4" || name == "m4a" || name == "ipod" {
				return true
			}
		case publication.AudioContainerOGG, publication.AudioContainerOpus:
			if name == "ogg" {
				return true
			}
		default:
			if name == string(expected) {
				return true
			}
		}
	}
	return false
}

func publicationCodecLossless(codec string) (bool, bool) {
	switch codec {
	case "flac", "alac", "pcm_s16le", "pcm_s24le", "pcm_s32le", "pcm_f32le", "pcm_f64le":
		return true, true
	case "aac", "mp3", "opus", "vorbis", "ac3", "eac3":
		return false, true
	default:
		return false, false
	}
}

func inputAudioFacts(input persistence.PublicationInputs) persistence.PersistedAudioFacts {
	if input.Audio != nil {
		return input.Audio.AudioFacts
	}
	return input.Rewrite.AudioFacts
}

func persistedPublicationStageAudioFacts(index int, codec string, lossless bool, channels *int64, channelLayout *string, bitrate, bitDepth, sampleRate *int64, container publication.AudioContainer) (persistence.PersistedAudioFacts, error) {
	toInt := func(value *int64) (*int, error) {
		if value == nil {
			return nil, nil
		}
		converted := int(*value)
		if int64(converted) != *value {
			return nil, errors.New("publication stage audio measurement is out of range")
		}
		return &converted, nil
	}
	channelsValue, err := toInt(channels)
	if err != nil {
		return persistence.PersistedAudioFacts{}, err
	}
	bitrateValue, err := toInt(bitrate)
	if err != nil {
		return persistence.PersistedAudioFacts{}, err
	}
	bitDepthValue, err := toInt(bitDepth)
	if err != nil {
		return persistence.PersistedAudioFacts{}, err
	}
	sampleRateValue, err := toInt(sampleRate)
	if err != nil {
		return persistence.PersistedAudioFacts{}, err
	}
	losslessValue := lossless
	layout := ""
	if channelLayout != nil {
		layout = *channelLayout
	}
	return persistence.PersistedAudioFacts{
		StreamIndex: index, Codec: codec, Lossless: &losslessValue,
		Channels: channelsValue, ChannelLayout: layout, Bitrate: bitrateValue, BitDepth: bitDepthValue, SampleRate: sampleRateValue,
		Container: container, SupportedSourceContainer: publicationSourceFactsSupported(container, codec),
	}, nil
}

func publicationSourceFactsSupported(container publication.AudioContainer, codec string) bool {
	switch container {
	case publication.AudioContainerFLAC:
		return codec == "flac"
	case publication.AudioContainerMP3:
		return codec == "mp3"
	case publication.AudioContainerWAV:
		return strings.HasPrefix(codec, "pcm_") && (strings.HasSuffix(codec, "le") || strings.HasSuffix(codec, "be"))
	case publication.AudioContainerOGG:
		return codec == "vorbis"
	case publication.AudioContainerOpus:
		return codec == "opus"
	case publication.AudioContainerAAC:
		return codec == "aac"
	case publication.AudioContainerM4A:
		return codec == "aac" || codec == "alac"
	case publication.AudioContainerMKA:
		switch codec {
		case "flac", "opus", "vorbis", "aac", "mp3", "alac":
			return true
		}
	default:
		return false
	}
	return false
}

func equalTags(actual, desired map[string][]string) bool {
	for key, values := range desired {
		got, ok := actual[key]
		if len(values) == 0 {
			if ok && len(got) != 0 {
				return false
			}
			continue
		}
		if !ok || len(got) != len(values) {
			return false
		}
		for i := range values {
			if got[i] != values[i] {
				return false
			}
		}
	}
	for key, values := range actual {
		if _, requested := desired[key]; !requested && len(values) != 0 {
			return false
		}
	}
	return true
}
func validatePublicationTopology(raw []byte) error {
	var response struct {
		Streams []struct {
			Type string `json:"codec_type"`
		} `json:"streams"`
		Chapters []json.RawMessage `json:"chapters"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return fmt.Errorf("decode publication topology: %w", err)
	}
	count := 0
	for _, stream := range response.Streams {
		if stream.Type != "audio" {
			return errors.New("publication stage contains a non-audio stream")
		}
		count++
	}
	if count != 1 || len(response.Chapters) != 0 {
		return errors.New("publication stage has unexpected stream topology or chapters")
	}
	return nil
}

// validateNativeRewriteTopology allows only the one native picture stream that
// corresponds to the cover read back from the rewritten file. All other
// non-audio streams remain forbidden; generic publication topology stays strict.
func validateNativeRewriteTopology(raw []byte, cover persistence.PublicationCoverOutcome) error {
	var response struct {
		Streams []struct {
			Type        string `json:"codec_type"`
			Codec       string `json:"codec_name"`
			Disposition struct {
				AttachedPicture int `json:"attached_pic"`
			} `json:"disposition"`
		} `json:"streams"`
		Chapters []json.RawMessage `json:"chapters"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return fmt.Errorf("decode native rewrite topology: %w", err)
	}
	audioCount, pictureCount := 0, 0
	for _, stream := range response.Streams {
		switch stream.Type {
		case "audio":
			audioCount++
		case "video":
			if stream.Disposition.AttachedPicture != 1 || cover.State != persistence.PublicationAssetEmbedded {
				return errors.New("native rewrite contains an unauthorized non-audio stream")
			}
			mime := ""
			switch stream.Codec {
			case "mjpeg", "jpeg":
				mime = "image/jpeg"
			case "png":
				mime = "image/png"
			}
			if mime == "" || mime != cover.MIME {
				return errors.New("native rewrite attached picture does not match read-back cover format")
			}
			pictureCount++
		default:
			return errors.New("native rewrite contains an unauthorized non-audio stream")
		}
	}
	wantPictures := 0
	if cover.State == persistence.PublicationAssetEmbedded {
		wantPictures = 1
	}
	if audioCount != 1 || pictureCount != wantPictures || len(response.Chapters) != 0 {
		return errors.New("native rewrite has unexpected audio, cover, or chapter topology")
	}
	return nil
}

func isPlainTagOnlyRewriteInput(input persistence.PublicationInputs) bool {
	return input.Version == persistence.PublicationInputsVersion && input.IntentKind == "rewrite" &&
		input.Format == publication.AudioFormatSource && input.Rewrite != nil && input.Audio == nil &&
		input.AudioUpgrade == nil && input.ProviderTags == nil && input.ManualLyrics == nil &&
		input.ManualCover == nil && input.AutomaticLyricsRetry == nil && input.SourceRepublish == nil &&
		input.InitialLyrics == nil
}

func isManualCoverOnlyRewriteInput(input persistence.PublicationInputs) bool {
	return input.Version == persistence.PublicationInputsVersion && input.IntentKind == "rewrite" &&
		input.Format == publication.AudioFormatSource && input.Rewrite != nil && input.Audio == nil &&
		input.AudioUpgrade == nil && input.ProviderTags == nil && input.ManualLyrics == nil &&
		input.ManualCover != nil && input.AutomaticLyricsRetry == nil && input.SourceRepublish == nil &&
		input.InitialLyrics == nil
}

// validateFirstAudioCoverTopology permits only the representation supported by
// the output container: attached pictures for FLAC/MP3/M4A and tagged image
// attachments (including Matroska's attached-picture video representation) for
// Matroska. The read-back cover outcome authorizes its format.
func validateFirstAudioCoverTopology(raw []byte, container publication.AudioContainer, cover persistence.PublicationCoverOutcome) error {
	var response struct {
		Streams []struct {
			Type        string `json:"codec_type"`
			Codec       string `json:"codec_name"`
			Disposition struct {
				AttachedPicture int `json:"attached_pic"`
			} `json:"disposition"`
			Tags map[string]string `json:"tags"`
		} `json:"streams"`
		Chapters []json.RawMessage `json:"chapters"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return fmt.Errorf("decode first-audio publication topology: %w", err)
	}
	audioCount, imageCount := 0, 0
	for _, stream := range response.Streams {
		switch stream.Type {
		case "audio":
			audioCount++
		case "video":
			if stream.Disposition.AttachedPicture != 1 {
				return errors.New("first-audio candidate contains an unauthorized non-audio stream")
			}
			if container == publication.AudioContainerMKA {
				if cover.State != persistence.PublicationAssetEmbedded || !coverFormatMatchesCodec(cover.MIME, stream.Codec) || !validPublicationCoverAttachment(stream.Tags["filename"], stream.Tags["mimetype"], cover.MIME) {
					return errors.New("first-audio Matroska attached picture does not match read-back cover")
				}
			} else if (container != publication.AudioContainerFLAC && container != publication.AudioContainerMP3 && container != publication.AudioContainerM4A) || cover.State != persistence.PublicationAssetEmbedded || !coverFormatMatchesCodec(cover.MIME, stream.Codec) {
				return errors.New("first-audio candidate contains an unauthorized non-audio stream")
			}
			imageCount++
		case "attachment":
			if container != publication.AudioContainerMKA || cover.State != persistence.PublicationAssetEmbedded || !validPublicationCoverAttachment(stream.Tags["filename"], stream.Tags["mimetype"], cover.MIME) {
				return errors.New("first-audio Matroska candidate contains an unauthorized attachment")
			}
			imageCount++
		default:
			return errors.New("first-audio candidate contains an unauthorized non-audio stream")
		}
	}
	wantImages := 0
	if cover.State == persistence.PublicationAssetEmbedded {
		wantImages = 1
	}
	if audioCount != 1 || imageCount != wantImages || len(response.Chapters) != 0 {
		return errors.New("first-audio candidate has unexpected audio, cover, attachment, or chapter topology")
	}
	return nil
}

func validPublicationCoverAttachment(filename, mime, coverMIME string) bool {
	filename = strings.ToLower(filename)
	mime = strings.ToLower(mime)
	validName := coverMIME == "image/png" && strings.HasSuffix(filename, ".png") || coverMIME == "image/jpeg" && (strings.HasSuffix(filename, ".jpg") || strings.HasSuffix(filename, ".jpeg"))
	return mime == coverMIME && validName
}

// validateAudioUpgradeTopology accepts the exact CURRENT artwork inventory: one
// audio stream and one attached picture or image attachment per preserved image.
// Formats are not constrained by container or codec; a declared stream MIME must
// match the inventory multiset when the inventory records any MIME at all.
func validateAudioUpgradeTopology(raw []byte, inventory []metadata.ArtworkInventoryEntry) error {
	var response struct {
		Streams []struct {
			Type        string `json:"codec_type"`
			Disposition struct {
				AttachedPicture int `json:"attached_pic"`
			} `json:"disposition"`
			Tags map[string]string `json:"tags"`
		} `json:"streams"`
		Chapters []json.RawMessage `json:"chapters"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return fmt.Errorf("decode audio-upgrade topology: %w", err)
	}
	remainingMIME := make(map[string]int, len(inventory))
	for _, entry := range inventory {
		if entry.MIME != "" {
			remainingMIME[strings.ToLower(entry.MIME)]++
		}
	}
	claimMIME := func(mime string) error {
		if mime == "" || len(remainingMIME) == 0 {
			return nil
		}
		mime = strings.ToLower(mime)
		if remainingMIME[mime] == 0 {
			return errors.New("audio-upgrade candidate artwork MIME does not match current publication")
		}
		remainingMIME[mime]--
		return nil
	}
	audioCount, imageCount := 0, 0
	for _, stream := range response.Streams {
		switch stream.Type {
		case "audio":
			audioCount++
		case "video":
			if stream.Disposition.AttachedPicture != 1 {
				return errors.New("audio-upgrade candidate contains an unauthorized video stream")
			}
			if err := claimMIME(stream.Tags["mimetype"]); err != nil {
				return err
			}
			imageCount++
		case "attachment":
			mime := strings.ToLower(stream.Tags["mimetype"])
			if !strings.HasPrefix(mime, "image/") {
				return errors.New("audio-upgrade candidate contains an unauthorized attachment")
			}
			if err := claimMIME(mime); err != nil {
				return err
			}
			imageCount++
		default:
			return errors.New("audio-upgrade candidate contains an unauthorized non-audio stream")
		}
	}
	if audioCount != 1 || imageCount != len(inventory) || len(response.Chapters) != 0 {
		return errors.New("audio-upgrade candidate has unexpected audio, artwork, or chapter topology")
	}
	return nil
}

func coverFormatMatchesCodec(mime, codec string) bool {
	return mime == "image/png" && codec == "png" || mime == "image/jpeg" && (codec == "mjpeg" || codec == "jpeg")
}

func validateAutomaticLyricsRetryTopology(raw []byte, expected persistence.PublicationCoverOutcome) error {
	var response struct {
		Streams []struct {
			Type        string `json:"codec_type"`
			Codec       string `json:"codec_name"`
			Index       int    `json:"index"`
			Disposition struct {
				AttachedPicture int `json:"attached_pic"`
			} `json:"disposition"`
		} `json:"streams"`
		Chapters []json.RawMessage `json:"chapters"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return fmt.Errorf("decode automatic retry topology: %w", err)
	}
	audioCount, pictureCount := 0, 0
	lastIndex := -1
	for _, stream := range response.Streams {
		if stream.Index < 0 || stream.Index == lastIndex {
			return errors.New("automatic retry has an invalid or duplicate stream index")
		}
		lastIndex = stream.Index
		if stream.Type == "audio" {
			audioCount++
			continue
		}
		if stream.Type != "video" || stream.Disposition.AttachedPicture != 1 || expected.State != persistence.PublicationAssetEmbedded {
			return errors.New("automatic retry contains an unauthorized non-audio stream")
		}
		switch {
		case expected.MIME == "image/jpeg" && (stream.Codec == "mjpeg" || stream.Codec == "jpeg"):
		case expected.MIME == "image/png" && stream.Codec == "png":
		default:
			return errors.New("automatic retry attached picture does not match frozen cover format")
		}
		pictureCount++
	}
	wantPictures := 0
	if expected.State == persistence.PublicationAssetEmbedded {
		wantPictures = 1
	}
	if audioCount != 1 || pictureCount != wantPictures || len(response.Chapters) != 0 {
		return errors.New("automatic retry has unexpected audio, cover, or chapter topology")
	}
	return nil
}
