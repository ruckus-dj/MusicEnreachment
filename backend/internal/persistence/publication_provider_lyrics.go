package persistence

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/lrclib"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
)

// Recovery can prove the embedded bytes without proving how they got there.
// Only replace text attributable to an automatic provider acquisition.
func keepProviderLyrics(current PublicationCurrentWitness, prior PublicationInitialLyricsProjection, desired *librarymetadata.FieldValue) bool {
	if desired != nil && (desired.Authority == librarymetadata.AuthorityManual || desired.Provenance.Kind == librarymetadata.ProvenanceManual || desired.State == librarymetadata.StateExplicitEmpty) {
		return true
	}
	if prior.Source == "manual" || prior.Source == "source" || prior.Authority == string(librarymetadata.AuthorityManual) ||
		prior.AuthorityProvenance == string(librarymetadata.ProvenanceManual) || prior.AuthorityState == string(librarymetadata.StateExplicitEmpty) {
		return true
	}
	asset := current.Assets.Lyrics
	text := current.Tags["LYRICS"]
	if len(text) == 0 && asset.State != PublicationAssetEmbedded {
		return false
	}
	if len(text) != 1 || asset.State != PublicationAssetEmbedded || prior.Authority != string(librarymetadata.AuthorityAutomatic) ||
		prior.Outcome != PublicationOptionalLyricsExactRoundTrip || prior.Generation != current.Generation ||
		(prior.Source != "lrclib" && (prior.Source != "current" || prior.LookupKey == "")) {
		return true
	}
	digest := sha256.Sum256([]byte(text[0]))
	return prior.SHA256 != asset.SHA256 || prior.SHA256 != hex.EncodeToString(digest[:])
}

func (receipt *PublicationPreparedLyrics) validProviderLyrics() bool {
	return receipt != nil && receipt.Validate() == nil && (receipt.KeepCurrent ||
		receipt.LookupKey != "" && (receipt.Source == "none" || receipt.Source == "lrclib"))
}

func (current PublicationAssetCurrentInput) acceptsProviderLyrics(receipt *PublicationPreparedLyrics) bool {
	if !receipt.validProviderLyrics() {
		return false
	}
	if receipt.KeepCurrent {
		return true
	}
	// A measured duration is tied to the immutable CURRENT generation.
	return !current.KeepLyrics && receipt.LookupKey != current.LyricsLookupKey &&
		(current.LyricsMatch.Duration <= 0 || receipt.LookupKey == PublicationLyricsKey(current.LyricsMatch, current.LyricsMode))
}

// ProviderOutput applies the separate acquisition receipt only after validating
// the metadata patch. A catalog patch itself can never write LYRICS.
func (input PublicationInputs) ProviderOutput(receipt *PublicationPreparedLyrics) (map[string][]string, PublicationAssetOutcomes, error) {
	tags := input.DesiredTags
	assets := input.ProviderTags.Current.Assets
	if !input.checkProviderLyrics() {
		return tags, assets, nil
	}
	if !receipt.validProviderLyrics() {
		return nil, assets, ErrPublicationAdmissionConflict
	}
	if receipt.KeepCurrent {
		return tags, assets, nil
	}
	tags = maps.Clone(tags)
	delete(tags, "LYRICS")
	assets.Lyrics = PublicationLyricsOutcome{State: PublicationAssetAbsent}
	if receipt.Lyrics != "" {
		tags["LYRICS"] = []string{receipt.Lyrics}
		assets.Lyrics = PublicationLyricsOutcome{State: PublicationAssetEmbedded, SHA256: receipt.SHA256, Format: lrclib.LyricsFormat(receipt.Lyrics)}
	}
	return tags, assets, nil
}
