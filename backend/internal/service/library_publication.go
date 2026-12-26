package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

var (
	ErrLibraryPublicationConflict    = errors.New("library publication state conflicts with the request")
	ErrLibraryPublicationUnavailable = errors.New("manual lyrics publication is unavailable for the current publication")
)

type libraryPublicationRepository interface {
	ReadLibraryPublicationContext(context.Context, uuid.UUID, uuid.UUID) (*persistence.LibraryPublicationContext, error)
	GetInstallation(context.Context, uuid.UUID) (*persistence.ToolInstallation, error)
	AdmitLyricsRewrite(context.Context, persistence.LyricsAdmission, persistence.RiverInserter) (uuid.UUID, error)
}

type libraryPublicationSettings interface {
	ReadRuntimeSettings(context.Context) (settings.RuntimeSettings, error)
}

// LibraryPublicationManualLyrics contains only the desired manual value and
// its receipt status. It intentionally does not expose publication internals.
type LibraryPublicationManualLyrics struct {
	State   string `json:"state"`
	Value   string `json:"value,omitempty"`
	Pending bool   `json:"pending"`
}

// LibraryPublicationManualLyricsReceipt exposes bounded confirmation facts,
// independently of whether manual lyrics remain saved as desired metadata.
type LibraryPublicationManualLyricsReceipt struct {
	Epoch               uuid.UUID `json:"epoch"`
	DesiredRevision     int64     `json:"desired_revision"`
	ConfirmedGeneration uuid.UUID `json:"confirmed_generation"`
	PublishedGeneration uuid.UUID `json:"published_generation"`
	DesiredState        string    `json:"desired_state"`
	DesiredSHA256       *string   `json:"desired_sha256,omitempty"`
	WarningCode         *string   `json:"warning_code,omitempty"`
	RecordedAt          time.Time `json:"recorded_at"`
}

// LibraryPublicationInitialLyrics is the bounded status of optional lyrics
// resolved for the current publication generation.
type LibraryPublicationInitialLyrics struct {
	Source                string `json:"source"`
	Outcome               string `json:"outcome"`
	ResolutionWarningCode string `json:"resolution_warning_code,omitempty"`
	OutcomeWarningCode    string `json:"outcome_warning_code,omitempty"`
}

// LibraryPublicationView is a bounded read projection for a library position.
type LibraryPublicationView struct {
	ReleaseID                   uuid.UUID                                `json:"release_id"`
	PositionID                  uuid.UUID                                `json:"position_id"`
	ActiveEpoch                 uuid.UUID                                `json:"active_epoch"`
	MetadataRevision            int64                                    `json:"metadata_revision"`
	CurrentGeneration           *uuid.UUID                               `json:"current_generation,omitempty"`
	CurrentEpoch                *uuid.UUID                               `json:"current_epoch,omitempty"`
	CurrentPath                 string                                   `json:"current_path,omitempty"`
	CurrentOwnership            *persistence.PublicationFileIdentity     `json:"current_ownership,omitempty"`
	CurrentAudio                *persistence.PersistedAudioFacts         `json:"current_audio,omitempty"`
	CurrentMetadata             *persistence.PublicationCommitMetadata   `json:"current_metadata,omitempty"`
	CurrentAssets               *persistence.PublicationAssetOutcomes    `json:"current_assets,omitempty"`
	CurrentInitialLyrics        *LibraryPublicationInitialLyrics         `json:"initial_lyrics,omitempty"`
	CurrentCoverEmbedding       *LibraryPublicationCoverEmbedding        `json:"cover_embedding,omitempty"`
	CurrentQualityPolicyVersion *int                                     `json:"current_quality_policy_version,omitempty"`
	CurrentValidatedAt          *time.Time                               `json:"current_validated_at,omitempty"`
	ActiveAttempt               *persistence.LibraryPublicationOperation `json:"active_attempt,omitempty"`
	ActiveAttemptCandidate      *uuid.UUID                               `json:"active_attempt_candidate,omitempty"`
	ActiveAttemptPhase          *string                                  `json:"active_attempt_phase,omitempty"`
	ManualLyrics                *LibraryPublicationManualLyrics          `json:"manual_lyrics,omitempty"`
	ManualLyricsReceipt         *LibraryPublicationManualLyricsReceipt   `json:"manual_lyrics_receipt,omitempty"`
	CanApplyManualLyrics        bool                                     `json:"can_apply_manual_lyrics"`
	CanRetryLyrics              bool                                     `json:"can_retry_lyrics"`
	SourceCleanupWarnings       []LibraryPublicationSourceCleanupWarning `json:"source_cleanup_warnings,omitempty"`
}

