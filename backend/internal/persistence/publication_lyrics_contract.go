package persistence

import "github.com/google/uuid"

const PublicationInitialLyricsVersion = 1

const (
	PublicationInitialLyricsNotRequested              = "not_requested"
	PublicationAutomaticLyricsRetryNoResult           = "automatic_retry_no_result"
	PublicationOptionalLyricsExactRoundTrip           = "exact_roundtrip"
	PublicationOptionalLyricsRebuiltWithoutLyrics     = "rebuilt_without_lyrics"
	PublicationInitialLyricsObservedAfterInterruption = "observed_after_interruption"
)

// PublicationInitialLyricsProjection is a bounded summary of optional lyrics.
// Recovery observations use unknown provenance and contain only the digest of
// embedded lyrics, when present; absence does not invent a selected digest.
type PublicationInitialLyricsProjection struct {
	Version                    int       `json:"version"`
	Generation                 uuid.UUID `json:"generation"`
	LookupKey                  string    `json:"lookup_key,omitempty"`
	Source                     string    `json:"source"`
	SHA256                     string    `json:"sha256"`
	Outcome                    string    `json:"outcome"`
	ResolutionWarningCode      string    `json:"resolution_warning_code"`
	OutcomeWarningCode         string    `json:"outcome_warning_code"`
	AuthorityMetadataRevision  int64     `json:"authority_metadata_revision"`
	AuthorityState             string    `json:"authority_state"`
	Authority                  string    `json:"authority"`
	AuthorityProvenance        string    `json:"authority_provenance"`
	AuthorityFingerprintSHA256 string    `json:"authority_fingerprint_sha256,omitempty"`
}

// PublicationInitialLyricsAcquisitionRecord is the bounded resolver result.
type PublicationInitialLyricsAcquisitionRecord struct {
	Version     int                           `json:"version"`
	Authority   PublicationInitialLyricsInput `json:"authority"`
	LookupKey   string                        `json:"lookup_key,omitempty"`
	Source      string                        `json:"source"`
	Lyrics      string                        `json:"lyrics"`
	SHA256      string                        `json:"sha256"`
	WarningCode string                        `json:"warning_code"`
}

// A lookup key identifies a definitive provider answer, including absence.
func validLyricsLookupKey(key, source, warning string) bool {
	if key == "" {
		return true
	}
	if !validSHA256(key) {
		return false
	}
	return (source == "lrclib" || source == "current") && warning == "" ||
		source == "none" && (warning == "" || warning == "lyrics_instrumental")
}

// A failed refresh did not acquire new lyrics. Keep the key of the
// embedded text so a later lookup can distinguish reuse from a retry.
func (projection *PublicationInitialLyricsProjection) retainLyricsWithWarning(warning string) {
	projection.ResolutionWarningCode = warning
	if !projection.hasProviderText() {
		projection.LookupKey = ""
	}
}

func (projection PublicationInitialLyricsProjection) hasProviderText() bool {
	return (projection.Source == "lrclib" || projection.Source == "current") &&
		projection.Outcome == PublicationOptionalLyricsExactRoundTrip && validSHA256(projection.LookupKey)
}

func validPublicationInitialLyricsProjection(projection PublicationInitialLyricsProjection, generation uuid.UUID) bool {
	// Only the persisted summary may carry a warning about a later lookup.
	// An acquisition receipt must still be a definitive answer for its key.
	if !validLyricsLookupKey(projection.LookupKey, projection.Source, projection.ResolutionWarningCode) && !projection.hasProviderText() {
		return false
	}
	if projection.LookupKey != "" {
		if projection.Source == "none" {
			if projection.Outcome != PublicationInitialLyricsNotRequested && projection.Outcome != PublicationAutomaticLyricsRetryNoResult {
				return false
			}
		} else if projection.Outcome != PublicationOptionalLyricsExactRoundTrip {
			return false
		}
	}
	validSource := projection.Source == "none" && projection.SHA256 == "" ||
		(projection.Source == "source" || projection.Source == "lrclib" || projection.Source == "manual" || projection.Source == "current") && validSHA256(projection.SHA256) ||
		projection.Outcome == PublicationInitialLyricsObservedAfterInterruption && projection.Source == "unknown" && (projection.SHA256 == "" || validSHA256(projection.SHA256))
	return projection.Version == PublicationInitialLyricsVersion && projection.Generation == generation && validSource &&
		(projection.Outcome == PublicationInitialLyricsNotRequested || projection.Outcome == PublicationAutomaticLyricsRetryNoResult || projection.Outcome == PublicationOptionalLyricsExactRoundTrip || projection.Outcome == PublicationOptionalLyricsRebuiltWithoutLyrics || projection.Outcome == PublicationInitialLyricsObservedAfterInterruption) &&
		projection.AuthorityMetadataRevision >= 0 && validInitialLyricsWarning(projection.ResolutionWarningCode) &&
		(projection.OutcomeWarningCode == "" || projection.Outcome == PublicationOptionalLyricsRebuiltWithoutLyrics && projection.OutcomeWarningCode == "readback_mismatch")
}

func validInitialLyricsWarning(code string) bool {
	switch code {
	case "", "lyrics_instrumental", "lyrics_source_ambiguous", "lyrics_source_metadata_unavailable", "lyrics_settings_unavailable", "lyrics_lookup_metadata_incomplete", "lyrics_provider_unavailable", "lyrics_lookup_failed", "lyrics_lookup_invalid_synced_text":
		return true
	default:
		return false
	}
}
