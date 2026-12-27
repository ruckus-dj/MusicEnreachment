package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/metadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

// prepareAutomaticLyricsRetry resolves the exact automatic lyrics retry against
// the CURRENT publication without claiming a delivery or retaining output
// locks, file handles, or transactions across the provider lookup.
func (service *PublicationAssetPreparer) prepareAutomaticLyricsRetry(
	ctx context.Context,
	capture *persistence.PublicationAssetPreparation,
) (persistence.PublicationPreparedLyrics, error) {
	var zero persistence.PublicationPreparedLyrics
	if service == nil || service.repository == nil || service.registry == nil ||
		!service.platform.Supported() || service.commands == nil || service.lyrics == nil {
		return zero, errors.New("automatic lyrics retry dependencies are incomplete")
	}
	if capture == nil {
		return zero, errors.New("automatic lyrics retry capture is incomplete")
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	input := capture.Input
	if input.AutomaticLyricsRetry == nil || input.Rewrite == nil {
		return zero, errors.New("automatic lyrics retry input is incomplete")
	}
	if err := input.Validate(); err != nil {
		return zero, fmt.Errorf("validate automatic lyrics retry input: %w", err)
	}
	if input.IntentKind != "rewrite" || input.Format != publication.AudioFormatSource ||
		input.Audio != nil || input.AudioUpgrade != nil || input.ProviderTags != nil ||
		input.ManualLyrics != nil || input.ManualCover != nil || input.InitialLyrics != nil ||
		input.SourceRepublish != nil {
		return zero, errors.New("automatic lyrics retry input is not an exclusive source rewrite")
	}
	if !capture.Current.LRCLIBEnabled {
		return zero, errors.New("automatic lyrics retry is disabled")
	}
	request, err := service.currentLyricsRequest(ctx, capture)
	if err != nil {
		return zero, err
	}
	request.CatalogMode = domain.ForceRefresh
	resolved, err := service.lyrics.withConfirmedReplies().ResolveWithEnabled(ctx, request, capture.Current.LRCLIBEnabled)
	if err != nil {
		return zero, fmt.Errorf("resolve current publication lyrics: %w", err)
	}
	if resolved.LookupKey == "" {
		return zero, errors.New("automatic lyrics retry lookup failed")
	}
	prepared := persistence.PublicationPreparedLyrics{
		MeasuredDuration: request.Metadata.Duration,
		Mode:             capture.Current.LyricsMode,
		Source:           resolved.Source,
		Lyrics:           resolved.Lyrics,
		SHA256:           resolved.SHA256,
		WarningCode:      resolved.WarningCode,
		LookupKey:        resolved.LookupKey,
	}
	if err := prepared.Validate(); err != nil {
		return zero, fmt.Errorf("validate prepared automatic lyrics: %w", err)
	}
	return prepared, nil
}

func (service *PublicationAssetPreparer) prepareProviderTagLyrics(
	ctx context.Context, capture *persistence.PublicationAssetPreparation,
) (persistence.PublicationPreparedLyrics, error) {
	current := capture.Current
	keep := persistence.PublicationPreparedLyrics{Source: "none", KeepCurrent: true}
	if current.KeepLyrics {
		return keep, nil
	}
	request, err := service.currentLyricsRequest(ctx, capture)
	if err != nil {
		return persistence.PublicationPreparedLyrics{}, err
	}
	if persistence.PublicationLyricsKey(request.Metadata, current.LyricsMode) == current.LyricsLookupKey {
		return keep, nil
	}
	resolved, err := service.lyrics.withConfirmedReplies().ResolveWithEnabled(ctx, request, current.LRCLIBEnabled)
	if err != nil {
		return persistence.PublicationPreparedLyrics{}, fmt.Errorf("resolve provider tag lyrics: %w", err)
	}
	if publicationLyricsLookupRetryable(resolved.WarningCode) && capture.Guard.RiverAttempt < capture.MaxAttempts {
		return persistence.PublicationPreparedLyrics{}, errors.New("provider tag lyrics lookup failed")
	}
	// A failed lookup cannot confirm absence or override the selected format.
	if resolved.LookupKey == "" {
		keep.WarningCode = resolved.WarningCode
		if keep.WarningCode == "" {
			keep.WarningCode = "lyrics_lookup_failed"
		}
		if capture.Input.ProviderTags.Current.IncompatibleLyrics(current.LyricsMode) {
			return persistence.PublicationPreparedLyrics{Source: "none", Mode: current.LyricsMode, WarningCode: keep.WarningCode}, nil
		}
		return keep, nil
	}
	return persistence.PublicationPreparedLyrics{
		Mode: current.LyricsMode, Source: resolved.Source, Lyrics: resolved.Lyrics,
		SHA256: resolved.SHA256, WarningCode: resolved.WarningCode, LookupKey: resolved.LookupKey,
	}, nil
}

// Provider rewrites use the final tags from the capture. Only an explicit
// retry reads tags from CURRENT and always measures its duration.
func (service *PublicationAssetPreparer) currentLyricsRequest(
	ctx context.Context, capture *persistence.PublicationAssetPreparation,
) (PublicationLyricsResolutionRequest, error) {
	var zero PublicationLyricsResolutionRequest
	input := capture.Input
	if input.Rewrite == nil || service.registry == nil {
		return zero, errors.New("current lyrics inspection requires a rewrite and settings")
	}
	outputRoot, configured, err := service.registry.GetOutputDirectory(ctx)
	if err != nil {
		return zero, fmt.Errorf("read publication output directory: %w", err)
	}
	if !configured || !filepath.IsAbs(outputRoot) || filepath.Clean(outputRoot) != outputRoot {
		return zero, errors.New("publication output directory is unavailable")
	}
	commands := newSimplePublicationTrackingRunner(service.commands)
	tempDir, inspectionPath, err := copyAutomaticLyricsRetryCurrent(ctx, outputRoot, *input.Rewrite)
	if err != nil {
		return zero, err
	}
	// The private copy is only inspection input. Do not remove it while a
	// command's quiescence is unknown.
	defer func() {
		if !commands.QuiescenceUnknown() {
			_ = os.RemoveAll(tempDir)
		}
	}()

	request := PublicationLyricsResolutionRequest{Metadata: capture.Current.LyricsMatch, LyricsMode: capture.Current.LyricsMode}
	if input.AutomaticLyricsRetry == nil && request.Metadata.Duration > 0 {
		return request, nil
	}
	duration, err := service.probeCurrentLyricsDuration(ctx, capture, commands, inspectionPath)
	if err != nil {
		return zero, err
	}
	if input.AutomaticLyricsRetry == nil {
		request.Metadata.Duration = duration
		return request, nil
	}
	metadataCapture, err := (metadata.Reader{}).Read(ctx, inspectionPath, metadata.ReadRequest{CoverInspection: true})
	if err != nil {
		return zero, fmt.Errorf("read current publication metadata: %w", err)
	}
	request.SelectedSourceTags, request.Metadata = automaticLyricsRetryLookupInputs(metadataCapture, duration, capture.Current.LyricsMatch)
	if input.AutomaticLyricsRetry.CurrentAssets.ValidateAgainstMetadata(metadataCapture.Tags, nil) != nil ||
		!equalTags(request.SelectedSourceTags, input.DesiredTags) || firstPublicationLyricsProviderReason(true, request.Metadata) != "" {
		return zero, errors.New("automatic lyrics retry metadata changed or is incomplete")
	}
	return request, nil
}

func (service *PublicationAssetPreparer) probeCurrentLyricsDuration(
	ctx context.Context, capture *persistence.PublicationAssetPreparation, commands *simplePublicationTrackingRunner, inspectionPath string,
) (float64, error) {
	if service.commands == nil || !service.platform.Supported() {
		return 0, errors.New("current lyrics duration probe dependencies are incomplete")
	}
	toolsRoot, configured, err := service.registry.GetToolsDirectory(ctx)
	if err != nil {
		return 0, fmt.Errorf("read publication tools directory: %w", err)
	}
	if !configured || !filepath.IsAbs(toolsRoot) || filepath.Clean(toolsRoot) != toolsRoot {
		return 0, errors.New("publication tools directory is unavailable")
	}

	frozen := capture.Input.Tools
	if len(frozen) != 2 {
		return 0, errors.New("automatic lyrics retry pinned tools are incomplete")
	}
	installation, err := service.repository.GetInstallation(ctx, frozen[0].InstallationID)
	if err != nil {
		return 0, fmt.Errorf("read automatic lyrics retry tool installation: %w", err)
	}
	resolver := &PublicationPinnedToolsResolver{
		runner: simplePublicationToolCommands{runner: commands}, platform: service.platform,
	}
	executables, valid, err := resolver.resolveHeldSnapshot(ctx, frozen, installation, toolsRoot,
		func(ctx context.Context) (bool, error) {
			fresh, err := service.repository.ReadPublicationAssetPreparation(ctx,
				capture.Guard.OperationID, capture.Guard.RiverJobID, capture.Guard.RiverAttempt)
			if err != nil {
				return false, err
			}
			return fresh != nil && reflect.DeepEqual(fresh.Guard, capture.Guard) && reflect.DeepEqual(fresh.Current, capture.Current) &&
				sameSimplePublicationInputs(fresh.Input, capture.Input), nil
		})
	if err != nil {
		return 0, fmt.Errorf("verify automatic lyrics retry pinned tools: %w", err)
	}
	if !valid {
		return 0, errors.New("automatic lyrics retry pinned tools are unavailable")
	}

	probe, probeErr := commands.Run(ctx, executables.FFprobe,
		"-v", "error", "-show_entries", "format=duration", "-of", "json", inspectionPath)
	if !probe.QuiescenceEstablished {
		return 0, errors.Join(probeErr, errors.New("automatic lyrics retry duration probe quiescence was not established"))
	}
	if probeErr != nil {
		return 0, fmt.Errorf("probe current publication duration: %w", probeErr)
	}
	var data struct {
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(probe.Output, &data); err != nil {
		return 0, fmt.Errorf("decode current publication duration: %w", err)
	}
	duration, err := strconv.ParseFloat(strings.TrimSpace(data.Format.Duration), 64)
	if err != nil || duration <= 0 || math.IsNaN(duration) || math.IsInf(duration, 0) {
		duration = 0
	}
	return duration, nil
}

// copyAutomaticLyricsRetryCurrent verifies the pinned CURRENT publication
// against its frozen witness and copies it to a private inspection file. It
// closes every output capability before returning, so no lock or handle is
// held across the subsequent probe or provider lookup.
func copyAutomaticLyricsRetryCurrent(
	ctx context.Context,
	outputRoot string,
	rewrite persistence.PublicationRewriteInput,
) (tempDir, inspectionPath string, resultErr error) {
	root, err := sourcefs.NewOutputOpener().OpenRoot(ctx, outputRoot)
	if err != nil {
		return "", "", fmt.Errorf("open publication output directory: %w", err)
	}
	parent, chain, err := openExistingPublicationParent(ctx, root, rewrite.RelativePath)
	if err != nil {
		_ = root.Close()
		return "", "", fmt.Errorf("open current publication parent: %w", err)
	}
	mutation, ok := parent.(sourcefs.OutputMutation)
	if !ok {
		closeOutputChain(chain)
		_ = root.Close()
		return "", "", errors.New("native current publication inspection is unavailable")
	}
	file, err := mutation.OpenExistingRegular(ctx, path.Base(rewrite.RelativePath))
	if err != nil {
		closeOutputChain(chain)
		_ = root.Close()
		return "", "", fmt.Errorf("open current publication: %w", err)
	}
	tempDir, err = os.MkdirTemp("", "publication-asset-retry-")
	if err != nil {
		_ = file.Close()
		closeOutputChain(chain)
		_ = root.Close()
		return "", "", fmt.Errorf("create private publication inspection directory: %w", err)
	}
	inspectionPath = filepath.Join(tempDir, "current"+path.Ext(rewrite.RelativePath))
	copyErr := copyFrozenAudioUpgradeInspection(ctx, file, rewrite.Ownership, inspectionPath)
	fileErr := file.Close()
	closeOutputChain(chain)
	rootErr := root.Close()
	if err := errors.Join(copyErr, fileErr, rootErr); err != nil {
		_ = os.RemoveAll(tempDir)
		return "", "", err
	}
	return tempDir, inspectionPath, nil
}