// LibraryPublicationCoverEmbedding exposes only the current cover outcome and
// its bounded warning code, never the frozen receipt or image data.
type LibraryPublicationCoverEmbedding struct {
	Outcome     string `json:"outcome"`
	WarningCode string `json:"warning_code,omitempty"`
}

type LibraryPublicationSourceCleanupWarning struct {
	OriginalOperationID    uuid.UUID  `json:"original_operation_id"`
	SafeError              string     `json:"safe_error"`
	CanRetry               bool       `json:"can_retry"`
	ActiveRetryOperationID *uuid.UUID `json:"active_retry_operation_id,omitempty"`
}

type LibraryPublicationLyricsRequest struct {
	ExpectedEpoch            uuid.UUID
	ExpectedGeneration       uuid.UUID
	ExpectedMetadataRevision int64
}

type LibraryPublications struct {
	repository  libraryPublicationRepository
	settings    libraryPublicationSettings
	river       persistence.RiverInserter
	platform    tools.Platform
	coordinator *publication.Coordinator
	commands    PublicationCommandRunner
	lyrics      *PublicationLyricsResolver
	// artwork is the narrow primary-service boundary for first-publication
	// artwork preparation.
	artwork          publicationArtworkPreparer
	coverDerivatives *PublicationCoverDerivatives
	resolveNamespace func(context.Context, *persistence.LibraryFirstPublicationContext, string, string, *FirstPublicationPreview) ([]persistence.PublicationNamespaceNode, error)
}

func (service *LibraryPublications) WithPublicationCoverDerivatives(derivatives *PublicationCoverDerivatives) *LibraryPublications {
	service.coverDerivatives = derivatives
	return service
}

func (service *LibraryPublications) WithPublicationCoordinator(coordinator *publication.Coordinator) *LibraryPublications {
	service.coordinator = coordinator
	return service
}

func (service *LibraryPublications) WithPublicationCommands(commands PublicationCommandRunner) *LibraryPublications {
	service.commands = commands
	return service
}

func (service *LibraryPublications) WithLyricsResolver(resolver *PublicationLyricsResolver) *LibraryPublications {
	service.lyrics = resolver
	return service
}

func NewLibraryPublications(repository *persistence.SetupManagerRepository, runtime *settings.Registry, client persistence.RiverInserter, platform tools.Platform) *LibraryPublications {
	service := newLibraryPublications(repository, runtime, client, platform)
	service.resolveNamespace = finalizeFirstPublicationNamespace
	return service
}

func newLibraryPublications(repository libraryPublicationRepository, runtime libraryPublicationSettings, client persistence.RiverInserter, platform tools.Platform) *LibraryPublications {
	return &LibraryPublications{repository: repository, settings: runtime, river: client, platform: platform}
}

func (service *LibraryPublications) Read(ctx context.Context, releaseID, positionID uuid.UUID) (LibraryPublicationView, error) {
	if service == nil || service.repository == nil {
		return LibraryPublicationView{}, errors.New("read library publication: repository is unavailable")
	}
	if releaseID == uuid.Nil || positionID == uuid.Nil {
		return LibraryPublicationView{}, fmt.Errorf("read library publication: %w", ErrLibraryPublicationConflict)
	}
	projection, err := service.repository.ReadLibraryPublicationContext(ctx, releaseID, positionID)
	if err != nil {
		return LibraryPublicationView{}, fmt.Errorf("read library publication: %w", err)
	}
	view, _, _ := libraryPublicationView(projection)
	_, retryErr := service.lyricsRetryInputs(ctx, projection)
	view.CanRetryLyrics = retryErr == nil
	for _, warning := range projection.SourceCleanupWarnings {
		view.SourceCleanupWarnings = append(view.SourceCleanupWarnings, LibraryPublicationSourceCleanupWarning{OriginalOperationID: warning.OriginalOperationID, SafeError: warning.SafeError, CanRetry: warning.CanRetry, ActiveRetryOperationID: warning.ActiveRetryOperationID})
	}
	return view, nil
}

