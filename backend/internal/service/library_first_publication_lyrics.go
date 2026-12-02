package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/metadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

const (
	// firstPublicationLyricsStatePending means the exact lyrics value requires a
	// provider lookup that read-only planning never performs. The preview digest
	// binds the exact lookup intent and the caller must resolve it in a separate
	// durable operation before confirming the publication.
	firstPublicationLyricsStatePending = "pending"
	// firstPublicationLyricsWarningPending marks pending explicitly so it is
	// never confused with an acquisition failure.
	firstPublicationLyricsWarningPending = "lyrics_lookup_pending"
	// firstPublicationLyricsOriginCurrent preserves the exact saved CURRENT
	// value without inventing a new acquisition provenance.
	firstPublicationLyricsOriginCurrent = "current"
	// firstPublicationLyricsWarningCurrentInvalid reports saved CURRENT lyrics
	// that cannot be carried forward as exact synced LRC.
	firstPublicationLyricsWarningCurrentInvalid = "lyrics_current_value_invalid"
)

// FirstPublicationLyricsPlan is bounded planning evidence only. It does not
// authorize a CURRENT rewrite or expose the captured private authority object.
type FirstPublicationLyricsPlan struct {
	State                      string              `json:"state"`
	Origin                     string              `json:"origin"`
	Lyrics                     string              `json:"lyrics,omitempty"`
	SHA256                     string              `json:"sha256,omitempty"`
	WarningCode                string              `json:"warning_code,omitempty"`
	CurrentStatus              string              `json:"current_status"`
	CurrentPresent             bool                `json:"current_present"`
	CurrentLyrics              []string            `json:"current_lyrics"`
	CurrentLyricsFields        map[string][]string `json:"current_lyrics_fields"`
	CurrentComparisonAvailable bool                `json:"current_comparison_available"`
	SemanticAuthority          string              `json:"-"`
}

