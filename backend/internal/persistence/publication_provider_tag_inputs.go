package persistence

import (
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

// PublicationProviderTagInput freezes provider authority for a source-free
// CURRENT metadata rewrite.
type PublicationProviderTagInput struct {
	MetadataSource        PublicationMetadataSource      `json:"metadata_source,omitzero"`
	CheckLyrics           bool                           `json:"check_lyrics,omitempty"`
	Current               PublicationCurrentWitness      `json:"current"`
	Refresh               *PublicationProviderTagRefresh `json:"refresh,omitempty"`
	ReleaseKey            string                         `json:"release_key,omitempty"`
	TrackKey              string                         `json:"track_key,omitempty"`
	AudioPayloadSHA256    string                         `json:"audio_payload_sha256"`
	ProviderSourceID      uuid.UUID                      `json:"provider_source_id,omitzero"`
	Endpoint              string                         `json:"endpoint,omitempty"`
	ConfigurationIdentity string                         `json:"configuration_identity,omitempty"`
	AuthorityRevision     string                         `json:"authority_revision"`
	Patch                 map[string][]string            `json:"patch"`
	Notices               []string                       `json:"notices,omitempty"`
	ProtectedKeys         []string                       `json:"protected_keys"`
	MatchingRecheckID     *uuid.UUID                     `json:"matching_recheck_id,omitempty"` // Assigned only by same-position recheck admission.
}

// PublicationProviderTagRefresh identifies a reconciliation-driven rewrite.
type PublicationProviderTagRefresh struct {
	MetadataRequestID  uuid.UUID         `json:"metadata_request_id,omitzero"`
	CatalogSwitch      bool              `json:"catalog_switch,omitempty"`
	LocalEditionID     uuid.UUID         `json:"local_edition_id,omitzero"`
	GenreArtistDigest  string            `json:"genre_artist_digest,omitempty"`
	ReleaseKey         string            `json:"release_key,omitempty"`
	TrackKey           string            `json:"track_key,omitempty"`
	AfterPathTokens    map[string]string `json:"after_path_tokens,omitempty"`
	TargetRelativePath string            `json:"target_relative_path"`
	DeltaDigest        string            `json:"delta_digest,omitempty"`
	PathTemplate       string            `json:"path_template,omitempty"`
	// Persistence fills this from the locked request when admitting a rewrite.
	// Zero identifies older attempts that froze only the delta digest.
	ObservedGeneration int64 `json:"observed_generation,omitempty"`
}

func (input PublicationProviderTagInput) Validate(rewrite PublicationRewriteInput, desiredTags map[string][]string) error {
	if input.MetadataSource != (PublicationMetadataSource{}) && !input.MetadataSource.complete() {
		return errors.New("incomplete provider metadata source")
	}
	if input.MatchingRecheckID != nil && (*input.MatchingRecheckID == uuid.Nil || input.Refresh != nil) {
		return errors.New("invalid matching recheck provider tag contract")
	}
	if err := input.Current.Validate(); err != nil {
		return fmt.Errorf("invalid current witness: %w", err)
	}
	if !validSHA256(input.AudioPayloadSHA256) {
		return errors.New("current encoded audio payload digest must be a lowercase SHA-256 digest")
	}
	if rewrite.CurrentGeneration != input.Current.Generation || rewrite.RelativePath != input.Current.RelativePath ||
		!reflect.DeepEqual(rewrite.Ownership, input.Current.Ownership) || !reflect.DeepEqual(rewrite.AudioFacts, input.Current.AudioFacts) {
		return errors.New("rewrite must exactly match the current publication witness")
	}
	if input.localReview() {
		refresh := input.Refresh
		if input.ProviderSourceID != uuid.Nil || input.Endpoint != "" || input.ConfigurationIdentity != "" ||
			input.ReleaseKey != "" || input.TrackKey != "" || refresh.ReleaseKey != "" || refresh.TrackKey != "" ||
			refresh.CatalogSwitch || refresh.GenreArtistDigest != "" || refresh.DeltaDigest != "" {
			return errors.New("review of Local edition cannot carry MusicBrainz authority")
		}
		if strings.TrimSpace(refresh.PathTemplate) == "" || len(refresh.AfterPathTokens) == 0 {
			return errors.New("review of Local edition requires a path template and tokens")
		}
	} else if err := input.validateProviderBinding(); err != nil {
		return err
	}
	if !validSHA256(input.AuthorityRevision) {
		return errors.New("provider authority revision must be a lowercase SHA-256 digest")
	}
	if input.Refresh != nil && !frozenPublicationRelativePath(input.Refresh.TargetRelativePath) {
		return errors.New("provider refresh requires a portable target path")
	}
	if input.Refresh != nil && input.Refresh.ObservedGeneration < 0 {
		return errors.New("provider refresh has an invalid reconciliation generation")
	}
	if input.Refresh != nil && input.Refresh.TargetRelativePath != input.Current.RelativePath && strings.TrimSpace(input.Refresh.PathTemplate) == "" {
		return errors.New("provider refresh changing path requires a path template")
	}
	if input.ProtectedKeys == nil || len(input.Patch) == 0 && (input.Refresh == nil || input.Refresh.TargetRelativePath == input.Current.RelativePath) {
		return errors.New("provider patch must be non-empty and protected keys must be explicitly frozen")
	}
	for key, values := range input.Patch {
		if strings.TrimSpace(key) != key || strings.EqualFold(strings.TrimSpace(key), "LYRICS") || values == nil {
			return errors.New("provider patch must contain canonical non-lyrics keys and non-nil value lists")
		}
	}
	for _, notice := range input.Notices {
		if strings.TrimSpace(notice) == "" || notice != strings.TrimSpace(notice) {
			return errors.New("provider notices must be non-empty canonical strings")
		}
	}
	desired, err := publication.ApplyProviderTagPatch(input.Current.Tags, input.Patch, input.ProtectedKeys)
	if err != nil {
		return fmt.Errorf("invalid provider tag patch: %w", err)
	}
	if reflect.DeepEqual(desired, input.Current.Tags) && (input.Refresh == nil || input.Refresh.TargetRelativePath == input.Current.RelativePath) {
		return errors.New("provider tag patch must change current tags")
	}
	if !reflect.DeepEqual(desired, desiredTags) {
		return errors.New("desired tags must match the frozen provider patch")
	}
	return nil
}

func (input *PublicationProviderTagInput) localReview() bool {
	return input != nil && input.Refresh != nil && input.Refresh.LocalEditionID != uuid.Nil
}

func (input PublicationProviderTagInput) validateProviderBinding() error {
	if input.ProviderSourceID == uuid.Nil {
		return errors.New("provider source identity is required")
	}
	if (input.ReleaseKey == "") != (input.TrackKey == "") {
		return errors.New("provider release and track identity must be supplied together")
	}
	if input.Refresh != nil && input.ReleaseKey != "" &&
		(input.ReleaseKey != input.Refresh.ReleaseKey || input.TrackKey != input.Refresh.TrackKey) {
		return errors.New("provider refresh binding differs from the admitted binding")
	}
	endpoint, err := url.Parse(input.Endpoint)
	if err != nil || (endpoint.Scheme != "http" && endpoint.Scheme != "https") || endpoint.Host == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.ForceQuery || endpoint.Fragment != "" || strings.Contains(input.Endpoint, "#") {
		return errors.New("provider endpoint must be an absolute HTTP(S) URL without user info, query, or fragment")
	}
	if strings.TrimSpace(input.ConfigurationIdentity) == "" || input.ConfigurationIdentity != strings.TrimSpace(input.ConfigurationIdentity) {
		return errors.New("provider configuration identity must be non-empty and canonical")
	}
	if input.Refresh != nil && !validSHA256(input.Refresh.DeltaDigest) {
		return errors.New("provider refresh requires a canonical delta digest")
	}
	return nil
}
