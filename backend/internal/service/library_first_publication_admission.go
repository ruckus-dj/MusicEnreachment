package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

// FirstPublicationConfirmation binds an admission to the preview the user
// confirmed. A preview is not itself an authorization: all its inputs are
// checked again under the admission transaction's database guards. Receipt is
// optional and, when present, restricts ordinary first publication to the exact
// association and variant recorded by the saved matching confirmation.
// ExpectedGeneration marks a confirmed CURRENT audio replacement: nil means
// FIRST publication, a non-nil value must equal the exact CURRENT generation and
// never falls back to FIRST or to another generation.
type FirstPublicationConfirmation struct {
	PreviewDigest      string
	ExpectedEpoch      uuid.UUID
	ExpectedGeneration *uuid.UUID
	SourceChoice       *FirstPublicationSourceChoice
	Receipt            *persistence.MatchingReceiptPublicationSource
}

// ErrAutomaticAlbumNamespaceUnavailable is a planning failure, not evidence
// that another delivery superseded the position's grant.
var ErrAutomaticAlbumNamespaceUnavailable = errors.New("automatic publication output namespace unavailable")

// ErrAutomaticAlbumAdmissionBlocked is a deterministic refusal from the
// current preview, not a conflict that another delivery can resolve.
var ErrAutomaticAlbumAdmissionBlocked = errors.New("automatic album position has publication preview blockers")

type firstPublicationAdmissionRepository interface {
	firstPublicationContextReader
	GetInstallation(context.Context, uuid.UUID) (*persistence.ToolInstallation, error)
	AdmitFirstPublicationFromPreview(context.Context, persistence.FirstPublicationAdmission, persistence.RiverInserter) (uuid.UUID, error)
}

// AdmitFirst admits the exact source and plan displayed by PreviewFirst. The
// transaction callback reconstructs the preview from its authoritative
// snapshot before it permits namespace reservation or publication admission.
func (service *LibraryPublications) AdmitFirst(ctx context.Context, releaseID, positionID uuid.UUID, confirmation FirstPublicationConfirmation) (uuid.UUID, error) {
	return service.admitFirstWithReceipt(ctx, releaseID, positionID, confirmation.PreviewDigest, confirmation.ExpectedEpoch, confirmation.SourceChoice, confirmation.Receipt, nil)
}

func automaticFirstSourceChoiceWithReason(snapshot *persistence.LibraryFirstPublicationContext, format publication.AudioPublicationFormat) (FirstPublicationSourceChoice, string, error) {
	if snapshot == nil {
		return FirstPublicationSourceChoice{}, "", persistence.ErrPublicationAdmissionConflict
	}
	candidates := make([]publication.QualityCandidate, 0, len(snapshot.Sources))
	hasExplicitStream := false
	for _, source := range snapshot.Sources {
		// Automatic admission does not make a stream choice inside a multi-audio file.
		requiresExplicitStream := source.RequiresExplicitStreamSelection || source.AudioStreamCount != 1
		if _, err := publication.PlanAudioTransform(format, source.Quality.AudioSourceFacts()); err != nil {
			continue
		}
		if requiresExplicitStream {
			if source.RequiresExplicitStreamSelection || source.AudioStreamCount > 1 {
				hasExplicitStream = true
			}
			continue
		}
		lossless := source.Quality.Lossless
		candidate := publication.QualityCandidate{VariantID: source.Selection.MediaVariantID, LocationUUID: source.Selection.LocationID.String(), StreamIndex: source.Quality.StreamIndex,
			Lossless: lossless, Codec: source.Quality.Codec, Channels: source.Quality.Channels, Layout: source.ChannelLayout,
			BitDepth: source.Quality.BitDepth, SampleRate: source.Quality.SampleRate, Bitrate: source.Quality.Bitrate}
		candidates = append(candidates, candidate)
	}
	selection := publication.SelectQuality(candidates, nil)
	if selection.RequiresManual || selection.Candidate == nil {
		if len(candidates) > 0 {
			return FirstPublicationSourceChoice{}, "ambiguous_quality", persistence.ErrPublicationAdmissionConflict
		}
		if hasExplicitStream {
			return FirstPublicationSourceChoice{}, "manual_stream_selection", persistence.ErrPublicationAdmissionConflict
		}
		return FirstPublicationSourceChoice{}, "", persistence.ErrPublicationAdmissionConflict
	}
	for _, source := range snapshot.Sources {
		if source.Selection.MediaVariantID == selection.Candidate.VariantID && source.Selection.LocationID.String() == selection.Candidate.LocationUUID && source.Quality.StreamIndex == selection.Candidate.StreamIndex {
			return FirstPublicationSourceChoice{LocationID: source.Selection.LocationID, MediaVariantID: source.Selection.MediaVariantID, StreamIndex: source.Quality.StreamIndex}, "", nil
		}
	}
	return FirstPublicationSourceChoice{}, "", persistence.ErrPublicationAdmissionConflict
}

