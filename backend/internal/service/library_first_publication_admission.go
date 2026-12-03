package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"

	"github.com/google/uuid"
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

var ErrPublicationArtistDiscography = errors.New("complete release artist discography is unavailable")

// PublicationDiscographyPendingError reports that first publication is waiting
// for a durable provider operation that completes the primary artist's
// discography. The caller may retry the same admission after that operation
// settles; admission revalidates the preview digest and never resumes or admits
// automatically.
type PublicationDiscographyPendingError struct {
	OperationID uuid.UUID
	ArtistMBID  string
}

func (err *PublicationDiscographyPendingError) Error() string {
	return "first publication is waiting for the artist discography"
}

func (err *PublicationDiscographyPendingError) Unwrap() error {
	return ErrPublicationArtistDiscography
}

// PublicationAlbumDiscographyRequiredError tells the automatic album worker to
// hand the durable request to the dedicated discography provider worker. It is
// not an admission failure and must not settle the album request.
type PublicationAlbumDiscographyRequiredError struct {
	ApplyOperationID uuid.UUID
	ArtistMBID       string
}

func (err *PublicationAlbumDiscographyRequiredError) Error() string {
	return "automatic album publication is waiting for artist discography"
}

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

func automaticFirstSourceChoice(snapshot *persistence.LibraryFirstPublicationContext, format publication.AudioPublicationFormat) (FirstPublicationSourceChoice, error) {
	choice, _, err := automaticFirstSourceChoiceWithReason(snapshot, format)
	return choice, err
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
		candidate := publication.QualityCandidate{VariantUUID: source.Selection.MediaVariantID.String(), LocationUUID: source.Selection.LocationID.String(), StreamIndex: source.Quality.StreamIndex,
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
		if source.Selection.MediaVariantID.String() == selection.Candidate.VariantUUID && source.Selection.LocationID.String() == selection.Candidate.LocationUUID && source.Quality.StreamIndex == selection.Candidate.StreamIndex {
			return FirstPublicationSourceChoice{LocationID: source.Selection.LocationID, MediaVariantID: source.Selection.MediaVariantID, StreamIndex: source.Quality.StreamIndex}, "", nil
		}
	}
	return FirstPublicationSourceChoice{}, "", persistence.ErrPublicationAdmissionConflict
}

