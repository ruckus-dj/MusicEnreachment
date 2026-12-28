package persistence

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

const PublicationInputsVersion = 1
const PublicationAudioUpgradeInputsVersion = 2
const PublicationProviderTagInputsVersion = 3
const PublicationSourceRepublishInputsVersion = 4

// PublicationInputs is the versioned, immutable execution contract retained by
// a publication attempt. Intent-specific data is deliberately disjoint.
type PublicationInputs struct {
	MetadataSource       PublicationMetadataSource             `json:"metadata_source,omitzero"`
	Version              int                                   `json:"version"`
	QualityPolicyVersion int                                   `json:"quality_policy_version,omitempty"`
	IntentKind           string                                `json:"intent_kind"`
	SourceAuthorityMode  string                                `json:"source_authority_mode,omitempty"`
	Audio                *PublicationAudioInput                `json:"audio,omitempty"`
	Rewrite              *PublicationRewriteInput              `json:"rewrite,omitempty"`
	ManualLyrics         *PublicationManualLyricsInput         `json:"manual_lyrics,omitempty"`
	ManualCover          *PublicationManualCoverInput          `json:"manual_cover,omitempty"`
	AutomaticLyricsRetry *PublicationAutomaticLyricsRetryInput `json:"automatic_lyrics_retry,omitempty"`
	InitialLyrics        *PublicationInitialLyricsInput        `json:"initial_lyrics,omitempty"`
	AudioUpgrade         *PublicationAudioUpgradeInput         `json:"audio_upgrade,omitempty"`
	ProviderTags         *PublicationProviderTagInput          `json:"provider_tags,omitempty"`
	SourceRepublish      *PublicationSourceRepublishInput      `json:"source_republish,omitempty"`
	Format               publication.AudioPublicationFormat    `json:"format"`
	DesiredTags          map[string][]string                   `json:"desired_tags"`
	Tools                []SourceAnalysisToolSelection         `json:"tools"`
}

// PublicationManualCoverInput freezes release-cover authority for a cover-only
// rewrite. It carries no caller-selected position or source identity.
type PublicationManualCoverInput struct {
	ReleaseID          uuid.UUID `json:"release_id"`
	AuthorityRevision  int64     `json:"authority_revision"`
	SelectedGeneration uuid.UUID `json:"selected_generation"`
	AuthorityMode      string    `json:"authority_mode"`
}

// PublicationInitialLyricsInput freezes the position's synced-lyrics authority
// at initial-audio admission. It is evidence only, never permission to apply a
// saved manual value.
type PublicationInitialLyricsInput struct {
	ExpectedMetadataRevision int64                       `json:"expected_metadata_revision"`
	Desired                  *librarymetadata.FieldValue `json:"desired,omitempty"`
}

// PublicationManualLyricsInput freezes explicit manual lyrics admission. It is
// a metadata authority receipt, not an instruction that the current writer can
// execute.
type PublicationManualLyricsInput struct {
	ExpectedMetadataRevision   int64     `json:"expected_metadata_revision"`
	ConfirmedCurrentGeneration uuid.UUID `json:"confirmed_current_generation"`
	State                      string    `json:"state"`
	Value                      string    `json:"value,omitempty"`
}

// PublicationAutomaticLyricsRetryInput freezes only authority needed to
// perform an explicit exact lookup against the current publication. It never
// carries lyric text or original-source identity.
type PublicationAutomaticLyricsRetryInput struct {
	CurrentLookupKey           string                      `json:"current_lookup_key,omitempty"`
	ExpectedMetadataRevision   int64                       `json:"expected_metadata_revision"`
	ConfirmedCurrentGeneration uuid.UUID                   `json:"confirmed_current_generation"`
	Desired                    *librarymetadata.FieldValue `json:"desired,omitempty"`
	CurrentAssets              PublicationAssetOutcomes    `json:"current_assets"`
}