func (service *LibraryPublications) ApplyManualLyrics(ctx context.Context, releaseID, positionID uuid.UUID, request LibraryPublicationLyricsRequest) (uuid.UUID, error) {
	projection, err := service.lyricsContext(ctx, releaseID, positionID, request)
	if err != nil {
		return uuid.Nil, err
	}
	view, _, eligible := libraryPublicationView(projection)
	if !eligible || !projection.ManualLyrics.Pending {
		return uuid.Nil, ErrLibraryPublicationConflict
	}
	if !view.CanApplyManualLyrics {
		return uuid.Nil, ErrLibraryPublicationUnavailable
	}
	selections, err := service.selectedFFmpegPair(ctx)
	if err != nil {
		return uuid.Nil, fmt.Errorf("select managed publication tools: %w", err)
	}
	inputs := lyricsRewriteInputs(projection, selections)
	inputs.ManualLyrics = &persistence.PublicationManualLyricsInput{
		ExpectedMetadataRevision:   projection.Metadata.Revision,
		ConfirmedCurrentGeneration: projection.Current.Record.Generation,
		State:                      view.ManualLyrics.State, Value: view.ManualLyrics.Value,
	}
	if err := inputs.Validate(); err != nil {
		return uuid.Nil, fmt.Errorf("build manual lyrics publication inputs: %w", err)
	}
	return service.admitLyrics(ctx, projection, inputs)
}

func (service *LibraryPublications) RetryLyrics(ctx context.Context, releaseID, positionID uuid.UUID, request LibraryPublicationLyricsRequest) (uuid.UUID, error) {
	projection, err := service.lyricsContext(ctx, releaseID, positionID, request)
	if err != nil {
		return uuid.Nil, err
	}
	inputs, err := service.lyricsRetryInputs(ctx, projection)
	if err != nil {
		return uuid.Nil, err
	}
	return service.admitLyrics(ctx, projection, inputs)
}

func (service *LibraryPublications) lyricsContext(ctx context.Context, releaseID, positionID uuid.UUID, request LibraryPublicationLyricsRequest) (*persistence.LibraryPublicationContext, error) {
	if service == nil || service.repository == nil || service.settings == nil || service.river == nil {
		return nil, errors.New("lyrics publication dependencies are unavailable")
	}
	if releaseID == uuid.Nil || positionID == uuid.Nil || request.ExpectedEpoch == uuid.Nil || request.ExpectedGeneration == uuid.Nil || request.ExpectedMetadataRevision < 0 {
		return nil, ErrLibraryPublicationConflict
	}
	projection, err := service.repository.ReadLibraryPublicationContext(ctx, releaseID, positionID)
	if err != nil {
		return nil, fmt.Errorf("read library publication for lyrics: %w", err)
	}
	if projection == nil || projection.ReleaseID != releaseID || projection.PositionID != positionID ||
		projection.ActiveEpoch != request.ExpectedEpoch || projection.Metadata.Revision != request.ExpectedMetadataRevision ||
		projection.Current == nil || projection.Current.Record.Generation != request.ExpectedGeneration ||
		projection.Current.Record.Epoch != request.ExpectedEpoch || projection.ActiveAttempt != nil {
		return nil, ErrLibraryPublicationConflict
	}
	return projection, nil
}