func (service *LibraryPublications) admitFirstWithReceipt(ctx context.Context, releaseID, positionID uuid.UUID, previewDigest string, expectedEpoch uuid.UUID, sourceChoice *FirstPublicationSourceChoice, receipt *persistence.MatchingReceiptPublicationSource, preparedAlbum *preparedAutomaticAlbum) (uuid.UUID, error) {
	var album *persistence.PublicationAutoAlbumRequest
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
	if snapshot == nil || snapshot.Library == nil || snapshot.Library.ActiveEpoch != expectedEpoch {
		return uuid.Nil, persistence.ErrPublicationAdmissionConflict
	}
	// Artwork is prepared before the snapshot used for planning and admission.
	// The primary service reports definitive absence as success; pending or
	// temporarily unavailable providers block instead of silently publishing
	// without a cover. The automatic album stage already prepared the release
	// once, before it began admitting positions; don't fetch from that loop.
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
	// Artwork binds provider state to the exact MusicBrainz release that existed
	// when preparation ran. Admission must reject a relink to a different
	// edition rather than publish a cover chosen for the old one.
	preparedReleaseMBID := snapshot.ArtworkEditionMBID
	if preparedAlbum != nil && preparedReleaseMBID != preparedAlbum.editionMBID {
		return uuid.Nil, persistence.ErrPublicationAlbumEditionChanged
	}
	if preparedAlbum != nil && !sameAlbumCoverSelection(snapshot.EffectiveCover, preparedAlbum.cover) {
		return uuid.Nil, ErrPublicationAlbumCoverChanged
	}
	if publicationCoverDerivativePending(snapshot.EffectiveCoverInput) {
		return uuid.Nil, ErrProviderArtworkPending
	}
	var receiptVariantID uuid.UUID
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
	automatic := sourceChoice == nil
	if automatic {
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
		return uuid.Nil, persistence.ErrPublicationAdmissionConflict
	}
	initialManifest, err := finalizeFirstPublicationNamespace(ctx, snapshot, runtimeSettings.OutputDirectory, runtimeSettings.PublicationPathTemplate, &preview)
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
	if hasReceipt && selected.AssociationID != receiptValue.TrackSourceID {
		return uuid.Nil, persistence.ErrPublicationAdmissionConflict
	}
	var discographyArtist string
	if service.artistDiscography != nil {
		discographyArtist, err = firstPublicationDiscographyArtist(snapshot)
		if err != nil {
			return uuid.Nil, err
		}
		if discographyArtist != "" {
			if album != nil {
				if err := service.prepareAutomaticAlbumDiscography(ctx, album.ApplyOperationID, discographyArtist); err != nil {
					return uuid.Nil, err
				}
			} else if err := service.startManualDiscography(ctx, discographyArtist); err != nil {
				return uuid.Nil, err
			}
		}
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
		DiscographyArtistMBID: discographyArtist, AutomaticAlbum: album,
		PrepareFirst: func(ctx context.Context, authoritative persistence.FirstPublicationAdmissionSnapshot, actual persistence.PublicationAdmission) ([]persistence.PublicationNamespaceNode, error) {
			if authoritative.Context == nil || authoritative.Context.Library == nil ||
				authoritative.Context.Library.ActiveEpoch != expectedEpoch ||
				actual.CandidateGeneration != candidateID || actual.ExpectedReleaseID != releaseID || actual.PositionID != positionID || actual.Source == nil {
				return nil, persistence.ErrPublicationAdmissionConflict
			}
			var transactionReceiptVariantID uuid.UUID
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
				if album != nil {
					return nil, persistence.ErrPublicationAlbumEditionChanged
				}
				return nil, fmt.Errorf("exact MusicBrainz release changed after artwork preparation: %w", persistence.ErrPublicationAdmissionConflict)
			}
			if preparedAlbum != nil && !sameAlbumCoverSelection(authoritative.Context.EffectiveCover, preparedAlbum.cover) {
				return nil, ErrPublicationAlbumCoverChanged
			}
			if service.artistDiscography != nil {
				freshArtist, err := firstPublicationDiscographyArtist(authoritative.Context)
				if err != nil || freshArtist != discographyArtist {
					return nil, persistence.ErrPublicationAdmissionConflict
				}
			}
			if !sameInitialLyricsAuthority(authoritative.Context, frozen.InitialLyrics) {
				return nil, persistence.ErrPublicationAdmissionConflict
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
				return nil, persistence.ErrPublicationAdmissionConflict
			}
			choice := sourceChoice
			if automatic {
				freshChoice, selectErr := firstPublicationAutomaticChoice(authoritative.Context, publication.AudioPublicationFormat(transactionSettings.PublicationFormat), album, positionID)
				if selectErr != nil || choice == nil || freshChoice != *choice {
					return nil, persistence.ErrPublicationAdmissionConflict
				}
				choice = &freshChoice
			}
			var transactionPreview FirstPublicationPreview
			if hasReceipt {
				transactionPreview, err = buildFirstPublicationPreviewFromMatchingReceipt(authoritative.Context, transactionSettings, transactionTools, releaseID, positionID, choice)
			} else {
				transactionPreview, err = buildFirstPublicationPreviewSelected(authoritative.Context, transactionSettings, transactionTools, releaseID, positionID, choice)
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
			if hasReceipt && transactionSource.AssociationID != receiptValue.TrackSourceID {
				return nil, persistence.ErrPublicationAdmissionConflict
			}
			transactionManifest, err := finalizeFirstPublicationNamespace(ctx, authoritative.Context, transactionSettings.OutputDirectory, transactionSettings.PublicationPathTemplate, &transactionPreview)
			if err == nil && hasReceipt {
				err = foldFirstPublicationReceiptDigest(&transactionPreview, receiptValue, transactionReceiptVariantID)
			}
			if err != nil || transactionPreview.ContextDigest != previewDigest {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				return nil, persistence.ErrPublicationAdmissionConflict
			}
			if !reflect.DeepEqual(transactionPreview.DesiredTags.Tags, frozen.DesiredTags) ||
				transactionPreview.SelectedSource.RootID != actual.Source.RootID || transactionPreview.SelectedSource.LocationID != actual.Source.LocationID ||
				transactionPreview.SelectedSource.MediaVariantID != actual.Source.MediaVariantID ||
				transactionPreview.SelectedSource.StreamIndex != transactionSource.Quality.StreamIndex {
				return nil, persistence.ErrPublicationAdmissionConflict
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
				return nil, persistence.ErrPublicationAdmissionConflict
			}
			return transactionManifest, nil
		},
	}
	if hasReceipt {
		first.Receipt = &receiptValue
	}
	if album != nil {
		first.AutomaticAlbumEditionMBID = preparedAlbum.editionMBID
		albumRepository, ok := service.repository.(interface {
			AdmitAutomaticAlbumFirstPublication(context.Context, persistence.FirstPublicationAdmission, persistence.RiverInserter) (uuid.UUID, error)
		})
		if !ok {
			return uuid.Nil, errors.New("automatic album admission is unavailable")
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

// startManualDiscography keeps the manual and receipt admission request free of
// provider I/O. A complete cache proceeds immediately; otherwise the exact
// artist is handed to the durable provider queue and the caller receives the
// pending operation identity.
func (service *LibraryPublications) startManualDiscography(ctx context.Context, artistMBID string) error {
	complete, err := service.artistDiscography.ArtistDiscographyComplete(ctx, artistMBID)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrPublicationArtistDiscography, err)
	}
	if complete {
		return nil
	}
	starter, ok := service.artistDiscography.(publicationArtistDiscographyStarter)
	if !ok {
		return fmt.Errorf("%w: background discography preparation is unavailable", ErrPublicationArtistDiscography)
	}
	operation, err := starter.StartArtistDiscographyOperation(ctx, artistMBID)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrPublicationArtistDiscography, err)
	}
	if operation == nil || operation.ID == uuid.Nil {
		return fmt.Errorf("%w: background discography preparation did not start", ErrPublicationArtistDiscography)
	}
	return &PublicationDiscographyPendingError{OperationID: operation.ID, ArtistMBID: artistMBID}
}