func (service *LibraryPublications) admitFirstWithReceipt(ctx context.Context, releaseID, positionID uuid.UUID, previewDigest string, expectedEpoch uuid.UUID, sourceChoice *FirstPublicationSourceChoice, receipt *persistence.MatchingReceiptPublicationSource, preparedAlbum *preparedAutomaticAlbum) (uuid.UUID, error) {
	var album *persistence.PublicationAutoAlbumRequest
	currentAlbum := preparedAlbum != nil
	if preparedAlbum != nil {
		album = &preparedAlbum.request
	}
	if service == nil || service.repository == nil || service.settings == nil || service.river == nil ||
		releaseID == uuid.Nil || positionID == uuid.Nil || expectedEpoch == uuid.Nil ||
		album == nil && !validFirstPublicationPreviewDigest(previewDigest) {
		return uuid.Nil, persistence.ErrPublicationAdmissionConflict
	}
	hasReceipt := receipt != nil
	var receiptValue persistence.MatchingReceiptPublicationSource
	if hasReceipt {
		receiptValue = *receipt
		if album != nil || sourceChoice == nil || !validMatchingReceiptPublicationSource(receiptValue) {
			return uuid.Nil, persistence.ErrPublicationAdmissionConflict
		}
	}
	repository, ok := service.repository.(firstPublicationAdmissionRepository)
	if !ok {
		return uuid.Nil, errors.New("first publication admission is unavailable")
	}
	planningSettings, ok := service.settings.(firstPublicationFormatSettings)
	if !ok {
		return uuid.Nil, errors.New("first publication settings are unavailable")
	}

	// Capture one coherent view for choosing the immutable source and tool pair.
	snapshot, err := repository.ReadLibraryFirstPublicationContext(ctx, releaseID, positionID)
	if err != nil {
		return uuid.Nil, fmt.Errorf("read first publication context: %w", err)
	}
	if snapshot == nil || snapshot.Library == nil {
		return uuid.Nil, persistence.ErrPublicationAdmissionConflict
	}
	if snapshot.Library.ActiveEpoch != expectedEpoch {
		if currentAlbum {
			return uuid.Nil, persistence.ErrAutomaticAlbumPositionSuperseded
		}
		return uuid.Nil, persistence.ErrPublicationAdmissionConflict
	}
	if currentAlbum {
		if snapshot.Library.Current != nil {
			return uuid.Nil, persistence.ErrAutomaticAlbumPositionSuperseded
		}
		if snapshot.Library.ActiveAttempt != nil {
			return uuid.Nil, automaticAlbumPositionBusy(snapshot.Library.ActiveAttempt.ID)
		}
	}
	// Artwork is prepared before the snapshot used for planning and admission.
	// The primary service reports definitive absence as success; pending or
	// temporarily unavailable providers block instead of silently publishing
	// without a cover. Album positions use the current saved cover facts instead.
	if album == nil && firstPublicationCoverPreparationEligible(snapshot) {
		initialReleaseMBID := snapshot.ArtworkEditionMBID
		initialCover := snapshot.EffectiveCover
		derivativeWasPending := publicationCoverDerivativePending(snapshot.EffectiveCoverInput)
		snapshot, err = service.prepareFirstCover(ctx, releaseID, positionID, snapshot)
		if err != nil {
			return uuid.Nil, err
		}
		if snapshot == nil || snapshot.Library == nil || snapshot.Library.ActiveEpoch != expectedEpoch {
			return uuid.Nil, persistence.ErrPublicationAdmissionConflict
		}
		if snapshot.ArtworkEditionMBID != initialReleaseMBID {
			return uuid.Nil, fmt.Errorf("exact MusicBrainz release changed during artwork preparation: %w", persistence.ErrPublicationAdmissionConflict)
		}
		if !reflect.DeepEqual(initialCover, snapshot.EffectiveCover) ||
			derivativeWasPending && !publicationCoverDerivativePending(snapshot.EffectiveCoverInput) {
			return uuid.Nil, ErrPublicationArtworkPrepared
		}
	}
	runtimeSettings, err := planningSettings.ReadPublicationPlanningSettings(ctx)
	if err != nil {
		return uuid.Nil, fmt.Errorf("read publication planning settings: %w", err)
	}
	if snapshot == nil || snapshot.Library == nil || snapshot.Library.ActiveEpoch != expectedEpoch {
		return uuid.Nil, persistence.ErrPublicationAdmissionConflict
	}
	automatic := sourceChoice == nil
	if currentAlbum {
		// Classify the source even if the cover changed after dispatch.
		choice, err := currentAutomaticAlbumSourceChoice(snapshot, publication.AudioPublicationFormat(runtimeSettings.PublicationFormat), album, positionID)
		if err != nil {
			return uuid.Nil, err
		}
		sourceChoice = &choice
		current, ok := service.repository.(automaticAlbumCurrentRepository)
		if !ok {
			return uuid.Nil, errors.New("current automatic album cover reader is unavailable")
		}
		ready, err := current.ReadAutomaticAlbumCurrentCover(ctx, snapshot)
		if err != nil {
			return uuid.Nil, err
		}
		if !ready {
			return uuid.Nil, errAutomaticAlbumCurrentPrerequisites
		}
		preparedAlbum.cover = snapshot.EffectiveCover
	}
	// Artwork binds provider state to the exact MusicBrainz release that existed
	// when preparation ran. Admission must reject a relink to a different
	// edition rather than publish a cover chosen for the old one.
	preparedReleaseMBID := snapshot.ArtworkEditionMBID
	if publicationCoverDerivativePending(snapshot.EffectiveCoverInput) {
		return uuid.Nil, ErrProviderArtworkPending
	}
	var receiptVariantID domain.MediaVariantID
	if hasReceipt {
		if snapshot.Library.Current != nil {
			return uuid.Nil, persistence.ErrPublicationAdmissionConflict
		}
		snapshot, receiptVariantID, err = scopeFirstPublicationSnapshotToMatchingReceipt(snapshot, receiptValue)
		if err != nil {
			return uuid.Nil, err
		}
	}
	selectedTools, err := service.selectedFFmpegPairForSettings(ctx, runtimeSettings)
	if err != nil {
		return uuid.Nil, fmt.Errorf("select verified publication tools: %w", err)
	}
	if automatic && !currentAlbum {
		choice, choiceErr := firstPublicationAutomaticChoice(snapshot, publication.AudioPublicationFormat(runtimeSettings.PublicationFormat), album, positionID)
		if choiceErr != nil {
			return uuid.Nil, choiceErr
		}
		sourceChoice = &choice
	}
	var preview FirstPublicationPreview
	if hasReceipt {
		preview, err = buildFirstPublicationPreviewFromMatchingReceipt(snapshot, runtimeSettings, selectedTools, releaseID, positionID, sourceChoice)
	} else {
		preview, err = buildFirstPublicationPreviewSelected(snapshot, runtimeSettings, selectedTools, releaseID, positionID, sourceChoice)
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("plan first publication: %w", err)
	}
	if len(preview.Blockers) != 0 || preview.SelectedSource == nil || preview.Transform == nil {
		if currentAlbum && len(preview.Blockers) != 0 {
			return uuid.Nil, deliverydiagnostic.WithFacts(ErrAutomaticAlbumAdmissionBlocked, deliverydiagnostic.Facts{
				Reason: "invalid_input", NextStep: deliverydiagnostic.NextCheckInputs,
			})
		}
		return uuid.Nil, persistence.ErrPublicationAdmissionConflict
	}
	var initialManifest []persistence.PublicationNamespaceNode
	var currentNamespace *persistence.CurrentFirstPublicationNamespace
	if currentAlbum {
		// No user confirmed a particular suffix. Bind the rendered target now,
		// then resolve native names once from the admission snapshot below.
		currentNamespace, err = currentFirstPublicationNamespace(snapshot, runtimeSettings, preview)
		if err != nil {
			return uuid.Nil, ErrAutomaticAlbumNamespaceUnavailable
		}
	} else {
		initialManifest, err = finalizeFirstPublicationNamespace(
			ctx, snapshot, runtimeSettings.OutputDirectory, runtimeSettings.PublicationPathTemplate, &preview,
		)
	}
	if err == nil && album != nil {
		previewDigest = preview.ContextDigest
	}
	if err == nil && hasReceipt {
		err = foldFirstPublicationReceiptDigest(&preview, receiptValue, receiptVariantID)
	}
	if err != nil || preview.ContextDigest != previewDigest {
		if ctx.Err() != nil {
			return uuid.Nil, ctx.Err()
		}
		return uuid.Nil, persistence.ErrPublicationAdmissionConflict
	}

	var selected *persistence.FirstPublicationSource
	for i := range snapshot.Sources {
		source := &snapshot.Sources[i]
		if source.Selection.RootID == preview.SelectedSource.RootID && source.Selection.LocationID == preview.SelectedSource.LocationID &&
			source.Selection.MediaVariantID == preview.SelectedSource.MediaVariantID && source.Quality.StreamIndex == preview.SelectedSource.StreamIndex {
			selected = source
			break
		}
	}
	if selected == nil {
		return uuid.Nil, persistence.ErrPublicationAdmissionConflict
	}
	var currentLyricsKey string
	if currentAlbum {
		lyrics, key, ready, err := service.resolveAutomaticAlbumCurrentLyrics(ctx, snapshot, selected, runtimeSettings.LRCLIBEnabled, runtimeSettings.LyricsMode, album.ExhaustedLyrics[positionID])
		if err != nil {
			return uuid.Nil, err
		}
		if !ready {
			return uuid.Nil, errAutomaticAlbumCurrentPrerequisites
		}
		preparedAlbum.position.Lyrics = lyrics
		currentLyricsKey = key
	}
	if hasReceipt && selected.AssociationID != receiptValue.TrackSourceID {
		return uuid.Nil, persistence.ErrPublicationAdmissionConflict
	}
	frozen := persistence.PublicationInputs{
		Version: persistence.PublicationInputsVersion, QualityPolicyVersion: publication.QualityPolicyVersion,
		IntentKind: "audio", SourceAuthorityMode: "automatic", Format: publication.AudioPublicationFormat(runtimeSettings.PublicationFormat),
		Audio: audioInputCopy(&selected.Input), DesiredTags: cloneDesiredPublicationTags(preview.DesiredTags.Tags),
		InitialLyrics: initialLyricsAuthorityInput(snapshot),
		Tools:         append([]persistence.SourceAnalysisToolSelection(nil), selectedTools...),
	}
	if !automatic {
		frozen.SourceAuthorityMode = "manual"
	}
	if err := frozen.Validate(); err != nil {
		return uuid.Nil, fmt.Errorf("validate first publication inputs: %w", err)
	}
	rawFrozen, err := json.Marshal(frozen)
	if err != nil {
		return uuid.Nil, fmt.Errorf("encode first publication inputs: %w", err)
	}
	candidateID := uuid.New()
	sourceSelection := selected.Selection
	sourceSelection.HoldUUID = uuid.New()
	request := persistence.PublicationAdmission{
		PositionID: positionID, ExpectedReleaseID: releaseID, ExpectedEpoch: expectedEpoch,
		CandidateGeneration: candidateID, IntentKind: "audio", ToolsReadRequired: true,
		Tools:  append([]persistence.SourceAnalysisToolSelection(nil), selectedTools...),
		Source: &sourceSelection, FrozenInputs: rawFrozen,
		NamespaceManifest: initialManifest,
	}
	if selected.AssociationID == uuid.Nil || len(snapshot.SourceAssociations) == 0 {
		return uuid.Nil, persistence.ErrPublicationAdmissionConflict
	}
	associationIntent := &persistence.FirstPublicationSourceSelection{
		AssociationID: selected.AssociationID,
		Associations:  append([]persistence.PublicationSourceAssociation(nil), snapshot.SourceAssociations...),
	}
	first := persistence.FirstPublicationAdmission{
		PublicationAdmission: request, PreviewDigest: previewDigest, SourceSelection: associationIntent,
		AutomaticAlbum: album,
		PrepareFirst: func(ctx context.Context, authoritative persistence.FirstPublicationAdmissionSnapshot, actual persistence.PublicationAdmission) ([]persistence.PublicationNamespaceNode, error) {
			if authoritative.Context == nil || authoritative.Context.Library == nil ||
				authoritative.Context.Library.ActiveEpoch != expectedEpoch ||
				actual.CandidateGeneration != candidateID || actual.ExpectedReleaseID != releaseID || actual.PositionID != positionID || actual.Source == nil {
				return nil, persistence.ErrPublicationAdmissionConflict
			}
			inputChanged := persistence.ErrPublicationAdmissionConflict
			if currentAlbum {
				inputChanged = ErrAutomaticAlbumCurrentInputsChanged
				if authoritative.Context.Library.Current != nil {
					return nil, persistence.ErrAutomaticAlbumPositionSuperseded
				}
				if authoritative.Context.Library.ActiveAttempt != nil {
					return nil, automaticAlbumPositionBusy(authoritative.Context.Library.ActiveAttempt.ID)
				}
			}
			changed := func(reason, message string) error {
				cause := fmt.Errorf("%s: %w", message, inputChanged)
				if currentAlbum {
					field := strings.TrimSuffix(reason, "_changed")
					switch reason {
					case "path_witness_changed":
						field = "rendered_path"
					case "tags_changed":
						field = "desired_tags"
					case "frozen_inputs_changed":
						field = "publication_inputs"
					}
					return automaticAlbumInputChange{
						cause: deliverydiagnostic.InputChange(ctx, cause, field, true, true, true), reason: reason,
					}
				}
				return cause
			}
			var transactionReceiptVariantID domain.MediaVariantID
			if hasReceipt {
				if authoritative.Context.Library.Current != nil {
					return nil, persistence.ErrPublicationAdmissionConflict
				}
				scopedContext, scopedVariantID, scopeErr := scopeFirstPublicationSnapshotToMatchingReceipt(authoritative.Context, receiptValue)
				if scopeErr != nil {
					return nil, scopeErr
				}
				authoritative.Context = scopedContext
				transactionReceiptVariantID = scopedVariantID
			}
			if authoritative.Context.ArtworkEditionMBID != preparedReleaseMBID {
				if currentAlbum {
					return nil, changed("edition_changed", "edition changed")
				}
				return nil, fmt.Errorf("exact MusicBrainz release changed after artwork preparation: %w", persistence.ErrPublicationAdmissionConflict)
			}
			if preparedAlbum != nil && !sameAlbumCoverSelection(authoritative.Context.EffectiveCover, preparedAlbum.cover) {
				return nil, changed("cover_choice_changed", "cover choice changed")
			}
			if !sameInitialLyricsAuthority(authoritative.Context, frozen.InitialLyrics) {
				return nil, changed("lyrics_authority_changed", "initial lyrics authority changed")
			}
			transactionSettings, err := settings.ParsePublicationPlanningValues(authoritative.Settings)
			if err != nil {
				return nil, fmt.Errorf("parse transaction publication settings: %w", err)
			}
			var installation *persistence.ToolInstallation
			for i := range authoritative.Installations {
				if authoritative.Installations[i].ID.String() == transactionSettings.ActiveFFmpegInstallation {
					installation = &authoritative.Installations[i]
					break
				}
			}
			transactionTools, err := selectedFFmpegPairFromInstallation(installation, service.platform)
			if err != nil {
				if currentAlbum && transactionSettings.ActiveFFmpegInstallation != runtimeSettings.ActiveFFmpegInstallation {
					return nil, changed("active_tools_changed", "active publication tools changed")
				}
				return nil, persistence.ErrPublicationAdmissionConflict
			}
			choice := sourceChoice
			if currentAlbum {
				freshChoice, selectErr := currentAutomaticAlbumSourceChoice(authoritative.Context, publication.AudioPublicationFormat(transactionSettings.PublicationFormat), album, positionID)
				if selectErr != nil {
					return nil, selectErr
				}
				if freshChoice != *choice {
					return nil, changed("source_selection_changed", "selected source changed")
				}
				choice = &freshChoice
			} else if automatic {
				freshChoice, selectErr := firstPublicationAutomaticChoice(authoritative.Context, publication.AudioPublicationFormat(transactionSettings.PublicationFormat), album, positionID)
				if selectErr != nil || choice == nil || freshChoice != *choice {
					return nil, fmt.Errorf("selected source changed: %w", inputChanged)
				}
				choice = &freshChoice
			}
			var transactionPreview FirstPublicationPreview
			if hasReceipt {
				transactionPreview, err = buildFirstPublicationPreviewFromMatchingReceipt(authoritative.Context, transactionSettings, transactionTools, releaseID, positionID, choice)
			} else {
				transactionPreview, err = buildFirstPublicationPreviewSelected(authoritative.Context, transactionSettings, transactionTools, releaseID, positionID, choice)
			}
			if currentAlbum && err != nil {
				return nil, fmt.Errorf("replan first publication: %w", err)
			}
			if currentAlbum && !reflect.DeepEqual(transactionTools, actual.Tools) {
				return nil, changed("tool_selection_changed", "publication tool selections changed")
			}
			if currentAlbum && len(transactionPreview.Blockers) != 0 {
				return nil, changed("preview_became_blocked", "current publication preview became blocked")
			}
			if err != nil || len(transactionPreview.Blockers) != 0 ||
				transactionPreview.SelectedSource == nil || transactionPreview.Transform == nil || !reflect.DeepEqual(transactionTools, actual.Tools) {
				return nil, persistence.ErrPublicationAdmissionConflict
			}
			var transactionSource *persistence.FirstPublicationSource
			for i := range authoritative.Context.Sources {
				candidate := &authoritative.Context.Sources[i]
				if candidate.Selection.LocationID == transactionPreview.SelectedSource.LocationID && candidate.Selection.MediaVariantID == transactionPreview.SelectedSource.MediaVariantID && candidate.Quality.StreamIndex == transactionPreview.SelectedSource.StreamIndex {
					transactionSource = candidate
					break
				}
			}
			if transactionSource == nil {
				return nil, persistence.ErrPublicationAdmissionConflict
			}
			if currentAlbum {
				lyrics, lookup, ready, err := currentAutomaticAlbumLyrics(authoritative.Context, transactionSource, transactionSettings.LRCLIBEnabled, transactionSettings.LyricsMode)
				if err != nil {
					return nil, err
				}
				if lookup != nil && persistence.PublicationLyricsKey(*lookup, transactionSettings.LyricsMode) == currentLyricsKey {
					// Reprove the exact query for the result or exhausted budget.
					lyrics, ready = preparedAlbum.position.Lyrics, true
				}
				if !ready {
					return nil, errAutomaticAlbumCurrentPrerequisites
				}
				const message = "current cover, lyrics, or source association changed"
				switch {
				case transactionSource.AssociationID != selected.AssociationID:
					return nil, changed("source_association_changed", message)
				case lyrics != preparedAlbum.position.Lyrics:
					return nil, changed("lyrics_receipt_changed", message)
				case !sameCurrentAutomaticAlbumCover(snapshot.EffectiveCoverInput, authoritative.Context.EffectiveCoverInput):
					return nil, changed("cover_receipt_changed", message)
				}
			}
			if hasReceipt && transactionSource.AssociationID != receiptValue.TrackSourceID {
				return nil, persistence.ErrPublicationAdmissionConflict
			}
			transactionManifest, err := finalizeFirstPublicationNamespace(ctx, authoritative.Context, transactionSettings.OutputDirectory, transactionSettings.PublicationPathTemplate, &transactionPreview)
			if err != nil && currentAlbum && ctx.Err() == nil {
				return nil, ErrAutomaticAlbumNamespaceUnavailable
			}
			if err == nil && currentAlbum {
				namespace, namespaceErr := currentFirstPublicationNamespace(authoritative.Context, transactionSettings, transactionPreview)
				switch {
				case namespaceErr != nil:
					return nil, changed("path_witness_unavailable", "current first publication namespace witness changed")
				case namespace.OutputRoot != currentNamespace.OutputRoot:
					return nil, changed("output_root_changed", "current first publication namespace witness changed")
				case !reflect.DeepEqual(namespace.Rendered, currentNamespace.Rendered):
					return nil, changed("path_witness_changed", "current first publication namespace witness changed")
				}
			}
			if err == nil && hasReceipt {
				err = foldFirstPublicationReceiptDigest(&transactionPreview, receiptValue, transactionReceiptVariantID)
			}
			if err != nil || (!currentAlbum && transactionPreview.ContextDigest != previewDigest) ||
				(currentAlbum && transactionSettings.OutputDirectory != runtimeSettings.OutputDirectory) {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if currentAlbum && err != nil {
					return nil, automaticAlbumInputChange{cause: fmt.Errorf("first publication namespace changed: %w", inputChanged), reason: "output_root_changed"}
				}
				return nil, changed("output_root_changed", "first publication namespace changed")
			}
			if !reflect.DeepEqual(transactionPreview.DesiredTags.Tags, frozen.DesiredTags) {
				return nil, changed("tags_changed", "first publication tags or source changed")
			}
			if transactionPreview.SelectedSource.RootID != actual.Source.RootID || transactionPreview.SelectedSource.LocationID != actual.Source.LocationID ||
				transactionPreview.SelectedSource.MediaVariantID != actual.Source.MediaVariantID ||
				transactionPreview.SelectedSource.StreamIndex != transactionSource.Quality.StreamIndex {
				return nil, changed("source_witness_changed", "first publication tags or source changed")
			}
			var actualFrozen persistence.PublicationInputs
			if err := json.Unmarshal(actual.FrozenInputs, &actualFrozen); err != nil {
				return nil, persistence.ErrPublicationAdmissionConflict
			}
			expectedFrozen := persistence.PublicationInputs{
				Version: persistence.PublicationInputsVersion, QualityPolicyVersion: publication.QualityPolicyVersion,
				IntentKind: "audio", SourceAuthorityMode: frozen.SourceAuthorityMode, Format: publication.AudioPublicationFormat(transactionSettings.PublicationFormat),
				Audio: audioInputCopy(&transactionSource.Input), DesiredTags: cloneDesiredPublicationTags(transactionPreview.DesiredTags.Tags),
				InitialLyrics: initialLyricsAuthorityInput(authoritative.Context), Tools: append([]persistence.SourceAnalysisToolSelection(nil), transactionTools...),
			}
			if !reflect.DeepEqual(actualFrozen, expectedFrozen) {
				return nil, changed("frozen_inputs_changed", "first publication selected inputs changed")
			}
			return transactionManifest, nil
		},
	}
	if album == nil {
		first.ConfirmedOutputRoot = filepath.Clean(runtimeSettings.OutputDirectory)
	}
	if hasReceipt {
		first.Receipt = &receiptValue
	}
	if album != nil {
		first.AutomaticAlbumPosition = preparedAlbum.position
		if currentAlbum {
			first.AutomaticAlbumPosition.Namespace = currentNamespace
		}
		albumRepository, ok := service.repository.(interface {
			AdmitAutomaticAlbumFirstPublication(context.Context, persistence.FirstPublicationAdmission, persistence.RiverInserter) (uuid.UUID, error)
		})
		if !ok {
			return uuid.Nil, errors.New("automatic album admission is unavailable")
		}
		// New names in the same directory compete for one sibling-set
		// revision. Take the admission snapshot after the previous reservation,
		// not before it. Other directories and audio preparation stay parallel.
		if currentAlbum && service.coordinator != nil {
			keys := automaticNamespaceResources(expectedEpoch, currentNamespace, snapshot.NamespaceClaims)
			release, err := service.coordinator.Acquire(ctx, keys)
			if err != nil {
				return uuid.Nil, err
			}
			defer release()
		}
		return albumRepository.AdmitAutomaticAlbumFirstPublication(ctx, first, service.river)
	}
	if automatic {
		automaticRepository, ok := service.repository.(interface {
			AdmitDefaultFirstPublicationFromPreview(context.Context, persistence.FirstPublicationAdmission, persistence.RiverInserter) (uuid.UUID, error)
		})
		if !ok {
			return uuid.Nil, errors.New("automatic first publication admission is unavailable")
		}
		return automaticRepository.AdmitDefaultFirstPublicationFromPreview(ctx, first, service.river)
	}
	return repository.AdmitFirstPublicationFromPreview(ctx, first, service.river)
}