// GET and POST use the same CURRENT-only eligibility rules. The assets worker
// reads the actual file and measures duration after admission.
func (service *LibraryPublications) lyricsRetryInputs(ctx context.Context, projection *persistence.LibraryPublicationContext) (persistence.PublicationInputs, error) {
	var zero persistence.PublicationInputs
	current := projection.Current
	if current == nil || projection.ActiveAttempt != nil || projection.ActiveEpoch == uuid.Nil ||
		current.Record.Epoch != projection.ActiveEpoch || current.Record.QualityPolicyVersion != publication.QualityPolicyVersion ||
		len(projection.NamespaceManifest) == 0 || service.river == nil || service.settings == nil {
		return zero, ErrLibraryPublicationConflict
	}
	var desired *librarymetadata.FieldValue
	if field, ok := projection.Metadata.Envelope.Desired["synced_lyrics"]; ok {
		desired = &field
	}
	receipt := projection.ManualLyrics.Receipt
	if protectedLyrics(desired) || receipt != nil && receipt.Epoch == current.Record.Epoch && receipt.PublishedGeneration == current.Record.Generation {
		return zero, ErrLibraryPublicationConflict
	}
	identity := current.Ownership.Identity
	key, eligible := current.LyricsRetryKey()
	if !eligible || identity.SizeBytes == nil || identity.MTime == nil || identity.SHA256 == "" {
		return zero, ErrLibraryPublicationConflict
	}
	if _, err := publication.PlanAudioTransform(publication.AudioFormatSource, current.Audio.Facts.AudioSourceFacts()); err != nil {
		return zero, ErrLibraryPublicationConflict
	}
	runtime, err := service.settings.ReadRuntimeSettings(ctx)
	if err != nil {
		return zero, err
	}
	if !runtime.LRCLIBEnabled || !filepath.IsAbs(runtime.OutputDirectory) || filepath.Clean(runtime.OutputDirectory) != runtime.OutputDirectory {
		return zero, ErrLibraryPublicationConflict
	}
	selections, err := service.selectedFFmpegPairForSettings(ctx, runtime)
	if err != nil {
		return zero, err
	}
	inputs := lyricsRewriteInputs(projection, selections)
	inputs.AutomaticLyricsRetry = &persistence.PublicationAutomaticLyricsRetryInput{
		CurrentLookupKey:           key,
		ExpectedMetadataRevision:   projection.Metadata.Revision,
		ConfirmedCurrentGeneration: current.Record.Generation,
		Desired:                    desired,
		CurrentAssets:              current.Assets.Clone(),
	}
	if err := inputs.Validate(); err != nil {
		return zero, ErrLibraryPublicationConflict
	}
	return inputs, nil
}

func (service *LibraryPublications) admitLyrics(ctx context.Context, projection *persistence.LibraryPublicationContext, inputs persistence.PublicationInputs) (uuid.UUID, error) {
	frozen, err := json.Marshal(inputs)
	if err != nil {
		return uuid.Nil, fmt.Errorf("encode lyrics publication inputs: %w", err)
	}
	current := projection.Current
	generation := current.Record.Generation
	manifest := make([]persistence.PublicationNamespaceNode, 0, len(projection.NamespaceManifest))
	for _, node := range projection.NamespaceManifest {
		manifest = append(manifest, persistence.PublicationNamespaceNode{
			CanonicalKey:   node.Claim.CanonicalKey,
			RelativePath:   node.Claim.RelativePath,
			NodeKind:       node.Claim.NodeKind,
			DirectoryScope: optionalString(node.Claim.DirectoryScopeKey),
		})
	}
	operationID, err := service.repository.AdmitLyricsRewrite(ctx, persistence.LyricsAdmission{
		PublicationAdmission: persistence.PublicationAdmission{
			PositionID: projection.PositionID, ExpectedReleaseID: projection.ReleaseID,
			ExpectedEpoch: projection.ActiveEpoch, ExpectedGeneration: &generation,
			CandidateGeneration: uuid.New(), IntentKind: "rewrite", ToolsReadRequired: true,
			Tools: inputs.Tools, FrozenInputs: frozen, NamespaceManifest: manifest,
		},
		ExpectedMetadataRevision: projection.Metadata.Revision,
	}, service.river)
	if err != nil {
		if errors.Is(err, persistence.ErrPublicationAdmissionConflict) {
			return uuid.Nil, fmt.Errorf("admit lyrics rewrite: %w", ErrLibraryPublicationConflict)
		}
		return uuid.Nil, fmt.Errorf("admit lyrics rewrite: %w", err)
	}
	return operationID, nil
}