// planFirstPublicationLyrics classifies lyrics from local database evidence
// only. prepared carries the durable result for lookupKey when an explicit
// background lookup already finished; it is never a new provider request.
func planFirstPublicationLyrics(
	ctx context.Context,
	selected *persistence.FirstPublicationSource,
	authority *persistence.PublicationInitialLyricsInput,
	enabled bool,
	current *persistence.LibraryPublicationCurrent,
	lookupKey string,
	prepared *persistence.PublicationLyricsLookup,
) (FirstPublicationLyricsPlan, error) {
	plan := FirstPublicationLyricsPlan{State: "absent", Origin: "none", CurrentStatus: "unavailable"}
	if current != nil {
		plan.CurrentComparisonAvailable = current.Metadata.Tags != nil
		plan.CurrentLyricsFields = make(map[string][]string)
		for key, values := range current.Metadata.Tags {
			if !strings.EqualFold(strings.TrimSpace(key), "LYRICS") {
				continue
			}
			plan.CurrentLyricsFields[key] = cloneTagValues(values)
			if plan.CurrentPresent {
				plan.CurrentComparisonAvailable = false
				continue
			}
			plan.CurrentPresent = true
			plan.CurrentLyrics = cloneTagValues(values)
		}
	}
	if !plan.CurrentPresent {
		plan.CurrentLyrics = []string{}
	}
	if plan.CurrentLyricsFields == nil {
		plan.CurrentLyricsFields = map[string][]string{}
	}
	if err := ctx.Err(); err != nil {
		return FirstPublicationLyricsPlan{}, err
	}
	var selectedMetadata *persistence.PublicationAnalysedMetadata
	var lookupMetadata lrclib.Metadata
	var selectedAssociation string
	if selected != nil {
		selectedAssociation = selected.AssociationID.String()
		selectedMetadata = selected.AnalysedMetadata
	}
	manualProtected := authority != nil && authority.Desired != nil &&
		(authority.Desired.Authority == librarymetadata.AuthorityManual || authority.Desired.Provenance.Kind == librarymetadata.ProvenanceManual)
	if manualProtected {
		applyFirstPublicationManualLyrics(&plan, authority.Desired)
	} else if selected == nil || selectedMetadata == nil {
		plan.State, plan.WarningCode = "unknown", "lyrics_source_metadata_unavailable"
	} else {
		lookupTags := cloneTagMap(selectedMetadata.Tags)
		for key := range lookupTags {
			if strings.EqualFold(strings.TrimSpace(key), "LYRICS") {
				delete(lookupTags, key)
			}
		}
		lookupMetadata = initialLyricsLookupMetadata(metadataCapture(lookupTags))
		if selectedMetadata.DurationSeconds != nil {
			lookupMetadata.Duration = *selectedMetadata.DurationSeconds
		}
		sourceLyrics, sourceWarning := firstPublicationSourceSyncedLyrics(selectedMetadata.Tags)
		savedLyrics, saved := firstPublicationCurrentSyncedLyrics(current)
		savedUsable := saved && firstPublicationCurrentLyricsAssetMatches(current, savedLyrics)
		tied := savedUsable && firstPublicationCurrentLyricsTiedToSource(current, selected, savedLyrics)
		providerReason := firstPublicationLyricsProviderReason(enabled, lookupMetadata)
		switch {
		case sourceLyrics != "":
			plan.State, plan.Origin, plan.Lyrics, plan.SHA256 = "value", "source", sourceLyrics, lyricsSHA256(sourceLyrics)
		case sourceWarning != "":
			plan.State, plan.WarningCode = "unknown", sourceWarning
		case tied:
			plan.State, plan.Origin, plan.Lyrics, plan.SHA256 = "value", firstPublicationLyricsOriginCurrent, savedLyrics, lyricsSHA256(savedLyrics)
		case enabled && providerReason == "":
			if !applyPreparedPublicationLyrics(&plan, prepared, lookupKey) {
				plan.State, plan.Origin, plan.WarningCode = firstPublicationLyricsStatePending, "lrclib", firstPublicationLyricsWarningPending
			}
		case savedUsable:
			plan.State, plan.Origin, plan.Lyrics, plan.SHA256 = "value", firstPublicationLyricsOriginCurrent, savedLyrics, lyricsSHA256(savedLyrics)
			plan.WarningCode = providerReason
		case plan.CurrentPresent:
			plan.State, plan.WarningCode = "unknown", firstPublicationLyricsWarningCurrentInvalid
			if providerReason != "" {
				plan.WarningCode = providerReason
			}
		case !enabled:
			plan.State, plan.Origin = "absent", "none"
		default:
			plan.State, plan.WarningCode = "unknown", providerReason
		}
	}
	var metadataTags map[string][]string
	var metadataResultID, winningResultID string
	var duration *float64
	if selectedMetadata != nil {
		metadataTags = selectedMetadata.Tags
		metadataResultID, winningResultID = selectedMetadata.MetadataResultID.String(), selectedMetadata.WinningResultID.String()
		duration = selectedMetadata.DurationSeconds
	}
	var authoritySnapshot any
	if authority != nil {
		authoritySnapshot = authority
	}
	encoded, err := json.Marshal(struct {
		Version                                    string
		Authority                                  any
		Association, MetadataResult, WinningResult string
		Tags                                       map[string][]string
		Duration                                   *float64
		Lookup                                     lrclib.Metadata
		LookupKey                                  string
		LookupPerformed                            bool
		Enabled                                    bool
		State, Origin, Lyrics, SHA256              string
	}{"first-publication-lyrics:v1", authoritySnapshot, selectedAssociation, metadataResultID, winningResultID, metadataTags, duration, lookupMetadata, lookupKey, false, enabled, plan.State, plan.Origin, plan.Lyrics, plan.SHA256})
	if err != nil {
		return FirstPublicationLyricsPlan{}, err
	}
	plan.SemanticAuthority = string(encoded)
	plan.compareCurrentLyrics()
	return plan, nil
}