// PublicationAudioInput identifies the source file and verified audio result
// selected at admission. No codec classification is inferred from the path.
type PublicationAudioInput struct {
	ApprovedAssociationID *uuid.UUID                   `json:"approved_association_id,omitempty"`
	MatchingRecheckID     *uuid.UUID                   `json:"matching_recheck_id,omitempty"`
	WorkID                uuid.UUID                    `json:"work_id"`
	RootID                uuid.UUID                    `json:"root_id"`
	LocationID            uuid.UUID                    `json:"location_id"`
	MediaVariantID        domain.MediaVariantID        `json:"media_variant_id"`
	ProbeResultID         uuid.UUID                    `json:"probe_result_id"`
	ConfiguredRootPath    string                       `json:"configured_root_path"`
	InventoryRootPath     string                       `json:"inventory_root_path"`
	RelativePath          string                       `json:"relative_path"`
	SizeBytes             int64                        `json:"size_bytes"`
	MTime                 time.Time                    `json:"mtime"`
	AnalysisPolicyVersion int                          `json:"analysis_policy_version"`
	FFProbeVersion        string                       `json:"ffprobe_version"`
	AudioFacts            PersistedAudioFacts          `json:"audio_facts"`
	LyricsMatch           lrclib.Metadata              `json:"lyrics_match,omitzero"`
	AnalysedMetadata      *PublicationAnalysedMetadata `json:"analysed_metadata,omitempty"`
}

// PublicationAnalysedMetadata freezes the TagLib read and duration stored for
// the exact metadata result linked to the selected source association. A nil
// value means metadata was unknown; an empty Tags object means observed empty.
type PublicationAnalysedMetadata struct {
	Tags             map[string][]string `json:"tags"`
	DurationSeconds  *float64            `json:"duration_seconds,omitempty"`
	MetadataResultID uuid.UUID           `json:"metadata_result_id"`
	WinningResultID  uuid.UUID           `json:"winning_result_id"`
}

// PublicationRewriteInput pins an already-published current artifact. It does
// not retain or require original-source identity.
type PublicationRewriteInput struct {
	CurrentGeneration uuid.UUID               `json:"current_generation"`
	RelativePath      string                  `json:"relative_path"`
	Ownership         PublicationFileIdentity `json:"ownership"`
	AudioFacts        PersistedAudioFacts     `json:"audio_facts"`
}

// PublicationFileIdentity records factual ownership evidence for a published
// file. Measurements and digest are optional when unavailable.
type PublicationFileIdentity struct {
	SizeBytes *int64 `json:"size_bytes,omitempty"`
	MTime     *int64 `json:"mtime,omitempty"`
	SHA256    string `json:"sha256,omitempty"`
}

const PublicationCurrentOwnershipVersion = 1

type PublicationCurrentAudio struct {
	Version int                 `json:"version"`
	Facts   PersistedAudioFacts `json:"facts"`
}

type PublicationCurrentOwnership struct {
	Version  int                     `json:"version"`
	Identity PublicationFileIdentity `json:"identity"`
}

// PersistedAudioFacts is the stable JSON representation of verified stream
// facts; publication.AudioSourceFacts intentionally has no JSON wire contract.
type PersistedAudioFacts struct {
	StreamIndex              int                        `json:"stream_index"`
	Codec                    string                     `json:"codec"`
	Lossless                 *bool                      `json:"lossless"`
	Channels                 *int                       `json:"channels,omitempty"`
	ChannelLayout            string                     `json:"channel_layout,omitempty"`
	Bitrate                  *int                       `json:"bitrate,omitempty"`
	BitDepth                 *int                       `json:"bit_depth,omitempty"`
	SampleRate               *int                       `json:"sample_rate,omitempty"`
	Container                publication.AudioContainer `json:"container"`
	SupportedSourceContainer bool                       `json:"supported_source_container"`
	ALACCapabilitiesVerified bool                       `json:"alac_capabilities_verified"`
}

var publicationDrivePath = regexp.MustCompile(`^[A-Za-z]:`)

// DecodePublicationInputs strictly decodes and validates the retained contract.
func DecodePublicationInputs(raw json.RawMessage) (PublicationInputs, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	decoder.UseNumber()
	var input PublicationInputs
	if err := decoder.Decode(&input); err != nil {
		return PublicationInputs{}, fmt.Errorf("decode publication inputs: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return PublicationInputs{}, fmt.Errorf("decode publication inputs: trailing JSON document")
		}
		return PublicationInputs{}, fmt.Errorf("decode publication inputs: %w", err)
	}
	if err := input.Validate(); err != nil {
		return PublicationInputs{}, err
	}
	return input, nil
}