func libraryPublicationView(projection *persistence.LibraryPublicationContext) (LibraryPublicationView, librarymetadata.FieldValue, bool) {
	if projection == nil {
		return LibraryPublicationView{}, librarymetadata.FieldValue{}, false
	}
	view := LibraryPublicationView{
		ReleaseID: projection.ReleaseID, PositionID: projection.PositionID,
		ActiveEpoch: projection.ActiveEpoch, MetadataRevision: projection.Metadata.Revision,
	}
	field, hasField := projection.Metadata.Envelope.Desired["synced_lyrics"]
	if projection.Current != nil {
		current := projection.Current
		generation, epoch := current.Record.Generation, current.Record.Epoch
		view.CurrentGeneration, view.CurrentEpoch = &generation, &epoch
		view.CurrentPath = current.Record.RelativePath
		identity := current.Ownership.Identity
		view.CurrentOwnership = &identity
		facts := current.Audio.Facts
		view.CurrentAudio = &facts
		metadata := persistence.PublicationCommitMetadata{Version: current.Metadata.Version, Tags: make(map[string][]string, len(current.Metadata.Tags))}
		for key, values := range current.Metadata.Tags {
			if values == nil {
				metadata.Tags[key] = nil
				continue
			}
			metadata.Tags[key] = make([]string, len(values))
			copy(metadata.Tags[key], values)
		}
		view.CurrentMetadata = &metadata
		assets := current.Assets.Clone()
		view.CurrentAssets = &assets
		if initialLyrics := current.InitialLyrics; initialLyrics != nil && initialLyrics.Generation == current.Record.Generation {
			view.CurrentInitialLyrics = &LibraryPublicationInitialLyrics{
				Source: initialLyrics.Source, Outcome: initialLyrics.Outcome,
				ResolutionWarningCode: initialLyrics.ResolutionWarningCode,
				OutcomeWarningCode:    initialLyrics.OutcomeWarningCode,
			}
		}
		if embedding := current.CoverEmbedding; embedding != nil && embedding.Generation == current.Record.Generation {
			view.CurrentCoverEmbedding = &LibraryPublicationCoverEmbedding{Outcome: embedding.Outcome, WarningCode: embedding.WarningCode}
		}
		qualityPolicyVersion, validatedAt := current.Record.QualityPolicyVersion, current.Record.ValidatedAt
		view.CurrentQualityPolicyVersion = &qualityPolicyVersion
		view.CurrentValidatedAt = &validatedAt
	}
	if projection.ActiveAttempt != nil {
		attempt := *projection.ActiveAttempt
		view.ActiveAttempt = &attempt
	}
	if projection.AttemptCandidate != nil {
		candidate := *projection.AttemptCandidate
		view.ActiveAttemptCandidate = &candidate
	}
	if projection.AttemptPhase != nil {
		phase := *projection.AttemptPhase
		view.ActiveAttemptPhase = &phase
	}
	if receipt := projection.ManualLyrics.Receipt; receipt != nil {
		view.ManualLyricsReceipt = &LibraryPublicationManualLyricsReceipt{
			Epoch: receipt.Epoch, DesiredRevision: receipt.DesiredRevision,
			ConfirmedGeneration: receipt.ConfirmedGeneration, PublishedGeneration: receipt.PublishedGeneration,
			DesiredState: string(receipt.DesiredState), DesiredSHA256: clonePublicationString(receipt.DesiredSHA256),
			WarningCode: clonePublicationString(receipt.WarningCode), RecordedAt: receipt.RecordedAt,
		}
	}
	if hasField && isManualLyricsField(field) {
		value, state, err := desiredManualLyrics(field)
		if err == nil {
			view.ManualLyrics = &LibraryPublicationManualLyrics{State: state, Value: value, Pending: projection.ManualLyrics.Pending}
		}
	}
	view.CanApplyManualLyrics = hasField && view.ManualLyrics != nil && view.CurrentGeneration != nil &&
		projection.ActiveAttempt == nil && projection.ManualLyrics.Pending &&
		projection.ActiveEpoch == projection.Current.Record.Epoch && manualLyricsCurrentSupported(projection.Current)
	return view, field, view.ManualLyrics != nil
}