func applyFirstPublicationManualLyrics(plan *FirstPublicationLyricsPlan, field *librarymetadata.FieldValue) {
	if field == nil || field.Authority != librarymetadata.AuthorityManual || field.Provenance.Kind != librarymetadata.ProvenanceManual {
		plan.State, plan.Origin, plan.WarningCode = "unprocessable", "manual", "lyrics_manual_value_invalid"
		return
	}
	plan.Origin = "manual"
	if field.State == librarymetadata.StateAbsent {
		if field.Value != nil {
			plan.State, plan.WarningCode = "unprocessable", "lyrics_manual_value_invalid"
		} else {
			plan.State = "absent"
		}
		return
	}
	lyrics, state, err := desiredManualLyrics(*field)
	if err != nil {
		plan.State, plan.WarningCode = "unprocessable", "lyrics_manual_value_invalid"
		return
	}
	if state == "explicit_empty" {
		plan.State = "absent"
		return
	}
	plan.State, plan.Lyrics, plan.SHA256 = "value", lyrics, lyricsSHA256(lyrics)
}

// firstPublicationSourceSyncedLyrics returns the single exact synced value
// carried by the selected source, or an ambiguity warning.
func firstPublicationSourceSyncedLyrics(tags map[string][]string) (string, string) {
	versions := make(map[string]struct{})
	for key, values := range tags {
		if !strings.EqualFold(strings.TrimSpace(key), "LYRICS") {
			continue
		}
		for _, value := range values {
			lyrics, err := lrclib.ValidateSyncedLyrics(value)
			if err == nil && lyrics != "" {
				versions[lyrics] = struct{}{}
			}
		}
	}
	if len(versions) > 1 {
		return "", "lyrics_source_selection_required"
	}
	for lyrics := range versions {
		return lyrics, ""
	}
	return "", ""
}

// firstPublicationCurrentSyncedLyrics returns exactly one valid synced value
// already published as CURRENT. Invalid, absent, or ambiguous values are not
// silently carried forward.
func firstPublicationCurrentSyncedLyrics(current *persistence.LibraryPublicationCurrent) (string, bool) {
	if current == nil {
		return "", false
	}
	versions := make(map[string]struct{})
	for key, values := range current.Metadata.Tags {
		if !strings.EqualFold(strings.TrimSpace(key), "LYRICS") {
			continue
		}
		for _, value := range values {
			lyrics, err := lrclib.ValidateSyncedLyrics(value)
			if err == nil && lyrics != "" {
				versions[lyrics] = struct{}{}
			}
		}
	}
	if len(versions) != 1 {
		return "", false
	}
	for lyrics := range versions {
		return lyrics, true
	}
	return "", false
}

// firstPublicationCurrentLyricsAssetMatches requires the published asset
// evidence to name the same exact bytes before CURRENT lyrics may be carried
// forward as origin "current".
func firstPublicationCurrentLyricsAssetMatches(current *persistence.LibraryPublicationCurrent, lyrics string) bool {
	if current == nil {
		return false
	}
	asset := current.Assets.Lyrics
	return asset.State == persistence.PublicationAssetEmbedded && asset.SHA256 == lyricsSHA256(lyrics)
}