// Validate enforces version, discriminated intent, selectors and portable paths.
func (input PublicationInputs) Validate() error {
	if source := input.MetadataSource; source != (PublicationMetadataSource{}) &&
		(input.Audio == nil || input.AudioUpgrade != nil || source.ProviderID == uuid.Nil || source.EditionID == uuid.Nil) {
		return errors.New("invalid audio metadata source")
	}
	if input.Version != PublicationInputsVersion && input.Version != PublicationAudioUpgradeInputsVersion && input.Version != PublicationProviderTagInputsVersion && input.Version != PublicationSourceRepublishInputsVersion {
		return fmt.Errorf("unsupported publication inputs version %d", input.Version)
	}
	if input.Version == PublicationInputsVersion && input.AudioUpgrade != nil {
		return errors.New("version 1 publication inputs must not contain audio upgrade data")
	}
	if input.Version == PublicationInputsVersion && input.ProviderTags != nil {
		return errors.New("version 1 publication inputs must not contain provider tag data")
	}
	if input.Version == PublicationAudioUpgradeInputsVersion && input.ProviderTags != nil {
		return errors.New("version 2 publication inputs must not contain provider tag data")
	}
	if input.Version == PublicationProviderTagInputsVersion {
		if input.IntentKind != "rewrite" || input.Rewrite == nil || input.ProviderTags == nil || input.Audio != nil || input.AudioUpgrade != nil || input.ManualLyrics != nil || input.ManualCover != nil || input.AutomaticLyricsRetry != nil || input.InitialLyrics != nil || input.SourceAuthorityMode != "" || input.Format != publication.AudioFormatSource {
			return errors.New("version 3 publication inputs require an exclusive provider tag rewrite")
		}
		if err := input.ProviderTags.Validate(*input.Rewrite, input.DesiredTags); err != nil {
			return fmt.Errorf("invalid provider tag rewrite: %w", err)
		}
		if input.QualityPolicyVersion != publication.QualityPolicyVersion {
			return fmt.Errorf("unsupported publication quality policy version %d", input.QualityPolicyVersion)
		}
	}
	if input.Version != PublicationSourceRepublishInputsVersion && input.SourceRepublish != nil {
		return errors.New("source republish data requires version 4 publication inputs")
	}
	if input.Version == PublicationSourceRepublishInputsVersion {
		if input.IntentKind != "audio" || input.Audio == nil || input.Rewrite != nil || input.AudioUpgrade != nil || input.ProviderTags != nil || input.InitialLyrics != nil || input.ManualLyrics != nil || input.ManualCover != nil || input.AutomaticLyricsRetry != nil || input.SourceAuthorityMode != "" || input.SourceRepublish == nil {
			return errors.New("version 4 publication inputs require exclusive source republish audio")
		}
		if err := input.SourceRepublish.Validate(*input.Audio); err != nil {
			return fmt.Errorf("invalid source republish inputs: %w", err)
		}
	}
	if input.Version == PublicationAudioUpgradeInputsVersion {
		if input.IntentKind != "audio" || input.Audio == nil || input.Rewrite != nil || input.AudioUpgrade == nil || !audioUpgradeAuthorityModeAllowed(input) || input.InitialLyrics != nil || input.ManualLyrics != nil || input.ManualCover != nil || input.AutomaticLyricsRetry != nil {
			return errors.New("version 2 publication inputs require an exclusive audio upgrade with an admitted source authority mode")
		}
		if err := input.AudioUpgrade.Validate(); err != nil {
			return fmt.Errorf("invalid publication audio upgrade: %w", err)
		}
		plan, err := publication.PlanAudioTransform(input.Format, input.Audio.AudioFacts.AudioSourceFacts())
		if err != nil {
			return fmt.Errorf("plan automatic audio-upgrade tags: %w", err)
		}
		var sourceTags map[string][]string
		if input.Audio.AnalysedMetadata != nil {
			sourceTags = input.Audio.AnalysedMetadata.Tags
		}
		expectedTags := publication.ProjectAudioUpgradeTags(input.AudioUpgrade.Current.Tags, sourceTags, plan.Action)
		if !reflect.DeepEqual(input.DesiredTags, expectedTags) {
			return errors.New("audio upgrade tags must preserve current musical metadata, apply source encoder descriptions only for copied audio, and exclude measurements of the replaced audio")
		}
	}
	if input.QualityPolicyVersion != publication.QualityPolicyVersion {
		return fmt.Errorf("unsupported publication quality policy version %d", input.QualityPolicyVersion)
	}
	if input.SourceAuthorityMode != "" && input.SourceAuthorityMode != "manual" && input.SourceAuthorityMode != "automatic" {
		return errors.New("unsupported source authority mode")
	}
	if input.SourceAuthorityMode != "" && (input.IntentKind != "audio" || input.Audio == nil) {
		return errors.New("source authority requires initial audio inputs")
	}
	if input.ManualLyrics != nil {
		if input.IntentKind != "rewrite" || input.Rewrite == nil || input.Audio != nil {
			return errors.New("manual lyrics publication inputs require a rewrite")
		}
		if input.ManualLyrics.ExpectedMetadataRevision < 0 || input.ManualLyrics.ConfirmedCurrentGeneration == uuid.Nil || input.ManualLyrics.ConfirmedCurrentGeneration != input.Rewrite.CurrentGeneration {
			return errors.New("manual lyrics rewrite requires a metadata revision and confirmed current generation")
		}
		switch input.ManualLyrics.State {
		case "value":
			validated, err := lrclib.ValidateSyncedLyrics(input.ManualLyrics.Value)
			if err != nil || validated == "" || validated != input.ManualLyrics.Value {
				return errors.New("manual lyrics value must be non-empty valid synced LRC")
			}
		case "explicit_empty":
			if input.ManualLyrics.Value != "" {
				return errors.New("explicitly empty manual lyrics cannot include a value")
			}
		default:
			return errors.New("manual lyrics rewrite requires value or explicit_empty")
		}
	}
	if input.ManualCover != nil {
		if input.IntentKind != "rewrite" || input.Rewrite == nil || input.Audio != nil || input.ManualLyrics != nil || input.AutomaticLyricsRetry != nil || input.InitialLyrics != nil ||
			input.ManualCover.ReleaseID == uuid.Nil || input.ManualCover.AuthorityRevision < 1 || input.ManualCover.SelectedGeneration == uuid.Nil || input.Format != publication.AudioFormatSource ||
			(input.ManualCover.AuthorityMode != "manual" && input.ManualCover.AuthorityMode != "automatic") {
			return errors.New("manual cover requires an exclusive source-free rewrite and valid release authority")
		}
	}
	if retry := input.AutomaticLyricsRetry; retry != nil {
		if input.IntentKind != "rewrite" || input.Rewrite == nil || input.Audio != nil || input.ManualLyrics != nil || input.InitialLyrics != nil || input.Format != publication.AudioFormatSource {
			return errors.New("automatic lyrics retry requires an exclusive source-free rewrite")
		}
		if retry.ExpectedMetadataRevision < 0 || retry.ConfirmedCurrentGeneration == uuid.Nil || retry.ConfirmedCurrentGeneration != input.Rewrite.CurrentGeneration {
			return errors.New("automatic lyrics retry requires a metadata revision and confirmed current generation")
		}
		if retry.Desired != nil {
			envelope := librarymetadata.Envelope{Version: librarymetadata.EnvelopeVersion, Scope: librarymetadata.ScopePosition, Desired: map[string]librarymetadata.FieldValue{"synced_lyrics": *retry.Desired}}
			if err := envelope.Validate(); err != nil {
				return fmt.Errorf("invalid automatic lyrics retry authority: %w", err)
			}
			if retry.Desired.Authority == librarymetadata.AuthorityManual || retry.Desired.Provenance.Kind == librarymetadata.ProvenanceManual || retry.Desired.State == librarymetadata.StateExplicitEmpty {
				return errors.New("automatic lyrics retry conflicts with protected manual lyrics authority")
			}
		}
		if retry.CurrentLookupKey != "" && (!validSHA256(retry.CurrentLookupKey) || retry.CurrentAssets.Lyrics.State != PublicationAssetEmbedded) {
			return errors.New("invalid previous automatic lyrics lookup key")
		}
		assets, err := json.Marshal(retry.CurrentAssets)
		if err != nil {
			return fmt.Errorf("encode automatic lyrics retry assets: %w", err)
		}
		if _, err := DecodePublicationAssetOutcomes(assets); err != nil {
			return fmt.Errorf("invalid automatic lyrics retry assets: %w", err)
		}
	}
	if input.IntentKind == "audio" {
		if input.Version == PublicationInputsVersion && (input.InitialLyrics == nil || input.InitialLyrics.ExpectedMetadataRevision < 0) {
			return errors.New("initial audio publication requires a lyrics authority snapshot and metadata revision")
		}
		if input.InitialLyrics != nil && input.InitialLyrics.Desired != nil {
			field := input.InitialLyrics.Desired
			lyrics := librarymetadata.Envelope{Version: librarymetadata.EnvelopeVersion, Scope: librarymetadata.ScopePosition, Desired: map[string]librarymetadata.FieldValue{"synced_lyrics": *field}}
			if err := lyrics.Validate(); err != nil {
				return fmt.Errorf("invalid initial lyrics authority snapshot: %w", err)
			}
		}
	} else if input.InitialLyrics != nil {
		return errors.New("initial lyrics authority snapshot is only valid for audio publication")
	}
	if input.IntentKind != "audio" && input.IntentKind != "rewrite" {
		return fmt.Errorf("unsupported publication intent %q", input.IntentKind)
	}
	if (input.IntentKind == "audio" && (input.Audio == nil || input.Rewrite != nil)) ||
		(input.IntentKind == "rewrite" && (input.Rewrite == nil || input.Audio != nil)) {
		return fmt.Errorf("publication intent does not match its input")
	}
	if input.Format != publication.AudioFormatSource && input.Format != publication.AudioFormatMKA && input.Format != publication.AudioFormatM4A {
		return fmt.Errorf("unsupported publication audio format %q", input.Format)
	}
	if input.DesiredTags == nil {
		return fmt.Errorf("publication desired tags are required")
	}
	for name, values := range input.DesiredTags {
		if strings.TrimSpace(name) == "" || values == nil {
			return fmt.Errorf("publication desired tags must contain named, non-nil value lists")
		}
		if (input.ManualLyrics != nil || input.AutomaticLyricsRetry != nil) && strings.EqualFold(strings.TrimSpace(name), "LYRICS") {
			return errors.New("optional lyrics must not be encoded in mandatory desired tags")
		}
	}
	if err := validateFrozenPublicationTools(input.Tools); err != nil {
		return err
	}
	if input.Audio != nil {
		if err := input.Audio.Validate(); err != nil {
			return fmt.Errorf("invalid publication audio input: %w", err)
		}
	}
	if input.Rewrite != nil {
		if err := input.Rewrite.Validate(); err != nil {
			return fmt.Errorf("invalid publication rewrite input: %w", err)
		}
	}
	return nil
}