func clonePublicationString(value *string) *string {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func isManualLyricsField(field librarymetadata.FieldValue) bool {
	return field.Authority == librarymetadata.AuthorityManual && field.Provenance.Kind == librarymetadata.ProvenanceManual &&
		(field.State == librarymetadata.StateValue || field.State == librarymetadata.StateExplicitEmpty)
}

func desiredManualLyrics(field librarymetadata.FieldValue) (string, string, error) {
	if !isManualLyricsField(field) {
		return "", "", errors.New("synced_lyrics must be an explicit manual value or explicit empty")
	}
	if field.State == librarymetadata.StateExplicitEmpty {
		return "", "explicit_empty", nil
	}
	value, ok := field.Value.(string)
	if !ok || value == "" {
		return "", "", errors.New("synced_lyrics must be non-empty valid synced LRC")
	}
	validated, err := lrclib.ValidateSyncedLyrics(value)
	if err != nil || validated != value {
		return "", "", errors.New("synced_lyrics must be non-empty valid synced LRC")
	}
	return value, "value", nil
}

func manualLyricsCurrentSupported(current *persistence.LibraryPublicationCurrent) bool {
	if current == nil || current.Record.Generation == uuid.Nil || current.Record.Epoch == uuid.Nil ||
		current.Record.QualityPolicyVersion != publication.QualityPolicyVersion ||
		!manualLyricsAudioSupported(current.Audio.Facts) {
		return false
	}
	identity := current.Ownership.Identity
	if identity.SHA256 == "" || !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(identity.SHA256) {
		return false
	}
	if current.Audio.Facts.Container == publication.AudioContainerMKA && current.Assets.Cover.State != persistence.PublicationAssetAbsent {
		return false
	}
	return true
}

func manualLyricsAudioSupported(facts persistence.PersistedAudioFacts) bool {
	if !facts.SupportedSourceContainer {
		return false
	}
	switch {
	case facts.Container == publication.AudioContainerFLAC && facts.Codec == "flac":
		return true
	case facts.Container == publication.AudioContainerMKA:
		return facts.Codec == "mp3"
	default:
		return false
	}
}

func lyricsRewriteInputs(projection *persistence.LibraryPublicationContext, tools []persistence.SourceAnalysisToolSelection) persistence.PublicationInputs {
	current := projection.Current
	return persistence.PublicationInputs{
		Version:              persistence.PublicationInputsVersion,
		QualityPolicyVersion: publication.QualityPolicyVersion,
		IntentKind:           "rewrite",
		Rewrite: &persistence.PublicationRewriteInput{
			CurrentGeneration: current.Record.Generation,
			RelativePath:      current.Record.RelativePath,
			Ownership:         current.Ownership.Identity,
			AudioFacts:        current.Audio.Facts,
		},
		Format:      publication.AudioFormatSource,
		DesiredTags: persistence.TagsWithoutLyrics(current.Metadata.Tags),
		Tools:       append([]persistence.SourceAnalysisToolSelection(nil), tools...),
	}
}

func (service *LibraryPublications) selectedFFmpegPair(ctx context.Context) ([]persistence.SourceAnalysisToolSelection, error) {
	runtimeSettings, err := service.settings.ReadRuntimeSettings(ctx)
	if err != nil {
		return nil, fmt.Errorf("read active ffmpeg installation: %w", err)
	}
	return service.selectedFFmpegPairForSettings(ctx, runtimeSettings)
}

func (service *LibraryPublications) selectedFFmpegPairForSettings(ctx context.Context, runtimeSettings settings.RuntimeSettings) ([]persistence.SourceAnalysisToolSelection, error) {
	id, err := uuid.Parse(runtimeSettings.ActiveFFmpegInstallation)
	if err != nil || id == uuid.Nil {
		return nil, errors.New("active managed ffmpeg installation is unavailable")
	}
	installation, err := service.repository.GetInstallation(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("read active ffmpeg installation: %w", err)
	}
	if installation == nil || installation.ID != id {
		return nil, errors.New("active managed ffmpeg installation is not verified for this platform")
	}
	return selectedFFmpegPairFromInstallation(installation, service.platform)
}

func selectedFFmpegPairFromInstallation(installation *persistence.ToolInstallation, platform tools.Platform) ([]persistence.SourceAnalysisToolSelection, error) {
	if installation == nil || installation.PackageKind != string(tools.PackageFFmpeg) || installation.State != "ready" ||
		installation.VerifiedAt == nil || installation.PlatformGOOS != platform.GOOS || installation.PlatformGOARCH != platform.GOARCH || !platform.Supported() {
		return nil, errors.New("active managed ffmpeg installation is not verified for this platform")
	}
	var evidence map[string]string
	if err := json.Unmarshal(installation.ExecutableVerificationOutput, &evidence); err != nil {
		return nil, errors.New("active managed ffmpeg installation has invalid verified versions")
	}
	version := installation.Version
	if version == "" {
		return nil, errors.New("active managed ffmpeg installation has invalid version")
	}
	selections := make([]persistence.SourceAnalysisToolSelection, 0, 2)
	for _, executable := range []string{"ffmpeg", "ffprobe"} {
		banner, ok := tools.VerifiedExecutableVersion(evidence, tools.PackageFFmpeg, executable, installation.PlatformGOOS)
		if !ok {
			return nil, fmt.Errorf("active managed %s executable has no verified version", executable)
		}
		selections = append(selections, persistence.SourceAnalysisToolSelection{
			PackageKind: string(tools.PackageFFmpeg), InstallationID: installation.ID,
			RelativePath: filepath.ToSlash(installation.RelativePath), Executable: executable,
			Version: version, VersionBanner: banner,
		})
	}
	return selections, nil
}

func optionalString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