// firstPublicationCurrentLyricsTiedToSource reports whether saved CURRENT
// lyrics are the exact result of resolving the same selected source bytes. The
// publication projection digest must also match when it is present.
func firstPublicationCurrentLyricsTiedToSource(current *persistence.LibraryPublicationCurrent, selected *persistence.FirstPublicationSource, lyrics string) bool {
	if current == nil || selected == nil || current.SourceAuthority == nil || current.SourceAuthority.Status != "present" {
		return false
	}
	authority := current.SourceAuthority
	if authority.SourceLocationID != selected.Selection.LocationID || authority.MediaVariantID != selected.Selection.MediaVariantID {
		return false
	}
	if len(authority.CanonicalSourceSHA256) != sha256.Size || len(selected.CanonicalSourceSHA256) != sha256.Size ||
		!bytes.Equal(authority.CanonicalSourceSHA256, selected.CanonicalSourceSHA256) {
		return false
	}
	if projection := current.InitialLyrics; projection != nil && projection.SHA256 != "" && projection.SHA256 != lyricsSHA256(lyrics) {
		return false
	}
	return true
}

// firstPublicationLyricsProviderReason returns the safe warning explaining why
// no provider lookup may run, or an empty string when the request is complete.
func firstPublicationLyricsProviderReason(enabled bool, lookup lrclib.Metadata) string {
	if !enabled {
		return ""
	}
	if lookup.Duration <= 0 || math.IsNaN(lookup.Duration) || math.IsInf(lookup.Duration, 0) ||
		strings.TrimSpace(lookup.Artist) == "" || strings.TrimSpace(lookup.Title) == "" {
		return "lyrics_lookup_metadata_incomplete"
	}
	return ""
}

func applyPreparedPublicationLyrics(plan *FirstPublicationLyricsPlan, prepared *persistence.PublicationLyricsLookup, lookupKey string) bool {
	if prepared == nil || prepared.State != persistence.PublicationLyricsLookupReady || lookupKey == "" || prepared.LookupKey != lookupKey {
		return false
	}
	receipt := prepared.Prepared()
	if err := receipt.Validate(); err != nil {
		return false
	}
	plan.WarningCode = ""
	if receipt.Source == "none" {
		plan.State, plan.Origin, plan.Lyrics, plan.SHA256 = "absent", "none", "", ""
		return true
	}
	plan.State, plan.Origin, plan.Lyrics, plan.SHA256 = "value", receipt.Source, receipt.Lyrics, receipt.SHA256
	return true
}

func metadataCapture(tags map[string][]string) metadata.Capture {
	return metadata.Capture{Tags: tags}
}

func (plan *FirstPublicationLyricsPlan) compareCurrentLyrics() {
	if !plan.CurrentComparisonAvailable || plan.State == "unknown" || plan.State == "unprocessable" || plan.State == firstPublicationLyricsStatePending {
		plan.CurrentStatus = "unavailable"
		return
	}
	if plan.State == "absent" {
		if !plan.CurrentPresent {
			plan.CurrentStatus = "matches"
		} else if len(plan.CurrentLyrics) == 0 {
			plan.CurrentStatus = "unavailable"
		} else {
			plan.CurrentStatus = "differs"
		}
		return
	}
	if plan.CurrentPresent && len(plan.CurrentLyrics) == 0 {
		plan.CurrentStatus = "unavailable"
		return
	}
	if plan.CurrentPresent && len(plan.CurrentLyrics) == 1 && plan.CurrentLyrics[0] == plan.Lyrics {
		plan.CurrentStatus = "matches"
	} else if !plan.CurrentPresent || len(plan.CurrentLyrics) > 0 {
		plan.CurrentStatus = "differs"
	} else {
		plan.CurrentStatus = "unavailable"
	}
}

func lyricsSHA256(lyrics string) string {
	digest := sha256.Sum256([]byte(lyrics))
	return hex.EncodeToString(digest[:])
}

func foldFirstPublicationLyricsPlanDigest(preview *FirstPublicationPreview, plan FirstPublicationLyricsPlan) error {
	encoded, err := json.Marshal(struct {
		Version   string
		Previous  string
		Authority string
	}{"melo:first-publication-lyrics:v1", preview.ContextDigest, plan.SemanticAuthority})
	if err != nil {
		return err
	}
	digest := sha256.Sum256(encoded)
	preview.ContextDigest = hex.EncodeToString(digest[:])
	return nil
}