// prepareAutomaticAlbumDiscography hands automatic album discography to the
// provider worker. A complete cache resumes the album immediately.
func (service *LibraryPublications) prepareAutomaticAlbumDiscography(ctx context.Context, applyOperationID uuid.UUID, artistMBID string) error {
	complete, err := service.artistDiscography.ArtistDiscographyComplete(ctx, artistMBID)
	if err != nil {
		if errors.Is(err, ErrPublicationArtistDiscography) {
			return err
		}
		return fmt.Errorf("%w: %w", ErrPublicationArtistDiscography, err)
	}
	if !complete {
		return &PublicationAlbumDiscographyRequiredError{ApplyOperationID: applyOperationID, ArtistMBID: artistMBID}
	}
	return nil
}

func firstPublicationDiscographyArtist(snapshot *persistence.LibraryFirstPublicationContext) (string, error) {
	identity, _ := firstPublicationPrimaryArtistToken(snapshot, "ALBUM_PRIMARY_ARTIST_ID")
	if identity.Err != nil || !identity.Present && len(snapshot.ReleasePrimaryCredits) != 0 {
		return "", ErrPublicationArtistDiscography
	}
	mbid, _ := firstPublicationPrimaryArtistToken(snapshot, "ALBUM_PRIMARY_ARTIST_MBID")
	if mbid.Err != nil {
		return "", ErrPublicationArtistDiscography
	}
	return mbid.Value, nil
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