func automaticNamespaceResources(
	epoch uuid.UUID,
	namespace *persistence.CurrentFirstPublicationNamespace,
	claims []persistence.PublicationNamespaceClaim,
) []publication.ResourceLock {
	// This is only a scheduling hint. Native aliases and changes after this
	// read are still handled by native resolution and the database fence.
	established := make(map[string]bool, len(claims))
	for _, claim := range claims {
		if !claim.Abandoned {
			established[claim.RelativePath] = true
		}
	}
	var keys []publication.ResourceLock
	for _, node := range namespace.Rendered {
		if node.NodeKind == "directory" && established[node.RelativePath] {
			continue
		}
		keys = append(keys, publication.ResourceLock{
			Key: "first-parent:" + epoch.String() + ":" + path.Dir(node.RelativePath), Mode: publication.Exclusive,
		})
	}
	return keys
}

func initialLyricsAuthorityInput(snapshot *persistence.LibraryFirstPublicationContext) *persistence.PublicationInitialLyricsInput {
	if snapshot == nil {
		return nil
	}
	input := &persistence.PublicationInitialLyricsInput{ExpectedMetadataRevision: snapshot.Metadata.Position.Revision}
	if desired, exists := snapshot.Metadata.Position.Envelope.Desired["synced_lyrics"]; exists {
		copy := desired
		input.Desired = &copy
	}
	return input
}