// SupportsExecution reports whether this frozen contract is executable by the
// generic publication path. Private manual-lyrics execution is separate.
func (input PublicationInputs) SupportsExecution() bool {
	if input.Version == PublicationSourceRepublishInputsVersion {
		return false
	}
	if input.Version == PublicationProviderTagInputsVersion {
		return validProviderTagRewrite(input)
	}
	if input.Version == PublicationAudioUpgradeInputsVersion {
		return validAudioUpgradeExecution(input)
	}
	return input.Version == PublicationInputsVersion && input.QualityPolicyVersion == publication.QualityPolicyVersion && input.ManualLyrics == nil && (input.AutomaticLyricsRetry == nil || input.IntentKind == "rewrite" && input.Rewrite != nil)
}

// A zero digest is valid, but the frozen selector must be explicitly present.
func (input *PublicationAudioInput) UnmarshalJSON(raw []byte) error {
	type audioFields PublicationAudioInput
	var wire struct {
		audioFields
		MediaVariantID *domain.MediaVariantID `json:"media_variant_id"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	decoder.UseNumber()
	if err := decoder.Decode(&wire); err != nil {
		return err
	}
	if wire.MediaVariantID == nil {
		return errors.New("publication audio requires media_variant_id")
	}
	*input = PublicationAudioInput(wire.audioFields)
	input.MediaVariantID = *wire.MediaVariantID
	return nil
}

func (input PublicationAudioInput) Validate() error {
	if input.ApprovedAssociationID != nil && *input.ApprovedAssociationID == uuid.Nil {
		return errors.New("approved publication source association must not be empty")
	}
	if input.WorkID == uuid.Nil || input.RootID == uuid.Nil || input.LocationID == uuid.Nil || input.ProbeResultID == uuid.Nil {
		return fmt.Errorf("work, root, location, canonical media variant and probe result selectors are required")
	}

	if !filepath.IsAbs(input.ConfiguredRootPath) || !filepath.IsAbs(input.InventoryRootPath) {
		return fmt.Errorf("configured and inventory root paths must be absolute paths")
	}
	if !frozenPublicationRelativePath(input.RelativePath) {
		return fmt.Errorf("source relative path is not portable and lexical")
	}
	if input.SizeBytes < 0 || input.MTime.IsZero() || input.MTime.Location() != time.UTC || input.MTime.Nanosecond()%int(time.Microsecond) != 0 {
		return fmt.Errorf("source size and UTC microsecond modification time are required")
	}
	if input.AnalysisPolicyVersion <= 0 || strings.TrimSpace(input.FFProbeVersion) == "" {
		return fmt.Errorf("verified analysis policy and ffprobe version are required")
	}
	if input.AnalysedMetadata != nil {
		metadata := input.AnalysedMetadata
		if metadata.MetadataResultID == uuid.Nil || metadata.WinningResultID == uuid.Nil || metadata.Tags == nil {
			return fmt.Errorf("analysed source metadata identity and tags are required")
		}
		if metadata.DurationSeconds != nil && (*metadata.DurationSeconds <= 0 || math.IsNaN(*metadata.DurationSeconds) || math.IsInf(*metadata.DurationSeconds, 0)) {
			return fmt.Errorf("analysed source duration is invalid")
		}
		for name, values := range metadata.Tags {
			if strings.TrimSpace(name) == "" || values == nil {
				return fmt.Errorf("analysed source tags must contain named, non-nil value lists")
			}
		}
	}
	return input.AudioFacts.Validate()
}

func (input PublicationRewriteInput) Validate() error {
	if input.CurrentGeneration == uuid.Nil || !frozenPublicationRelativePath(input.RelativePath) {
		return fmt.Errorf("current generation and portable published path are required")
	}
	if input.Ownership.SizeBytes == nil && input.Ownership.MTime == nil && input.Ownership.SHA256 == "" {
		return fmt.Errorf("published file ownership identity is required")
	}
	if input.Ownership.SizeBytes != nil && *input.Ownership.SizeBytes < 0 {
		return fmt.Errorf("published file size identity is invalid")
	}
	if input.Ownership.SHA256 != "" && !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(input.Ownership.SHA256) {
		return fmt.Errorf("published file digest identity is invalid")
	}
	return input.AudioFacts.Validate()
}

func (facts PersistedAudioFacts) Validate() error {
	if facts.StreamIndex < 0 || strings.TrimSpace(facts.Codec) == "" || facts.Lossless == nil {
		return fmt.Errorf("verified selected audio stream facts are required")
	}
	if facts.Channels != nil && *facts.Channels <= 0 || facts.Bitrate != nil && *facts.Bitrate < 0 || facts.BitDepth != nil && *facts.BitDepth <= 0 || facts.SampleRate != nil && *facts.SampleRate <= 0 {
		return fmt.Errorf("audio stream measurements are invalid")
	}
	if facts.ALACCapabilitiesVerified {
		return fmt.Errorf("ALAC capabilities have no verified tool evidence")
	}
	return nil
}

func validateFrozenPublicationTools(selections []SourceAnalysisToolSelection) error {
	if len(selections) != 2 {
		return fmt.Errorf("publication ffmpeg and ffprobe selections are required")
	}
	seen := make(map[string]bool, 2)
	var installation uuid.UUID
	for _, selection := range selections {
		if selection.PackageKind != "ffmpeg" || selection.InstallationID == uuid.Nil || !frozenPublicationRelativePath(selection.RelativePath) || selection.Version == "" || selection.VersionBanner == "" {
			return fmt.Errorf("publication tool selection is incomplete")
		}
		if (selection.Executable != "ffmpeg" && selection.Executable != "ffprobe") || seen[selection.Executable] {
			return fmt.Errorf("publication ffmpeg and ffprobe selections must be unique")
		}
		if installation != uuid.Nil && installation != selection.InstallationID {
			return fmt.Errorf("publication tools must use the same installation")
		}
		installation = selection.InstallationID
		seen[selection.Executable] = true
	}
	if !seen["ffmpeg"] || !seen["ffprobe"] {
		return fmt.Errorf("publication ffmpeg and ffprobe selections are required")
	}
	return nil
}

func frozenPublicationRelativePath(value string) bool {
	if value == "" || strings.Contains(value, `\`) || strings.ContainsRune(value, 0) || strings.HasPrefix(value, "/") || publicationDrivePath.MatchString(value) {
		return false
	}
	clean := path.Clean(value)
	return clean == value && clean != "." && clean != ".." && !strings.HasPrefix(clean, "../")
}

// Clone returns a detached copy, preserving non-nil empty tag lists.
func (input PublicationInputs) Clone() PublicationInputs {
	clone := input
	if input.DesiredTags != nil {
		clone.DesiredTags = make(map[string][]string, len(input.DesiredTags))
		for key, values := range input.DesiredTags {
			if values == nil {
				clone.DesiredTags[key] = nil
				continue
			}
			clone.DesiredTags[key] = append(make([]string, 0, len(values)), values...)
		}
	}
	clone.Tools = append([]SourceAnalysisToolSelection(nil), input.Tools...)
	if input.Audio != nil {
		audio := *input.Audio
		if input.Audio.ApprovedAssociationID != nil {
			association := *input.Audio.ApprovedAssociationID
			audio.ApprovedAssociationID = &association
		}
		audio.AudioFacts = clonePersistedAudioFacts(audio.AudioFacts)
		audio.AnalysedMetadata = clonePublicationAnalysedMetadata(audio.AnalysedMetadata)
		clone.Audio = &audio
	}
	if input.Rewrite != nil {
		rewrite := *input.Rewrite
		rewrite.AudioFacts = clonePersistedAudioFacts(rewrite.AudioFacts)
		rewrite.Ownership = clonePublicationFileIdentity(rewrite.Ownership)
		clone.Rewrite = &rewrite
	}
	if input.ManualLyrics != nil {
		manual := *input.ManualLyrics
		clone.ManualLyrics = &manual
	}
	if input.ManualCover != nil {
		cover := *input.ManualCover
		clone.ManualCover = &cover
	}
	if input.InitialLyrics != nil {
		initial := *input.InitialLyrics
		if initial.Desired != nil {
			field := *initial.Desired
			field.Value = clonePublicationJSONValue(field.Value)
			initial.Desired = &field
		}
		clone.InitialLyrics = &initial
	}
	if input.AutomaticLyricsRetry != nil {
		retry := *input.AutomaticLyricsRetry
		retry.CurrentAssets = input.AutomaticLyricsRetry.CurrentAssets.Clone()
		if input.AutomaticLyricsRetry.Desired != nil {
			field := *input.AutomaticLyricsRetry.Desired
			field.Value = clonePublicationJSONValue(field.Value)
			retry.Desired = &field
		}
		clone.AutomaticLyricsRetry = &retry
	}
	if input.AudioUpgrade != nil {
		upgrade := *input.AudioUpgrade
		upgrade.Current = clonePublicationCurrentWitness(upgrade.Current)
		if upgrade.ReceiptTrackSourceID != nil {
			receipt := *upgrade.ReceiptTrackSourceID
			upgrade.ReceiptTrackSourceID = &receipt
		}
		clone.AudioUpgrade = &upgrade
	}
	if input.ProviderTags != nil {
		providerTags := *input.ProviderTags
		if providerTags.MatchingRecheckID != nil {
			recheck := *providerTags.MatchingRecheckID
			providerTags.MatchingRecheckID = &recheck
		}
		if providerTags.Refresh != nil {
			refresh := *providerTags.Refresh
			refresh.AfterPathTokens = maps.Clone(refresh.AfterPathTokens)
			providerTags.Refresh = &refresh
		}
		providerTags.Current = clonePublicationCurrentWitness(providerTags.Current)
		providerTags.Patch = cloneProviderTagMap(providerTags.Patch)
		providerTags.Notices = append([]string{}, providerTags.Notices...)
		if providerTags.ProtectedKeys != nil {
			providerTags.ProtectedKeys = append([]string{}, providerTags.ProtectedKeys...)
		}
		clone.ProviderTags = &providerTags
	}
	if input.SourceRepublish != nil {
		republish := input.SourceRepublish.Clone()
		clone.SourceRepublish = &republish
	}
	return clone
}

func cloneProviderTagMap(tags map[string][]string) map[string][]string {
	if tags == nil {
		return nil
	}
	clone := make(map[string][]string, len(tags))
	for key, values := range tags {
		if values == nil {
			clone[key] = nil
		} else {
			clone[key] = append([]string{}, values...)
		}
	}
	return clone
}

func clonePublicationCurrentWitness(current PublicationCurrentWitness) PublicationCurrentWitness {
	if current.ArtworkInventory != nil {
		current.ArtworkInventory = append(make([]PublicationArtworkWitness, 0, len(current.ArtworkInventory)), current.ArtworkInventory...)
	}
	current.Ownership = clonePublicationFileIdentity(current.Ownership)
	current.AudioFacts = clonePersistedAudioFacts(current.AudioFacts)
	current.Assets = current.Assets.Clone()
	if current.Tags != nil {
		tags := make(map[string][]string, len(current.Tags))
		for name, values := range current.Tags {
			if values == nil {
				tags[name] = nil
				continue
			}
			tags[name] = append(make([]string, 0, len(values)), values...)
		}
		current.Tags = tags
	}
	return current
}

func clonePublicationAnalysedMetadata(value *PublicationAnalysedMetadata) *PublicationAnalysedMetadata {
	if value == nil {
		return nil
	}
	clone := *value
	if value.DurationSeconds != nil {
		duration := *value.DurationSeconds
		clone.DurationSeconds = &duration
	}
	if value.Tags != nil {
		clone.Tags = make(map[string][]string, len(value.Tags))
		for name, values := range value.Tags {
			clone.Tags[name] = append(make([]string, 0, len(values)), values...)
		}
	}
	return &clone
}

func clonePublicationJSONValue(value any) any {
	switch value := value.(type) {
	case json.RawMessage:
		return append(json.RawMessage(nil), value...)
	case []byte:
		return append([]byte(nil), value...)
	case []any:
		copy := make([]any, len(value))
		for i := range value {
			copy[i] = clonePublicationJSONValue(value[i])
		}
		return copy
	case map[string]any:
		copy := make(map[string]any, len(value))
		for key, item := range value {
			copy[key] = clonePublicationJSONValue(item)
		}
		return copy
	default:
		return value
	}
}

func (facts PersistedAudioFacts) AudioSourceFacts() publication.AudioSourceFacts {
	copy := clonePersistedAudioFacts(facts)
	return publication.AudioSourceFacts{
		StreamIndex: copy.StreamIndex, Codec: copy.Codec, Lossless: copy.Lossless, Channels: copy.Channels,
		Bitrate: copy.Bitrate, BitDepth: copy.BitDepth, Container: copy.Container,
		SupportedSourceContainer: copy.SupportedSourceContainer, ALACCapabilitiesVerified: copy.ALACCapabilitiesVerified,
	}
}

func clonePersistedAudioFacts(facts PersistedAudioFacts) PersistedAudioFacts {
	if facts.Lossless != nil {
		value := *facts.Lossless
		facts.Lossless = &value
	}
	if facts.Channels != nil {
		value := *facts.Channels
		facts.Channels = &value
	}
	if facts.Bitrate != nil {
		value := *facts.Bitrate
		facts.Bitrate = &value
	}
	if facts.BitDepth != nil {
		value := *facts.BitDepth
		facts.BitDepth = &value
	}
	if facts.SampleRate != nil {
		value := *facts.SampleRate
		facts.SampleRate = &value
	}
	return facts
}

func clonePublicationFileIdentity(identity PublicationFileIdentity) PublicationFileIdentity {
	if identity.SizeBytes != nil {
		value := *identity.SizeBytes
		identity.SizeBytes = &value
	}
	if identity.MTime != nil {
		value := *identity.MTime
		identity.MTime = &value
	}
	return identity
}