func sameInitialLyricsAuthority(snapshot *persistence.LibraryFirstPublicationContext, expected *persistence.PublicationInitialLyricsInput) bool {
	return snapshot != nil && expected != nil && reflect.DeepEqual(initialLyricsAuthorityInput(snapshot), expected)
}

func validFirstPublicationPreviewDigest(digest string) bool {
	if len(digest) != 64 {
		return false
	}
	for _, char := range digest {
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') && (char < 'A' || char > 'F') {
			return false
		}
	}
	return true
}

func audioInputCopy(input *persistence.PublicationAudioInput) *persistence.PublicationAudioInput {
	if input == nil {
		return nil
	}
	copy := *input
	if input.AnalysedMetadata != nil {
		metadata := *input.AnalysedMetadata
		if input.AnalysedMetadata.DurationSeconds != nil {
			duration := *input.AnalysedMetadata.DurationSeconds
			metadata.DurationSeconds = &duration
		}
		if input.AnalysedMetadata.Tags != nil {
			metadata.Tags = cloneDesiredPublicationTags(input.AnalysedMetadata.Tags)
		}
		copy.AnalysedMetadata = &metadata
	}
	return &copy
}

func cloneDesiredPublicationTags(tags map[string][]string) map[string][]string {
	clone := make(map[string][]string, len(tags))
	for name, values := range tags {
		clone[name] = make([]string, len(values))
		copy(clone[name], values)
	}
	return clone
}
